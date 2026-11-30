package agentruntime

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk/capability"
	"github.com/airlockrun/agentsdk/jsexec"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/testutil"
	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/session"
)

// Token accounting is a host model concern. This scripted wrapper also observes
// compaction requests, which must never bypass BeforeModel or usage accounting.
type meteredModel struct {
	stream.Model
	controller *controller
	tokens     int
	requests   int
}

func (m *meteredModel) Stream(ctx context.Context, opts *stream.CallOptions) (<-chan stream.Event, error) {
	if m.controller.steps != m.requests+1 {
		return nil, errors.New("request without budget reservation")
	}
	m.requests++
	events, err := m.Model.Stream(ctx, opts)
	if err != nil {
		return nil, err
	}
	var saved []stream.Event
	for e := range events {
		if finish, ok := e.Data.(stream.FinishEvent); ok {
			m.tokens += finish.Usage.InputTotal() + finish.Usage.OutputTotal()
		}
		saved = append(saved, e)
	}
	out := make(chan stream.Event, len(saved))
	for _, e := range saved {
		out <- e
	}
	close(out)
	return out, nil
}

func TestCompactionUsesSessionPersistenceAndBudgetedModel(t *testing.T) {
	in, model := input(testutil.MockTextResponse("Summary of completed work.", testutil.MockUsage(200, 30)), batch(complete("done")))
	store := in.Store.(*memoryStore)
	store.messages = compactionHistory()
	in.Redactor = func(s string) string { return strings.ReplaceAll(s, "secret", "[redacted]") }
	in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
	meter := &meteredModel{Model: model, controller: in.Controller.(*controller)}
	in.Model = meter
	result, err := Run(t.Context(), in)
	if err != nil || result.Reply == nil || store.compactions != 1 || meter.requests != 2 || meter.tokens != 250 {
		t.Fatalf("result=%+v err=%v compactions=%d meter=%+v", result, err, store.compactions, meter)
	}
	if len(model.Requests()[0].Tools) != 0 || len(model.Requests()[1].Tools) == 0 {
		t.Fatal("compaction and reasoning tool sets are wrong")
	}
	if !strings.Contains(string(mustJSON(t, model.Requests()[0])), "[redacted]") {
		t.Fatal("summary request did not include redacted completed work")
	}
	if !strings.Contains(string(mustJSON(t, model.Requests()[1])), "Summary of completed work.") {
		t.Fatal("continuation did not consume the persisted summary")
	}
	if estimate := session.EstimateMessagesTokens(session.FromGoAIMessages(model.Requests()[0].Messages)); in.ModelLimits.ExceedsInputBudget(estimate) {
		t.Fatalf("normalized summary input exceeds unchanged model budget: %d", estimate)
	}
	raw, _ := json.Marshal(model.Requests())
	if strings.Contains(string(raw), "secret") {
		t.Fatal("compaction leaked an unredacted secret")
	}
	if strings.Contains(string(raw), "old secret context") {
		t.Fatal("uncompacted transcript used")
	}
	if len(in.Sink.(*sink).compactions) != 1 || in.Sink.(*sink).compactions[0].TokensFreed <= 0 {
		t.Fatal("missing compaction event")
	}
	foundSummary := false
	for _, m := range store.messages {
		foundSummary = foundSummary || m.Summary
	}
	if !foundSummary {
		t.Fatal("summary not persisted")
	}
}

// Provider usage triggers pressure while the normalized completed history fits
// the summary request. The small textual estimate is not a provider tokenizer.
func compactionHistory() []session.Message {
	return []session.Message{
		{ID: "old", Role: "user", Content: "Inspect the old secret context."},
		{ID: "progress", Role: "assistant", Content: strings.Repeat("completed secret work ", 150), Tokens: session.Tokens{Input: 6000}},
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type compactionController struct {
	*controller
	attempts int
}

func (c *compactionController) BeforeModel(ctx context.Context) error {
	c.attempts++
	return c.controller.BeforeModel(ctx)
}

func TestCompactionFailureAndBudgetDenialPreserveHistory(t *testing.T) {
	for _, mode := range []string{"budget", "stream", "oversized summary"} {
		t.Run(mode, func(t *testing.T) {
			response := []stream.Event{{Type: stream.EventError, Data: stream.ErrorEvent{Error: errCrash}}}
			if mode == "oversized summary" {
				response = testutil.MockTextResponse(strings.Repeat("long", 10000), testutil.MockUsage(100, 100))
			}
			in, model := input(response)
			store := in.Store.(*memoryStore)
			store.messages = compactionHistory()
			in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
			c := &compactionController{controller: in.Controller.(*controller)}
			in.Controller = c
			budgetErr := errors.New("budget exhausted")
			wantErr, wantRequests, wantSteps := errCrash, 1, 1
			if mode == "budget" {
				c.beforeErr = budgetErr
				wantErr, wantRequests, wantSteps = budgetErr, 0, 0
			} else if mode == "oversized summary" {
				wantErr = session.ErrContextUncompactable
			}
			// Seed the admitted human input before recording the immutable baseline.
			if err := store.SaveCheckpoint(t.Context(), &Checkpoint{Version: 2, ContractHash: in.Definition.ContractHash, Revision: 1, Phase: PhaseReady, Append: []session.Message{{ID: "human", Role: "user", Content: in.Message}}}); err != nil {
				t.Fatal(err)
			}
			before, checkpoint := clone(store.messages), append([]byte(nil), store.cp...)
			if _, err := Run(t.Context(), in); !errors.Is(err, wantErr) {
				t.Fatalf("error=%v, want %v", err, wantErr)
			}
			if c.attempts != 1 || c.steps != wantSteps || len(model.Requests()) != wantRequests {
				t.Fatalf("controller attempts=%d steps=%d model requests=%d", c.attempts, c.steps, len(model.Requests()))
			}
			if store.compactions != 0 || !reflect.DeepEqual(store.messages, before) || string(store.cp) != string(checkpoint) {
				t.Fatal("failed compaction changed transcript or checkpoint")
			}
			if len(in.Sink.(*sink).compactions) != 1 || in.Sink.(*sink).compactions[0].Error == "" {
				t.Fatal("missing compaction failure")
			}
		})
	}
}

func TestCompactionNeverRunsInsideResumedBatch(t *testing.T) {
	in, model := input(batch(call("wait", "wait_calls", `{"ids":["child"],"mode":"any"}`), complete("done")))
	c := in.Controller.(*controller)
	c.waiting = true
	if _, err := Run(t.Context(), in); !errors.Is(err, ErrWaiting) {
		t.Fatal(err)
	}
	store := in.Store.(*memoryStore)
	store.messages[0].Content = strings.Repeat("huge context", 100000)
	c.waiting = false
	result, err := Run(t.Context(), in)
	if err != nil || result.Reply == nil || store.compactions != 0 || len(model.Requests()) != 1 {
		t.Fatalf("result=%+v err=%v compactions=%d requests=%d", result, err, store.compactions, len(model.Requests()))
	}
}

func TestCompactionPrunesWithoutSummaryModel(t *testing.T) {
	in, model := input(batch(complete("done")))
	store := in.Store.(*memoryStore)
	store.messages = []session.Message{
		{ID: "old", Role: "user", Content: "old work"},
		{ID: "large", Role: "tool", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "old-call", Name: "run_js", Status: "completed", Result: true, OutputType: "text", Output: strings.Repeat("data", 80000)}}}},
		{ID: "middle", Role: "user", Content: "middle work"},
		{ID: "recent", Role: "user", Content: "recent work"},
	}
	in.ModelLimits = session.ModelLimits{Input: 20000, Output: 1000}
	result, err := Run(t.Context(), in)
	if err != nil || result.Reply == nil || store.compactions != 1 || len(model.Requests()) != 1 || in.Controller.(*controller).steps != 1 {
		t.Fatalf("result=%+v error=%v compactions=%d requests=%d", result, err, store.compactions, len(model.Requests()))
	}
	if !store.messages[1].Parts[0].Tool.Compacted {
		t.Fatal("old tool output was not pruned")
	}
}

func TestCompactionPreservesHumanAndUnfinishedTools(t *testing.T) {
	in, model := input(testutil.MockTextResponse("previous history", testutil.MockUsage(100, 10)))
	in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
	human := []session.Message{
		{ID: "context", ParentID: "human", Generated: true, Role: "user", Content: "workspace A"},
		{ID: "human", Role: "user", Parts: []session.Part{{ID: "text", Type: "text", Text: "current request"}, {ID: "attachment", Type: "file", File: &session.FilePart{DataType: "text", Data: "verbatim attachment", MimeType: "text/plain", Source: "immutable-source"}}}},
	}
	completed := []session.Message{
		{ID: "call", ParentID: "human", Role: "assistant", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "effect", Name: "write", Input: "{}", Status: "pending"}}}},
		{ID: "result", ParentID: "human", Role: "tool", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "effect", Name: "write", Output: "already executed", Status: "completed"}}}},
	}
	tail := []session.Message{
		{ID: "pending", ParentID: "human", Role: "assistant", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "unfinished", Name: "inspect", Input: "{}", Status: "pending"}}}},
		{ID: "event", Role: "user", Generated: true, Content: "host observation"},
	}
	history := append(compactionHistory(), human...)
	history = append(history, completed...)
	history = append(history, tail...)
	got, err := compact(t.Context(), in, history, "instructions", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRetained := append(append([]session.Message(nil), human...), tail...)
	if len(got) != len(wantRetained)+1 || !got[0].Summary || !reflect.DeepEqual(got[1:], wantRetained) {
		t.Fatalf("protected human/tool context changed: %+v", got)
	}
	request := string(mustJSON(t, model.Requests()[0]))
	if !strings.Contains(request, "already executed") || strings.Contains(request, `"toolCallId":"unfinished"`) || strings.Contains(request, "host observation") {
		t.Fatalf("summary did not separate completed effects from unfinished suffix: %s", request)
	}
	again, err := compact(t.Context(), in, got, "instructions", nil)
	if err != nil || !reflect.DeepEqual(again, got) || len(model.Requests()) != 1 {
		t.Fatalf("repeated compaction: %+v %v", again, err)
	}
	// The consumer does not compact under-budget context. An explicit attempt
	// still rejects summary-only progress without invoking the model again.
	s := session.New("", in.Definition.Slug, in.Model.ID(), in.ModelLimits)
	defer s.Cancel()
	s.Messages = clone(got)
	if err := s.CompactAndContinue(t.Context(), in.Model, nil); !errors.Is(err, session.ErrContextUncompactable) || len(model.Requests()) != 1 || !reflect.DeepEqual(s.Messages, got) {
		t.Fatalf("no-progress compaction changed protected context: error=%v requests=%d", err, len(model.Requests()))
	}
}

func TestCompactionIrreducibleHumanPreservesHistory(t *testing.T) {
	in, model := input()
	in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
	store := in.Store.(*memoryStore)
	store.messages = []session.Message{{ID: "human", Role: "user", Content: strings.Repeat("protected human request ", 2000)}}
	if err := store.SaveCheckpoint(t.Context(), &Checkpoint{Version: 2, ContractHash: in.Definition.ContractHash, Revision: 1, Phase: PhaseReady}); err != nil {
		t.Fatal(err)
	}
	before, checkpoint := clone(store.messages), string(store.cp)
	if _, err := Run(t.Context(), in); !errors.Is(err, session.ErrContextUncompactable) {
		t.Fatalf("error=%v, want typed irreducible budget", err)
	}
	if len(model.Requests()) != 0 || store.compactions != 0 || !reflect.DeepEqual(before, store.messages) || checkpoint != string(store.cp) {
		t.Fatal("irreducible input invoked model or changed durable state")
	}
	if len(in.Sink.(*sink).compactions) != 1 || in.Sink.(*sink).compactions[0].Error == "" {
		t.Fatal("irreducible input lacks visible compaction failure")
	}
}

func TestCompactionContinuesWithoutReplayingCompletedEffect(t *testing.T) {
	first := batch(call("effect", "run_js", `{"code":"return originalEffect();","description":"Apply the original effect"}`))
	first[len(first)-1].Data = stream.FinishEvent{FinishReason: stream.FinishReasonToolCalls, Usage: testutil.MockUsage(6000, 10)}
	in, model := input(first, testutil.MockTextResponse("Completed the original effect; verify it, then submit.", testutil.MockUsage(200, 30)), batch(call("verify", "run_js", `{"code":"return verifyEffect();","description":"Verify the completed effect"}`)), batch(complete("done")))
	in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
	store, c := in.Store.(*memoryStore), in.Controller.(*controller)
	effects, verifications := 0, 0
	ex := &executor{execute: func(_ context.Context, code string, _ jsexec.Invoker) (jsexec.Result, error) {
		switch code {
		case "return originalEffect();":
			effects++
			return jsexec.Result{Output: mustJSON(t, strings.Repeat("completed effect observation ", 100))}, nil
		case "return verifyEffect();":
			verifications++
			if effects != 1 || store.compactions != 1 {
				t.Fatalf("verification must follow exactly one effect and its durable compaction: effects=%d compactions=%d", effects, store.compactions)
			}
			return jsexec.Result{Output: json.RawMessage(`true`)}, nil
		default:
			t.Fatalf("unexpected JavaScript: %s", code)
			return jsexec.Result{}, errors.New("unexpected JavaScript")
		}
	}}
	in.ExecutorFactory = func(context.Context, []capability.Definition) (jsexec.Session, error) { return ex, nil }
	result, err := Run(t.Context(), in)
	if err != nil || result == nil || result.Reply == nil || effects != 1 || verifications != 1 || ex.calls != 2 || store.compactions != 1 || len(model.Requests()) != 4 || c.steps != 4 {
		t.Fatalf("result=%+v error=%v effects=%d verifications=%d executions=%d compactions=%d requests=%d steps=%d", result, err, effects, verifications, ex.calls, store.compactions, len(model.Requests()), c.steps)
	}
	if !strings.Contains(string(mustJSON(t, model.Requests()[1])), "completed effect observation") || !strings.Contains(string(mustJSON(t, model.Requests()[2])), "Completed the original effect") {
		t.Fatal("completed effect was not summarized and consumed by continuation")
	}
	if calls := in.Sink.(*sink).calls; len(calls) != 3 || calls[0].ToolCallID != "effect" || calls[1].ToolCallID != "verify" || calls[2].ToolCallID != "done" {
		t.Fatalf("effect execution sequence=%+v", calls)
	}
	cp, err := store.LoadCheckpoint(t.Context())
	if err != nil || !reflect.DeepEqual(cp.CallIDs, []string{"effect", "verify", "done"}) {
		t.Fatalf("durable call journal=%+v error=%v", cp, err)
	}
	if _, err := Run(t.Context(), in); err != nil || effects != 1 || verifications != 1 || ex.calls != 2 || len(model.Requests()) != 4 || c.completeCalls != 1 {
		t.Fatalf("completed reload replayed work: error=%v effects=%d requests=%d completions=%d", err, ex.calls, len(model.Requests()), c.completeCalls)
	}
}

func TestCompactionRejectsOverBudgetProjectionBeforePersistence(t *testing.T) {
	for _, prune := range []bool{false, true} {
		name := "summary"
		if prune {
			name = "prune_then_summary"
		}
		t.Run(name, func(t *testing.T) {
			summary := strings.Repeat("s", 400)
			in, model := input(testutil.MockTextResponse(summary, testutil.MockUsage(200, 30)))
			in.ModelLimits = session.ModelLimits{Input: 5000, Output: 1000}
			c := in.Controller.(*controller)
			meter := &meteredModel{Model: model, controller: c}
			in.Model = meter
			set := tool.Set{"inspect": tool.Tool{Name: "inspect", Description: "Inspect completed work", InputSchema: json.RawMessage(`{"type":"object"}`)}}
			toolTokens := session.EstimateTokens(string(mustJSON(t, set.Ordered(nil))))
			prompt := strings.Repeat("p", 4*(4750-toolTokens))
			overhead := session.EstimateTokens(prompt) + toolTokens
			human := session.Message{ID: "human", Role: "user", Content: strings.Repeat("h", 800)}
			history := append(compactionHistory(), human)
			if prune {
				history = append(prunableCompactionHistory(), human, session.Message{ID: "progress", Role: "assistant", Content: strings.Repeat("completed work ", 200)})
			}
			store := in.Store.(*memoryStore)
			store.messages = history
			if err := store.SaveCheckpoint(t.Context(), &Checkpoint{Version: 2, ContractHash: in.Definition.ContractHash, Revision: 1, Phase: PhaseReady, CallIDs: []string{"old-effect"}}); err != nil {
				t.Fatal(err)
			}
			before, checkpoint := clone(store.messages), string(store.cp)
			// Summary output and retained human input fit without the host overhead;
			// the full continuation exceeds the exact same independent input limit.
			projectionTokens := session.EstimateMessagesTokens([]session.Message{{Role: "assistant", Content: summary, Summary: true}, human})
			if in.ModelLimits.ExceedsInputBudget(projectionTokens) || !in.ModelLimits.ExceedsInputBudget(projectionTokens+overhead) {
				t.Fatalf("fixture does not isolate full continuation overflow: projection=%d overhead=%d", projectionTokens, overhead)
			}
			if _, err := compact(t.Context(), in, history, prompt, set); !errors.Is(err, session.ErrContextUncompactable) {
				t.Errorf("error=%v, want typed budget rejection after successful summary", err)
			}
			if store.compactions != 0 || !reflect.DeepEqual(store.messages, before) || string(store.cp) != checkpoint {
				t.Error("rejected projection changed durable transcript, checkpoint or call journal")
			}
			if meter.requests != 1 || meter.tokens != 230 || c.steps != 1 {
				t.Errorf("summary accounting: requests=%d tokens=%d reservations=%d", meter.requests, meter.tokens, c.steps)
			}
			if len(model.Requests()) != 1 {
				t.Fatalf("summary model requests=%d, want 1", len(model.Requests()))
			}
			if estimate := session.EstimateMessagesTokens(session.FromGoAIMessages(model.Requests()[0].Messages)); in.ModelLimits.ExceedsInputBudget(estimate) {
				t.Errorf("summary request itself exceeds input limit: %d", estimate)
			}
			if prune && !strings.Contains(string(mustJSON(t, model.Requests()[0])), "[Old tool result content cleared]") {
				t.Error("fixture did not actually prune before summarizing")
			}
			if events := in.Sink.(*sink).compactions; len(events) != 1 || events[0].Error == "" || events[0].TokensFreed != 0 {
				t.Errorf("rejected projection must report failure without accepted savings: %+v", events)
			}
		})
	}
}

func prunableCompactionHistory() []session.Message {
	return []session.Message{
		{ID: "old", Role: "user", Content: "old work"},
		{ID: "call", Role: "assistant", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "old-effect", Name: "run_js", Status: "pending", Input: `{}`}}}},
		{ID: "result", Role: "tool", Parts: []session.Part{{Type: "tool", Tool: &session.ToolPart{CallID: "old-effect", Name: "run_js", Status: "completed", Result: true, OutputType: "text", Output: strings.Repeat("data", 80000)}}}},
		{ID: "middle", Role: "user", Content: "middle work"},
	}
}

func TestCompactionPrunedProjectionAcceptsExactFullBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits session.ModelLimits
	}{
		{"independent input", session.ModelLimits{Input: 5000, Output: 1000}},
		{"context output reserve", session.ModelLimits{Context: 6000, Input: 6000, Output: 1000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, model := input()
			in.ModelLimits = tc.limits
			store := in.Store.(*memoryStore)
			store.messages = append(prunableCompactionHistory(), session.Message{ID: "human", Role: "user", Content: "continue"})
			if err := store.SaveCheckpoint(t.Context(), &Checkpoint{Version: 2, ContractHash: in.Definition.ContractHash, Revision: 1, Phase: PhaseReady, CallIDs: []string{"old-effect"}}); err != nil {
				t.Fatal(err)
			}
			checkpoint := string(store.cp)
			projection := clone(store.messages)
			pruned := projection[2].Parts[0].Tool
			pruned.Compacted = true
			pruned.Output = session.DefaultPrunedMessage(session.PrunedInfo{Type: "tool_output"})
			set := tool.Set{"inspect": tool.Tool{Name: "inspect", Description: "Inspect completed work", InputSchema: json.RawMessage(`{"type":"object"}`)}}
			toolTokens := session.EstimateTokens(string(mustJSON(t, set.Ordered(nil))))
			prompt := strings.Repeat("p", 4*(5000-session.EstimateMessagesTokens(projection)-toolTokens))
			if tc.limits.ExceedsInputBudget(5000) || !tc.limits.ExceedsInputBudget(5001) {
				t.Fatal("fixture does not exercise the exact full-budget boundary")
			}
			got, err := compact(t.Context(), in, store.messages, prompt, set)
			if err != nil || !reflect.DeepEqual(got, projection) || !reflect.DeepEqual(store.messages, projection) || store.compactions != 1 || string(store.cp) != checkpoint {
				t.Fatalf("exact-budget prune admission: error=%v compactions=%d checkpoint unchanged=%t", err, store.compactions, string(store.cp) == checkpoint)
			}
			if len(model.Requests()) != 0 || in.Controller.(*controller).steps != 0 {
				t.Fatal("prune-only admission invoked or charged a summary model")
			}
			if events := in.Sink.(*sink).compactions; len(events) != 1 || events[0].Error != "" || events[0].TokensFreed <= 0 {
				t.Fatalf("accepted prune savings event=%+v", events)
			}
		})
	}
}
