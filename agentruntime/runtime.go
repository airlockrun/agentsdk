package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/airlockrun/agentsdk/chatruntime"
	"github.com/airlockrun/agentsdk/wire"
	"github.com/airlockrun/goai"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/session"
	"github.com/google/uuid"
)

// Run advances a durable task until submission, a completed question, parking, or failure. A
// resumed batch never asks the model to regenerate already captured calls.
func Run(ctx context.Context, in Input) (result *Result, err error) {
	if in.Model == nil || in.Store == nil || in.Backend == nil || in.ExecutorFactory == nil || in.Controller == nil || in.Sink == nil || in.Redactor == nil {
		return nil, errors.New("agentruntime: Model, Store, Backend, ExecutorFactory, Controller, Sink and Redactor are required")
	}
	if err := in.ModelLimits.Validate(true); err != nil {
		return nil, err
	}
	budget := in.Definition.Budget
	if budget.Steps < 0 || budget.TimeoutMS < 0 || budget.Tokens < 0 || budget.Steps == 0 && budget.TimeoutMS == 0 && budget.Tokens == 0 {
		return nil, errors.New("agentruntime: an explicit nonnegative budget with at least one positive limit is required")
	}
	if in.Definition.Slug == "" || in.Definition.ContractHash == "" || strings.TrimSpace(in.Definition.Instructions) == "" {
		return nil, errors.New("agentruntime: definition identity and instructions are required")
	}
	js, closeJS, err := chatruntime.JavaScriptTools(ctx, in.Capabilities, in.Backend, in.ExecutorFactory)
	if err != nil {
		return nil, err
	}
	defer func() {
		cleanupErr := closeJS()
		if cleanupErr == nil {
			return
		}
		if result != nil {
			result.CleanupError = cleanupErr
			if result.Reply != nil && err == nil {
				return
			}
		}
		err = errors.Join(err, cleanupErr)
	}()
	set, spawns, err := tools(in, js["run_js"])
	if err != nil {
		return nil, err
	}
	if saved, ok := js["run_js_file"]; ok {
		set[saved.Name] = saved
	}
	declarations, err := chatruntime.RenderTypeScript(in.Capabilities)
	if err != nil {
		return nil, err
	}
	prompt := in.Redactor(in.Definition.Instructions + "\n\n" + instructions + "\n\nJavaScript capabilities:\n```typescript\n" + declarations + "```")
	cp, err := in.Store.LoadCheckpoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("load checkpoint: %w", err)
	}
	save := func(phase Phase, appendMessages ...session.Message) error {
		cp.Phase, cp.Append = phase, appendMessages
		cp.Revision++
		for i := range cp.Append {
			if cp.Append[i].ID == "" {
				cp.Append[i].ID = uuid.NewString()
			}
		}
		if err := in.Store.SaveCheckpoint(ctx, cp); err != nil {
			return fmt.Errorf("save checkpoint: %w", err)
		}
		cp.Append = nil
		return nil
	}
	if cp == nil {
		if strings.TrimSpace(in.Message) == "" {
			return nil, errors.New("agentruntime: a fresh run requires Message")
		}
		cp = &Checkpoint{Version: 2, ContractHash: in.Definition.ContractHash}
		if err := save(PhaseReady, session.Message{Role: "user", Content: in.Redactor(in.Message)}); err != nil {
			return nil, err
		}
	} else {
		if err := validateCheckpoint(cp, in.Definition.ContractHash); err != nil {
			return nil, err
		}
		cp.Append = nil
		if cp.Phase == PhaseCompleted {
			return &Result{Reply: cp.Reply}, nil
		}
		if cp.Phase == PhaseSubmitted {
			return &Result{Reply: cp.Reply, Submitted: true}, nil
		}
		if in.RecoveryNotice != "" {
			// Keep tool-call/result messages contiguous. Host notices are delivered
			// with the next model request, after any saved batch is resolved.
			prompt += "\n\nHost recovery notice: " + in.Redactor(in.RecoveryNotice)
		}
		if cp.Phase == PhaseModel {
			if err := save(PhaseReady, session.Message{Role: "user", Generated: true, Content: "Recovery notice: the previous model request was interrupted before a complete response was checkpointed. No local tools from that response were dispatched. JavaScript state is empty."}); err != nil {
				return nil, err
			}
		}
		if cp.Phase == PhaseDispatch {
			call := cp.Calls[cp.Next]
			_, spawn := spawns[call.Name]
			if !spawn && call.Name != "continue_agent" && call.Name != "wait_calls" && call.Name != "submit" {
				out := message.ErrorTextOutput{Value: "Recovery notice: interrupted tool " + call.Name + " (" + call.ID + ") has an unknown outcome. Its side effects may have occurred. It was not retried. JavaScript state is empty; do not automatically repeat this effect."}
				msg := session.FromGoAIMessage(message.NewToolMessage(call.ID, call.Name, out))
				msg.ID = uuid.NewString()
				cp.Calls[cp.Next].Result = &msg
				cp.Next++
				if err := save(PhaseTools, msg); err != nil {
					return nil, err
				}
				in.Sink.OnToolResult(stream.ToolResultEvent{ToolCallID: call.ID, ToolName: call.Name, Output: out})
			}
		}
	}
	// Definitions have no Execute function in the model call. goai captures the
	// complete response without dispatch; only this checkpointed loop executes.
	capture := tool.Set{}
	for name, t := range set {
		t.Execute = nil
		capture[name] = t
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if cp.Phase == PhaseReady {
			history, err := in.Store.Load(ctx)
			if err != nil {
				return nil, fmt.Errorf("load transcript: %w", err)
			}
			history, err = compact(ctx, in, history, prompt, capture)
			if err != nil {
				return nil, err
			}
			cp.Response, cp.Calls, cp.Next = nil, nil, 0
			if err := save(PhaseModel); err != nil {
				return nil, err
			}
			if err := in.Controller.BeforeModel(ctx); err != nil {
				return nil, err
			}
			model := &modelCapture{
				Model: in.Model, before: in.Controller.BeforeModel, backoff: modelStreamBackoff,
				firstReserved: true,
				failed: func(ctx context.Context, failure ModelStreamFailure) error {
					cp.ModelStreamFailures = append(cp.ModelStreamFailures, failure)
					return save(PhaseModel)
				},
			}
			var response []session.Message
			generated, err := goai.StreamText(ctx, stream.Input{
				Model: model, Messages: session.MessagesToGoAI(redactMessages(history, in.Redactor)), Instructions: prompt,
				Tools: capture, ToolChoice: "required", MaxSteps: 1, MaxRetries: 0, MaxRetriesSet: true,
				OnStepEnd: func(step stream.StepResultData) {
					response = session.FromGoAIMessages(step.(*goai.StepResult).Response.Messages)
				},
			})
			if err != nil {
				return nil, err
			}
			for range generated.FullStream {
			}
			finish, err := generated.FinishReason()
			if err != nil {
				return nil, err
			}
			if finish != stream.FinishReasonToolCalls && finish != stream.FinishReasonStop {
				return nil, fmt.Errorf("agentruntime: incomplete model response: %s", finish)
			}
			seen := make(map[string]bool, len(cp.CallIDs))
			for _, id := range cp.CallIDs {
				seen[id] = true
			}
			for _, call := range generated.ToolCalls() {
				if call.ProviderExecuted {
					return nil, errors.New("agentruntime: provider-executed tools are not supported")
				}
				if call.ID == "" || seen[call.ID] || !json.Valid(call.Input) {
					return nil, errors.New("agentruntime: model returned an invalid or reused tool call ID/input")
				}
				seen[call.ID] = true
				cp.CallIDs = append(cp.CallIDs, call.ID)
				cp.Calls = append(cp.Calls, Call{ID: call.ID, Name: call.Name, Input: call.Input})
			}
			cp.Response = redactMessages(response, in.Redactor)
			usage, err := generated.Usage()
			if err != nil {
				return nil, err
			}
			if len(cp.Response) != 0 {
				cp.Response[0].Tokens = session.Tokens{Input: usage.InputTotal(), Output: usage.OutputTotal()}
			}
			if _, err := capturedToolResults(cp.Response, cp.Calls); err != nil {
				return nil, err
			}
			if err := save(PhaseTools, cp.Response...); err != nil {
				return nil, err
			}
			text, err := generated.Text()
			if err != nil {
				return nil, err
			}
			if text != "" {
				in.Sink.OnTextDelta(stream.TextDeltaEvent{Text: in.Redactor(text)})
			}
		}
		captured, err := capturedToolResults(cp.Response, cp.Calls)
		if err != nil {
			return nil, err
		}
		for cp.Next < len(cp.Calls) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			call := cp.Calls[cp.Next]
			if persisted, ok := captured[call.ID]; ok {
				// Capture commits validation outcomes with the model response.
				// Advance only the journal cursor: no native dispatch or second append.
				cp.Calls[cp.Next].Result = &persisted
				cp.Next++
				if err := save(PhaseTools); err != nil {
					return nil, err
				}
				part := session.MessagesToGoAI([]session.Message{persisted})[0].Content.Parts[0].(message.ToolResultPart)
				in.Sink.OnToolCall(stream.ToolCallEvent{ToolCallID: call.ID, ToolName: call.Name, Input: redactJSON(call.Input, in.Redactor)})
				in.Sink.OnToolResult(stream.ToolResultEvent{ToolCallID: call.ID, ToolName: call.Name, Input: redactJSON(call.Input, in.Redactor), Output: part.Output, ProviderMetadata: part.ProviderOptions})
				continue
			}
			if err := save(PhaseDispatch); err != nil {
				return nil, err
			}
			in.Sink.OnToolCall(stream.ToolCallEvent{ToolCallID: call.ID, ToolName: call.Name, Input: redactJSON(call.Input, in.Redactor)})
			out, reply, callErr := dispatch(ctx, in, set, spawns, call)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if errors.Is(callErr, context.Canceled) || errors.Is(callErr, context.DeadlineExceeded) {
				return nil, callErr
			}
			if errors.Is(callErr, ErrWaiting) {
				if call.Name != "wait_calls" {
					return nil, errors.New("agentruntime: only wait_calls may park")
				}
				if err := save(PhaseWaiting); err != nil {
					return nil, err
				}
				return &Result{Waiting: true}, ErrWaiting
			}
			var fatal tool.FatalToolError
			if errors.As(callErr, &fatal) && fatal.FatalToolError() {
				return nil, callErr
			}
			var output message.ToolResultOutput = message.TextOutput{Value: in.Redactor(out.Output)}
			if callErr != nil {
				output = message.ErrorTextOutput{Value: in.Redactor(callErr.Error())}
				if call.Name == "run_js" {
					output = message.ErrorTextOutput{Value: in.Redactor(callErr.Error()) + "\nThe script did not complete successfully. Earlier capability side effects may have occurred; do not automatically repeat the script."}
				}
			}
			if reason, denied := tool.DenialReason(callErr); denied {
				output = message.ExecutionDeniedOutput{Reason: in.Redactor(reason)}
			}
			msg := message.NewToolMessage(call.ID, call.Name, output)
			if callErr == nil {
				for _, a := range out.Attachments {
					msg.Content.Parts = append(msg.Content.Parts, message.FilePart{Data: message.FileDataBytes{Data: a.Data}, MimeType: a.MimeType, Filename: a.Filename})
				}
			}
			persisted := session.FromGoAIMessage(msg)
			persisted.ID = uuid.NewString()
			cp.Calls[cp.Next].Result = &persisted
			cp.Next++
			pending := []session.Message{persisted}
			phase := PhaseTools
			if reply != nil {
				cp.Reply, phase = reply, PhaseCompleted
				if reply.Kind == "output" {
					phase = PhaseSubmitted
				}
				for i := cp.Next; i < len(cp.Calls); i++ {
					skipped := cp.Calls[i]
					if persisted, ok := captured[skipped.ID]; ok {
						cp.Calls[i].Result = &persisted
						continue
					}
					m := session.FromGoAIMessage(message.NewToolMessage(skipped.ID, skipped.Name, message.ExecutionDeniedOutput{Reason: "Not executed: the run submitted earlier in this batch."}))
					m.ID = uuid.NewString()
					cp.Calls[i].Result = &m
					pending = append(pending, m)
				}
			}
			if err := save(phase, pending...); err != nil {
				return nil, err
			}
			in.Sink.OnToolResult(stream.ToolResultEvent{ToolCallID: call.ID, ToolName: call.Name, Input: redactJSON(call.Input, in.Redactor), Output: output})
			if reply != nil {
				return &Result{Reply: reply, Submitted: phase == PhaseSubmitted}, nil
			}
		}
		var reminder []session.Message
		if len(cp.Calls) == 0 {
			reminder = []session.Message{{Role: "user", Generated: true, Content: "Call submit with a typed output or a needs_input question."}}
		}
		if err := save(PhaseReady, reminder...); err != nil {
			return nil, err
		}
	}
}

// capturedToolResults identifies GoAI validation outcomes in a capture-only
// response. Native execution has no result at this boundary. Every captured
// outcome must belong to one exact call and retain its complete error message.
func capturedToolResults(response []session.Message, calls []Call) (map[string]session.Message, error) {
	byID := make(map[string]Call, len(calls))
	for _, call := range calls {
		if _, exists := byID[call.ID]; call.ID == "" || exists {
			return nil, errors.New("agentruntime: invalid captured call identity")
		}
		byID[call.ID] = call
	}
	results := make(map[string]session.Message)
	for _, msg := range response {
		if msg.Role == "tool" && len(msg.Parts) == 0 {
			return nil, errors.New("agentruntime: captured tool message has no result")
		}
		for _, part := range msg.Parts {
			if part.Tool == nil || !part.Tool.Result {
				if msg.Role == "tool" {
					return nil, errors.New("agentruntime: captured tool message has unexpected content")
				}
				continue
			}
			result := part.Tool
			call, ok := byID[result.CallID]
			if !ok || call.Name != result.Name {
				return nil, errors.New("agentruntime: captured result does not match its call")
			}
			if _, duplicate := results[result.CallID]; duplicate {
				return nil, errors.New("agentruntime: duplicate captured result")
			}
			if msg.Role != "tool" || msg.Content != "" || len(msg.Parts) != 1 || part.Type != "tool" ||
				result.ProviderExecuted || result.Status != "completed" || result.Outcome != "error" ||
				(result.OutputType != "error-text" && result.OutputType != "error-json") ||
				(result.OutputType == "error-json" && !json.Valid([]byte(result.Output))) {
				return nil, errors.New("agentruntime: capture requires a local validation error result")
			}
			results[result.CallID] = msg
		}
	}
	return results, nil
}

func validateCheckpoint(cp *Checkpoint, hash string) error {
	if (cp.Version != 2 && !(cp.Version == 1 && cp.Phase == PhaseCompleted)) || cp.Revision < 1 || cp.ContractHash != hash || cp.Next < 0 || cp.Next > len(cp.Calls) {
		return errors.New("agentruntime: invalid or incompatible checkpoint")
	}
	switch cp.Phase {
	case PhaseReady, PhaseModel, PhaseTools:
		if cp.Reply != nil {
			return errors.New("agentruntime: reply in incomplete checkpoint")
		}
		if cp.Phase != PhaseTools && cp.Next != len(cp.Calls) {
			return errors.New("agentruntime: pending calls at model boundary")
		}
	case PhaseDispatch, PhaseWaiting:
		if cp.Next == len(cp.Calls) || cp.Reply != nil {
			return errors.New("agentruntime: checkpoint has no pending call")
		}
		if cp.Phase == PhaseWaiting && cp.Calls[cp.Next].Name != "wait_calls" {
			return errors.New("agentruntime: waiting checkpoint is not a wait call")
		}
	case PhaseCompleted:
		if cp.Reply == nil || cp.Next == 0 || (cp.Version == 2 && cp.Reply.Kind != "needs_input") {
			return errors.New("agentruntime: incomplete completion checkpoint")
		}
	case PhaseSubmitted:
		if cp.Reply == nil || cp.Reply.Kind != "output" || cp.Next == 0 || cp.Calls[cp.Next-1].Name != "submit" {
			return errors.New("agentruntime: invalid submission checkpoint")
		}
		if err := validateJSON(json.RawMessage(`{"type":"object"}`), cp.Calls[cp.Next-1].Input); err != nil {
			return err
		}
		var draft wire.AgentReply
		if err := decode(cp.Calls[cp.Next-1].Input, &draft); err != nil || draft.Kind != "output" || string(draft.Output) != string(cp.Reply.Output) {
			return errors.New("agentruntime: submission does not match its captured call")
		}
	default:
		return fmt.Errorf("agentruntime: unknown checkpoint phase %q", cp.Phase)
	}
	seen := map[string]bool{}
	for _, id := range cp.CallIDs {
		if id == "" || seen[id] {
			return errors.New("agentruntime: invalid checkpoint call IDs")
		}
		seen[id] = true
	}
	batch := map[string]bool{}
	captured, err := capturedToolResults(cp.Response, cp.Calls)
	if err != nil {
		return err
	}
	for i, call := range cp.Calls {
		settled := cp.Phase == PhaseSubmitted || cp.Phase == PhaseCompleted
		if !seen[call.ID] || batch[call.ID] || !json.Valid(call.Input) || (settled || i < cp.Next) != (call.Result != nil) {
			return errors.New("agentruntime: invalid checkpoint call journal")
		}
		batch[call.ID] = true
		if result, ok := captured[call.ID]; ok {
			if result.ID == "" || (call.Result != nil && !reflect.DeepEqual(*call.Result, result)) ||
				(i == cp.Next && (cp.Phase == PhaseDispatch || cp.Phase == PhaseWaiting)) {
				return errors.New("agentruntime: captured result journal does not match its committed response")
			}
		}
	}
	return nil
}
