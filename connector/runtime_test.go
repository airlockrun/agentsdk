package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/airlockrun/agentsdk/connector/protocol"
)

type runtimeInput struct {
	Value string `json:"value"`
}

type runtimeOutput struct {
	Value string `json:"value"`
}

func TestHostedRuntimeHandshakeProgressAndCompletion(t *testing.T) {
	settings := DefineSettings[struct {
		Prefix string `json:"prefix" connector:"string,required"`
	}]()
	hostReader, childOutput := io.Pipe()
	childInput, hostWriter := io.Pipe()
	runtime := New(Config{
		Kind: "hosted-test", Contract: DefineContract("io.airlockrun.hosted_test"), Name: "Hosted", Description: "Hosted runtime test.", ArtifactVersion: "1",
		Targets: []string{PlatformLinuxAMD64}, Settings: settings, Input: childInput, Output: childOutput, ErrorOutput: io.Discard,
	})
	command := DefineCommand[runtimeInput, runtimeOutput](runtime.config.Contract, "execute", CommandOptions{Revision: 1, Mode: protocol.CommandModeJob})
	command.Handle(runtime, func(ctx Context, input runtimeInput) (runtimeOutput, error) {
		if err := ctx.Progress("working", "started", 1, 2); err != nil {
			return runtimeOutput{}, err
		}
		return runtimeOutput{Value: settings.Get().Prefix + input.Value}, nil
	})
	done := make(chan error, 1)
	go func() { done <- runtime.RunContext(context.Background(), nil) }()
	encoder := protocol.NewChildEncoder(hostWriter)
	decoder := protocol.NewChildDecoder(hostReader)
	stateDirectory := filepath.Join(t.TempDir(), "state")
	initialization := protocol.ChildInitialize{ProtocolVersion: protocol.ChildProtocolVersion, InstallationID: "connector-1", StateDirectory: stateDirectory, Settings: json.RawMessage(`{"prefix":"ok:"}`)}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageInitialize, Initialize: &initialization}); err != nil {
		t.Fatal(err)
	}
	var ready protocol.ChildEnvelope
	if err := decoder.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if ready.Ready.Readiness != protocol.ReadinessReady || ready.Ready.ProtocolVersion != protocol.ChildProtocolVersion {
		t.Fatalf("ready = %+v", ready.Ready)
	}
	descriptor := command.Descriptor()
	job := protocol.JobRequest{
		RequestContractVersion: protocol.RequestContractVersion,
		JobID:                  "job-1", AttemptToken: "attempt-1", IdempotencyID: "stable-1", Kind: protocol.JobKindCommand,
		Operation: command.Name(), Revision: descriptor.Revision, Mode: descriptor.Mode,
		InputSchemaHash: descriptor.InputSchemaHash, OutputSchemaHash: descriptor.OutputSchemaHash,
		Input: json.RawMessage(`{"value":"done"}`), Deadline: time.Now().Add(time.Minute),
	}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageJob, Job: &job}); err != nil {
		t.Fatal(err)
	}
	var event, completion protocol.ChildEnvelope
	if err := decoder.Decode(&event); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&completion); err != nil {
		t.Fatal(err)
	}
	if event.Event == nil || event.Event.Phase != "working" {
		t.Fatalf("event = %+v", event)
	}
	if completion.Completion == nil || completion.Completion.Status != "success" || string(completion.Completion.Output) != `{"value":"ok:done"}` {
		t.Fatalf("completion = %+v", completion)
	}
	if err := hostWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertPanicContains(t, "unavailable during connector definition", func() { settings.Get() })
}

func TestHostedRuntimeCancellation(t *testing.T) {
	hostReader, childOutput := io.Pipe()
	childInput, hostWriter := io.Pipe()
	runtime := New(Config{Kind: "cancel-test", Contract: DefineContract("io.airlockrun.cancel_test"), Name: "Cancel", Description: "Cancellation test.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}, Input: childInput, Output: childOutput, ErrorOutput: io.Discard})
	command := DefineCommand[runtimeInput, runtimeOutput](runtime.config.Contract, "wait", CommandOptions{Revision: 1, Mode: protocol.CommandModeJob})
	started := make(chan struct{})
	command.Handle(runtime, func(ctx Context, _ runtimeInput) (runtimeOutput, error) {
		close(started)
		<-ctx.Done()
		return runtimeOutput{}, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- runtime.RunContext(context.Background(), nil) }()
	encoder, decoder := protocol.NewChildEncoder(hostWriter), protocol.NewChildDecoder(hostReader)
	initialization := protocol.ChildInitialize{ProtocolVersion: protocol.ChildProtocolVersion, InstallationID: "connector-1", StateDirectory: filepath.Join(t.TempDir(), "state"), Settings: json.RawMessage(`{}`)}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageInitialize, Initialize: &initialization}); err != nil {
		t.Fatal(err)
	}
	var envelope protocol.ChildEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	descriptor := command.Descriptor()
	job := protocol.JobRequest{JobID: "job", AttemptToken: "attempt", IdempotencyID: "request", Kind: protocol.JobKindCommand, Operation: command.Name(), Revision: 1, Mode: descriptor.Mode, InputSchemaHash: descriptor.InputSchemaHash, OutputSchemaHash: descriptor.OutputSchemaHash, Input: json.RawMessage(`{"value":""}`), Deadline: time.Now().Add(time.Minute)}
	job.RequestContractVersion = protocol.RequestContractVersion
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageJob, Job: &job}); err != nil {
		t.Fatal(err)
	}
	<-started
	cancel := protocol.ChildCancel{JobID: job.JobID, AttemptToken: job.AttemptToken}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageCancel, Cancel: &cancel}); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Completion == nil || envelope.Completion.Status != "canceled" {
		t.Fatalf("completion = %+v", envelope)
	}
	_ = hostWriter.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestHostedRuntimeCancellationWhileWaitingForCapacity(t *testing.T) {
	hostReader, childOutput := io.Pipe()
	childInput, hostWriter := io.Pipe()
	runtime := New(Config{Kind: "queued-cancel-test", Contract: DefineContract("io.airlockrun.queued_cancel_test"), Name: "Queued cancel", Description: "Queued cancellation test.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}, MaxConcurrency: 1, Input: childInput, Output: childOutput, ErrorOutput: io.Discard})
	command := DefineCommand[runtimeInput, runtimeOutput](runtime.config.Contract, "wait", CommandOptions{Revision: 1, Mode: protocol.CommandModeJob})
	started := make(chan struct{})
	command.Handle(runtime, func(ctx Context, _ runtimeInput) (runtimeOutput, error) {
		close(started)
		<-ctx.Done()
		return runtimeOutput{}, ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- runtime.RunContext(context.Background(), nil) }()
	encoder, decoder := protocol.NewChildEncoder(hostWriter), protocol.NewChildDecoder(hostReader)
	initialization := protocol.ChildInitialize{ProtocolVersion: protocol.ChildProtocolVersion, InstallationID: "connector-1", StateDirectory: filepath.Join(t.TempDir(), "state"), Settings: json.RawMessage(`{}`)}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageInitialize, Initialize: &initialization}); err != nil {
		t.Fatal(err)
	}
	var envelope protocol.ChildEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	descriptor := command.Descriptor()
	job := func(id string) protocol.JobRequest {
		return protocol.JobRequest{RequestContractVersion: protocol.RequestContractVersion, JobID: id, AttemptToken: "attempt-" + id, IdempotencyID: "request-" + id, Kind: protocol.JobKindCommand, Operation: command.Name(), Revision: 1, Mode: descriptor.Mode, InputSchemaHash: descriptor.InputSchemaHash, OutputSchemaHash: descriptor.OutputSchemaHash, Input: json.RawMessage(`{"value":""}`), Deadline: time.Now().Add(time.Minute)}
	}
	first, second := job("first"), job("second")
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageJob, Job: &first}); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageJob, Job: &second}); err != nil {
		t.Fatal(err)
	}
	cancelSecond := protocol.ChildCancel{JobID: second.JobID, AttemptToken: second.AttemptToken}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageCancel, Cancel: &cancelSecond}); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Completion == nil || envelope.Completion.AttemptToken != second.AttemptToken || envelope.Completion.Status != "canceled" {
		t.Fatalf("queued completion = %+v", envelope.Completion)
	}
	cancelFirst := protocol.ChildCancel{JobID: first.JobID, AttemptToken: first.AttemptToken}
	if err := encoder.Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageCancel, Cancel: &cancelFirst}); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	_ = hostWriter.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeRejectsUnsupportedChildHandshake(t *testing.T) {
	var input, output bytes.Buffer
	initialization := protocol.ChildInitialize{ProtocolVersion: 1, InstallationID: "wrong-version", StateDirectory: t.TempDir(), Settings: json.RawMessage(`{}`)}
	if err := protocol.NewChildEncoder(&input).Encode(protocol.ChildEnvelope{Type: protocol.ChildMessageInitialize, Initialize: &initialization}); err != nil {
		t.Fatal(err)
	}
	runtime := New(Config{Kind: "child-version", Contract: DefineContract("io.airlockrun.child_version"), Name: "Child", Description: "Child handshake validation.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}, Input: &input, Output: &output})
	if err := runtime.RunContext(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "unsupported child protocol version 1") {
		t.Fatalf("unsupported version accepted as child handshake: %v", err)
	}
	if output.Len() != 0 {
		t.Fatal("invalid child initialization emitted readiness")
	}
}

func TestRuntimeRejectsStandaloneLifecycleCommands(t *testing.T) {
	runtime := New(Config{Kind: "only-hosted", Contract: DefineContract("io.airlockrun.only_hosted"), Name: "Hosted", Description: "Hosted only.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}, Input: bytes.NewReader(nil), Output: io.Discard})
	for _, command := range []string{"activate", "install", "configure", "upgrade", "rollback"} {
		t.Run(command, func(t *testing.T) {
			if err := runtime.RunContext(context.Background(), []string{command}); err == nil || !strings.Contains(err.Error(), "unknown command") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestIndeterminateIdempotencyRecordFailsLoud(t *testing.T) {
	runtime := New(Config{Kind: "idempotency", Contract: DefineContract("io.airlockrun.idempotency"), Name: "Idempotency", Description: "Idempotency test.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}})
	runtime.stateDir = t.TempDir()
	job := protocol.JobRequest{JobID: "new-job", AttemptToken: "new-attempt", IdempotencyID: "crashed", Deadline: time.Now().Add(time.Minute)}
	job.Kind, job.Mode = protocol.JobKindCommand, protocol.CommandModeJob
	job.RequestContractVersion = protocol.RequestContractVersion
	path := runtime.idempotencyPath(job)
	hash, err := idempotencyRequestHash(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.saveIdempotency(path, idempotencyRecord{Version: 2, Status: "indeterminate", JobID: "old-job", AttemptToken: "old-attempt", CreatedAt: time.Now(), Deadline: job.Deadline, RequestHash: hash}); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.executeOnce(context.Background(), job, func() (json.RawMessage, error) { return nil, errors.New("must not run") }); err == nil || !strings.Contains(err.Error(), "indeterminate") {
		t.Fatalf("error = %v", err)
	}
}

func requestRuntime(t *testing.T) *Runtime {
	t.Helper()
	runtime := New(Config{Kind: "requests", Contract: DefineContract("io.airlockrun.requests"), Name: "Requests", Description: "Request lifetime tests.", ArtifactVersion: "1", Targets: []string{PlatformLinuxAMD64}})
	runtime.stateDir = t.TempDir()
	return runtime
}

func requestJob() protocol.JobRequest {
	return protocol.JobRequest{RequestContractVersion: protocol.RequestContractVersion, JobID: "job", AttemptToken: "attempt", IdempotencyID: "request", Kind: protocol.JobKindCommand, Operation: "execute", Mode: protocol.CommandModeUnary, Input: json.RawMessage(`{}`), Deadline: time.Now().Add(time.Minute)}
}

func TestDirectoryQueuedMutationCancellation(t *testing.T) {
	for _, tt := range []struct {
		name  string
		kind  protocol.JobKind
		input string
	}{
		{"append", protocol.JobKindDirectoryWrite, `{"path":"file","append":true,"data":"eA=="}`},
		{"offset", protocol.JobKindDirectoryWrite, `{"path":"file","offset":0,"data":"eA=="}`},
		{"replace", protocol.JobKindDirectoryWrite, `{"path":"file","overwrite":true,"data":"eA=="}`},
		{"delete", protocol.JobKindDirectoryDelete, `{"path":"file"}`},
		{"move", protocol.JobKindDirectoryMove, `{"from":"file","to":"other"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "file"), []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				provider := LocalDirectory(root)
				defer provider.Close()
				if err := provider.lockMutation(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer provider.unlockMutation()
				directory := directoryRegistration{descriptor: protocol.DirectoryDescriptor{Write: true}, provider: provider}
				job := protocol.JobRequest{Kind: tt.kind, Input: json.RawMessage(tt.input)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() {
					_, err := new(Runtime).dispatchDirectoryOperation(&executionContext{Context: ctx, job: job}, directory, job)
					done <- err
				}()
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("mutation error = %v", err)
					}
				default:
					t.Fatal("canceled mutation is still waiting for the provider")
				}
			})
			files, err := os.ReadDir(root)
			if err != nil || len(files) != 1 {
				t.Fatalf("files after cancellation = %v, %v", files, err)
			}
			if body, err := os.ReadFile(filepath.Join(root, "file")); err != nil || string(body) != "original" {
				t.Fatalf("file after cancellation = %q, %v", body, err)
			}
		})
	}
}

func TestDirectoryAppendReplay(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	provider := LocalDirectory(t.TempDir())
	t.Cleanup(func() { _ = provider.Close() })
	runtime.directories["files"] = directoryRegistration{descriptor: protocol.DirectoryDescriptor{Name: "files", Revision: 1, Write: true}, provider: provider}
	if !slices.Contains(runtime.Manifest().Features, protocol.FeatureDirectoryWriteRangeV1) {
		t.Fatal("missing range write feature")
	}
	job.Kind, job.Operation, job.Revision = protocol.JobKindDirectoryWrite, "files", 1
	job.Input = json.RawMessage(`{"path":"file","append":true,"data":"eA=="}`)
	dispatch := func() (json.RawMessage, error) {
		return runtime.dispatchDirectory(&executionContext{Context: t.Context(), job: job}, job)
	}
	first, err := dispatch()
	if err != nil {
		t.Fatal(err)
	}
	job.AttemptToken = "redelivery"
	if output, err := dispatch(); err != nil || !bytes.Equal(output, first) {
		t.Fatalf("replay = %s, %v", output, err)
	}
	job.Input = json.RawMessage(`{"path":"file","offset":0,"data":"eA=="}`)
	if _, err := dispatch(); err == nil {
		t.Fatal("reused request with different write mode")
	}
	job.IdempotencyID = "interrupted"
	job.Input = json.RawMessage(`{"path":"file","append":true,"data":"eA=="}`)
	hash, err := idempotencyRequestHash(job)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.saveIdempotency(runtime.idempotencyPath(job), idempotencyRecord{Version: 2, Status: "indeterminate", Deadline: job.Deadline, RequestHash: hash, ReservedBytes: idempotencyRecordReserve}); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch(); err == nil || !strings.Contains(err.Error(), "indeterminate") {
		t.Fatalf("interrupted append = %v", err)
	}
	if entry, err := provider.Stat("file"); err != nil || entry.Size != 1 {
		t.Fatalf("append result = %+v, %v", entry, err)
	}
}

func TestDirectoryOutcomeBoundAtJournalCapacity(t *testing.T) {
	for _, kind := range []protocol.JobKind{protocol.JobKindDirectoryList, protocol.JobKindDirectoryRead} {
		t.Run(string(kind), func(t *testing.T) {
			runtime, job := requestRuntime(t), requestJob()
			root := t.TempDir()
			provider := LocalDirectory(root, LocalDirectoryOptions{MaxReadBytes: 2 << 20})
			t.Cleanup(func() { _ = provider.Close() })
			job.Kind, job.Operation, job.Revision = kind, "files", 1
			if kind == protocol.JobKindDirectoryList {
				// JSON escaping repeats a large parent in every entry while the
				// actual filesystem path stays within macOS's total path limit.
				relative := strings.Repeat("&", 200)
				dir := filepath.Join(root, relative)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range 1000 {
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("child-%04d", i)), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				job.Input, _ = json.Marshal(protocol.DirectoryListRequest{Path: relative, Limit: 1000})
			} else {
				if err := os.WriteFile(filepath.Join(root, "large"), bytes.Repeat([]byte("x"), 1<<20), 0o600); err != nil {
					t.Fatal(err)
				}
				job.Input = json.RawMessage(`{"path":"large"}`)
			}
			directory := directoryRegistration{descriptor: protocol.DirectoryDescriptor{Revision: 1, List: true, Read: true}, provider: provider}
			runtime.directories["files"] = directory
			raw, err := runtime.dispatchDirectoryOperation(&executionContext{Context: t.Context(), job: job}, directory, job)
			if err != nil || len(raw) <= 1200000 {
				t.Fatalf("real oversized directory result = %d bytes, %v", len(raw), err)
			}
			stored := job
			stored.IdempotencyID = "capacity-reservation"
			hash, err := idempotencyRequestHash(stored)
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.saveIdempotency(runtime.idempotencyPath(stored), idempotencyRecord{Version: 2, Status: "indeterminate", Deadline: stored.Deadline, RequestHash: hash, ReservedBytes: maxIdempotencyBytes - idempotencyRecordReserve}); err != nil {
				t.Fatal(err)
			}
			output, first := runtime.dispatchDirectory(&executionContext{Context: t.Context(), job: job}, job)
			if first == nil || !strings.Contains(first.Error(), "output exceeds request payload limit") || len(output) != 0 {
				t.Fatalf("oversized result = %d bytes, %v", len(output), first)
			}
			record, found, err := runtime.loadIdempotency(runtime.idempotencyPath(job))
			if err != nil || !found || record.Status != "failed" || len(record.Output) != 0 || record.Error != first.Error() {
				t.Fatalf("durable failure = %+v, %v", record, err)
			}
			info, err := os.Stat(runtime.idempotencyPath(job))
			if err != nil || info.Size() > idempotencyRecordReserve {
				t.Fatalf("record bound = %v, %v", info, err)
			}
			count, used, err := runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), time.Now())
			if err != nil || count != 2 || used > maxIdempotencyBytes {
				t.Fatalf("journal bound = %d / %d, %v", count, used, err)
			}
			// Close the filesystem root: a duplicate cannot obtain the same outcome
			// by executing the provider again; it must observe the saved failure.
			if err := provider.Close(); err != nil {
				t.Fatal(err)
			}
			provider.path = filepath.Join(root, "absent")
			job.AttemptToken = "duplicate"
			output, duplicate := runtime.dispatchDirectory(&executionContext{Context: t.Context(), job: job}, job)
			if duplicate == nil || duplicate.Error() != first.Error() || len(output) != 0 {
				t.Fatalf("duplicate = %s, %v", output, duplicate)
			}
		})
	}
}

func TestRequestSerializedOutcomeAndMetadataBound(t *testing.T) {
	for _, scenario := range []string{"escaped output", "escaped error", "long error", "large metadata"} {
		t.Run(scenario, func(t *testing.T) {
			runtime, job := requestRuntime(t), requestJob()
			if scenario == "large metadata" {
				job.AttemptToken = strings.Repeat("<", maxIdempotencyMetadataBytes)
			}
			calls := 0
			execute := func() (json.RawMessage, error) {
				calls++
				switch scenario {
				case "escaped output":
					return json.RawMessage(`"` + strings.Repeat("<", protocol.MaxJobPayloadBytes-2) + `"`), nil
				case "escaped error":
					return nil, errors.New(strings.Repeat("\x00", maxIdempotencyErrorBytes))
				case "long error":
					return nil, errors.New(strings.Repeat("x", maxIdempotencyErrorBytes+1))
				default:
					return json.RawMessage(`{}`), nil
				}
			}
			runtime.commands[job.Operation] = commandRegistration{
				descriptor: protocol.CommandDescriptor{Mode: job.Mode}, timeout: time.Minute,
				maxInputBytes: protocol.MaxJobPayloadBytes, maxOutputBytes: protocol.MaxJobPayloadBytes,
				handle: func(Context, json.RawMessage) (json.RawMessage, error) { return execute() },
			}
			_, first := runtime.dispatchCommand(&executionContext{Context: t.Context(), job: job}, job)
			if first == nil {
				t.Fatal("oversized outcome/metadata accepted")
			}
			if scenario == "large metadata" {
				if calls != 0 || !strings.Contains(first.Error(), "metadata exceeds") {
					t.Fatalf("metadata admitted effects: %d / %v", calls, first)
				}
				if _, err := os.Stat(runtime.idempotencyPath(job)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unadmitted metadata left record: %v", err)
				}
				return
			}
			_, duplicate := runtime.dispatchCommand(&executionContext{Context: t.Context(), job: job}, job)
			if duplicate == nil || duplicate.Error() != first.Error() || calls != 1 {
				t.Fatalf("effect replay = %d, %v / %v", calls, first, duplicate)
			}
			body, err := os.ReadFile(runtime.idempotencyPath(job))
			if err != nil || len(body) > idempotencyRecordReserve {
				t.Fatalf("serialized record = %d, %v", len(body), err)
			}
			var record idempotencyRecord
			if err := json.Unmarshal(body, &record); err != nil || record.Status != "failed" || len(record.Output) != 0 {
				t.Fatalf("failure record = %+v, %v", record, err)
			}
			if scenario == "long error" && record.Error != "connector: operation failed with an error exceeding the durable error limit" {
				t.Fatalf("error was truncated rather than replaced: %q", record.Error)
			}
		})
	}
}

func TestRequestReplayBindsContentAndOriginalDeadline(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	calls := 0
	execute := func() (json.RawMessage, error) { calls++; return json.RawMessage(`{"ok":true}`), nil }
	if _, err := runtime.executeOnce(t.Context(), job, execute); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		change    func(*protocol.JobRequest)
		wantError bool
	}{
		{"new attempt", func(j *protocol.JobRequest) { j.AttemptToken = "retry" }, false},
		{"input changed", func(j *protocol.JobRequest) { j.Input = json.RawMessage(`{"different":true}`) }, true},
		{"deadline extended", func(j *protocol.JobRequest) { j.Deadline = j.Deadline.Add(time.Minute) }, true},
		{"operation changed", func(j *protocol.JobRequest) { j.Operation = "other" }, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			retry := job
			tt.change(&retry)
			_, err := runtime.executeOnce(t.Context(), retry, execute)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if calls != 1 {
		t.Fatalf("handler executed %d times", calls)
	}
}

func TestExpiredReplayCannotExecuteAfterCleanup(t *testing.T) {
	for _, status := range []string{"completed", "failed", "indeterminate"} {
		t.Run(status, func(t *testing.T) {
			runtime, job := requestRuntime(t), requestJob()
			if status == "indeterminate" {
				job.Mode = protocol.CommandModeJob
			}
			job.Deadline = time.Now().Add(-2 * idempotencyDeliveryMargin)
			hash, err := idempotencyRequestHash(job)
			if err != nil {
				t.Fatal(err)
			}
			path := runtime.idempotencyPath(job)
			if err := runtime.saveIdempotency(path, idempotencyRecord{Version: 2, Status: status, Deadline: job.Deadline, RequestHash: hash}); err != nil {
				t.Fatal(err)
			}
			count, _, err := runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), time.Now())
			if err != nil || count != 0 {
				t.Fatalf("cleanup = %d, %v", count, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("record retained: %v", err)
			}
			_, err = runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { t.Fatal("expired request executed"); return nil, nil })
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("retry = %v", err)
			}
		})
	}
}

func TestCleanupRetainsDeliveryMarginAndInflightUnknownOutcome(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	hash, err := idempotencyRequestHash(job)
	if err != nil {
		t.Fatal(err)
	}
	path := runtime.idempotencyPath(job)
	if err := runtime.saveIdempotency(path, idempotencyRecord{Version: 2, Status: "indeterminate", Deadline: job.Deadline, RequestHash: hash, ReservedBytes: idempotencyRecordReserve}); err != nil {
		t.Fatal(err)
	}
	count, _, err := runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), job.Deadline.Add(idempotencyDeliveryMargin-time.Nanosecond))
	if err != nil || count != 1 {
		t.Fatalf("margin = %d, %v", count, err)
	}
	lock, err := acquireFileLock(t.Context(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	count, _, err = runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), job.Deadline.Add(idempotencyDeliveryMargin))
	if err != nil || count != 1 {
		t.Fatalf("inflight = %d, %v", count, err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	count, _, err = runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), job.Deadline.Add(idempotencyDeliveryMargin))
	if err != nil || count != 0 {
		t.Fatalf("released = %d, %v", count, err)
	}
}

func TestRequestStorageCapacityAndLongTaskIsolation(t *testing.T) {
	for _, mode := range []protocol.CommandMode{protocol.CommandModeUnary, protocol.CommandModeJob} {
		t.Run(string(mode), func(t *testing.T) {
			runtime := requestRuntime(t)
			stored := requestJob()
			stored.Mode = mode
			// Capacity fixtures stay live throughout durable setup. The admission
			// requests get their own one-minute budgets after all fixture fsyncs.
			stored.Deadline = time.Now().Add(24 * time.Hour)
			setupStarted := time.Now()
			for i := 0; i < maxIdempotencyRecords; i++ {
				stored.IdempotencyID = fmt.Sprintf("stored-%d", i)
				hash, err := idempotencyRequestHash(stored)
				if err != nil {
					t.Fatal(err)
				}
				if err := runtime.saveIdempotency(runtime.idempotencyPath(stored), idempotencyRecord{Version: 2, Status: "completed", Deadline: stored.Deadline, RequestHash: hash}); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("durably seeded %d records in %s", maxIdempotencyRecords, time.Since(setupStarted))
			for _, state := range []string{"canceled", "expired"} {
				t.Run(state, func(t *testing.T) {
					job := requestJob()
					job.Mode = mode
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					want := context.Canceled
					if state == "canceled" {
						cancel()
					} else {
						job.Deadline = time.Now().Add(-time.Nanosecond)
						want = context.DeadlineExceeded
					}
					if _, err := runtime.executeOnce(ctx, job, func() (json.RawMessage, error) { t.Fatal("canceled or expired request executed"); return nil, nil }); !errors.Is(err, want) {
						t.Fatalf("admission = %v, want %v", err, want)
					}
				})
			}
			job := requestJob()
			job.Mode = mode
			if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { t.Fatal("full storage executed"); return nil, nil }); err == nil || !strings.Contains(err.Error(), "full") {
				t.Fatalf("admission = %v", err)
			}
			job = requestJob()
			if mode == protocol.CommandModeUnary {
				job.Mode = protocol.CommandModeJob
			} else {
				job.Mode = protocol.CommandModeUnary
			}
			if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }); err != nil {
				t.Fatalf("other lifetime storage blocked: %v", err)
			}
		})
	}
}

func TestRequestCancellationAndContractMismatchNeverExecute(t *testing.T) {
	for _, tt := range []struct {
		name     string
		change   func(*protocol.JobRequest)
		canceled bool
	}{
		{"canceled", func(*protocol.JobRequest) {}, true},
		{"unversioned", func(j *protocol.JobRequest) { j.RequestContractVersion = 0 }, false},
		{"version one", func(j *protocol.JobRequest) { j.RequestContractVersion = 1 }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runtime, job := requestRuntime(t), requestJob()
			tt.change(&job)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			if _, err := runtime.executeOnce(ctx, job, func() (json.RawMessage, error) { t.Fatal("invalid request executed"); return nil, nil }); err == nil {
				t.Fatal("invalid request accepted")
			}
		})
	}
}

func TestRequestStorageByteCapacityAndExpiryReclamation(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	stored := job
	stored.IdempotencyID = "reserved"
	hash, err := idempotencyRequestHash(stored)
	if err != nil {
		t.Fatal(err)
	}
	path := runtime.idempotencyPath(stored)
	record := idempotencyRecord{Version: 2, Status: "indeterminate", Deadline: stored.Deadline, RequestHash: hash, ReservedBytes: maxIdempotencyBytes}
	if err := runtime.saveIdempotency(path, record); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { t.Fatal("byte capacity exceeded"); return nil, nil }); err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatalf("admission = %v", err)
	}
	record.Deadline = time.Now().Add(-2 * idempotencyDeliveryMargin)
	if err := runtime.saveIdempotency(path, record); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }); err != nil {
		t.Fatalf("reclaimed admission = %v", err)
	}
}

func TestVersionOneJournalIsNotReinterpreted(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	path := filepath.Join(runtime.stateDir, "jobs", "preserved.json")
	if err := atomicWrite(path, []byte(`{"version":1,"status":"indeterminate"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil }); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != `{"version":1,"status":"indeterminate"}` {
		t.Fatalf("preserved journal = %s, %v", body, err)
	}
}

func TestCanceledAdmissionPreservesLiveOrphanLock(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	path := runtime.idempotencyPath(job) + ".lock"
	lock, err := acquireFileLock(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = runtime.executeOnce(ctx, job, func() (json.RawMessage, error) { t.Fatal("canceled admission executed"); return nil, nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admission = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("live lock unlinked: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	count, _, err := runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), time.Now())
	if err != nil || count != 0 {
		t.Fatalf("orphan cleanup = %d, %v", count, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan retained: %v", err)
	}
}

func TestJournalCrashFixture(t *testing.T) {
	dir := os.Getenv("AGENTSDK_JOURNAL_CRASH_FIXTURE")
	if dir == "" {
		return
	}
	job := requestJob()
	runtime := &Runtime{stateDir: dir}
	path := runtime.idempotencyPath(job)
	lock, err := acquireFileLock(t.Context(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	temporary, err := os.CreateTemp(filepath.Dir(path), ".write-"+filepath.Base(path)+"-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := temporary.Write(make([]byte, protocol.MaxJobPayloadBytes)); err != nil {
		t.Fatal(err)
	}
	if err := temporary.Sync(); err != nil {
		t.Fatal(err)
	}
	// Process termination releases OS locks but leaves both files on disk.
	os.Exit(0)
}

func TestCrashOrphanLockAndPartialWriteAreReclaimed(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	command := exec.Command(os.Args[0], "-test.run=^TestJournalCrashFixture$")
	command.Env = append(os.Environ(), "AGENTSDK_JOURNAL_CRASH_FIXTURE="+runtime.stateDir)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("crash fixture: %v\n%s", err, output)
	}
	dir := runtime.idempotencyDirectory(job)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("crash files = %v, %v", entries, err)
	}
	var bytes int64
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		bytes += info.Size()
	}
	if bytes != protocol.MaxJobPayloadBytes {
		t.Fatalf("crash output bytes = %d", bytes)
	}
	count, size, err := runtime.compactIdempotency(t.Context(), dir, time.Now())
	if err != nil || count != 0 || size != 0 {
		t.Fatalf("cleanup = %d, %d, %v", count, size, err)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("orphan files retained = %v, %v", entries, err)
	}
}

func TestLivePartialWriteAndUnknownOwnerConsumeCapacity(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	path := runtime.idempotencyPath(job)
	lock, err := acquireFileLock(t.Context(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(filepath.Dir(path), ".write-"+filepath.Base(path)+"-partial")
	if err := os.WriteFile(temporary, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(filepath.Dir(path), ".write-unknown-owner")
	if err := os.WriteFile(unknown, []byte("unidentified"), 0o600); err != nil {
		t.Fatal(err)
	}
	count, size, err := runtime.compactIdempotency(t.Context(), filepath.Dir(path), time.Now())
	if err != nil || count != 3 || size != int64(len("partialunidentified")) {
		t.Fatalf("live accounting = %d, %d, %v", count, size, err)
	}
	if _, err := os.Stat(temporary); err != nil {
		t.Fatalf("live partial write removed: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	count, size, err = runtime.compactIdempotency(t.Context(), filepath.Dir(path), time.Now())
	if err != nil || count != 1 || size != int64(len("unidentified")) {
		t.Fatalf("unknown accounting = %d, %d, %v", count, size, err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("unknown owner file removed: %v", err)
	}
}

func TestReplayWaiterDoesNotBlockIndependentAdmission(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	started, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	results := make(chan error, 2)
	execute := func() (json.RawMessage, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-finish
		return json.RawMessage(`{"ok":true}`), nil
	}
	go func() { _, err := runtime.executeOnce(t.Context(), job, execute); results <- err }()
	<-started
	retry := job
	retry.AttemptToken = "retry"
	go func() { _, err := runtime.executeOnce(t.Context(), retry, execute); results <- err }()
	other := job
	other.IdempotencyID = "other"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := runtime.executeOnce(ctx, other, func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil })
	close(finish)
	if err != nil {
		t.Fatalf("independent admission blocked by waiter: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("replayed request executed %d times", calls.Load())
	}
}

func TestDirectoryTransferUsesExecutionDeadlineAndLongTaskJournal(t *testing.T) {
	runtime, job := requestRuntime(t), requestJob()
	job.Kind, job.Mode = protocol.JobKindDirectoryExport, protocol.CommandModeJob
	job.Deadline = time.Now().Add(24 * time.Hour)
	if filepath.Base(runtime.idempotencyDirectory(job)) != "tasks-v2" {
		t.Fatal("directory transfer uses immediate request journal")
	}
	if _, err := runtime.executeOnce(t.Context(), job, func() (json.RawMessage, error) { return json.RawMessage(`{"parts":[]}`), nil }); err != nil {
		t.Fatal(err)
	}
	count, _, err := runtime.compactIdempotency(t.Context(), runtime.idempotencyDirectory(job), time.Now().Add(protocol.RequestTTL+idempotencyDeliveryMargin))
	if err != nil || count != 1 {
		t.Fatalf("transfer execution record expired with admission: %d, %v", count, err)
	}
}

func TestDirectoryTransferRejectsImmediateDelivery(t *testing.T) {
	for _, kind := range []protocol.JobKind{protocol.JobKindDirectoryImport, protocol.JobKindDirectoryExport} {
		t.Run(string(kind), func(t *testing.T) {
			runtime, job := requestRuntime(t), requestJob()
			runtime.directories["files"] = directoryRegistration{descriptor: protocol.DirectoryDescriptor{Revision: 1}}
			job.Kind, job.Operation, job.Revision = kind, "files", 1
			_, err := runtime.dispatchDirectory(&executionContext{Context: t.Context(), job: job}, job)
			if err == nil || !strings.Contains(err.Error(), "require durable job-mode") {
				t.Fatalf("immediate transfer delivery = %v", err)
			}
		})
	}
}

func TestDirectoryExportProgress(t *testing.T) {
	for _, tt := range []struct {
		name, data, failure string
		failPart            int
		want                []int64
	}{
		{"short last part", "abcdefg", "", 0, []int64{0, 3, 6, 7}},
		{"empty", "", "", 0, []int64{0}},
		{"parts field", "abc", `unknown field "parts"`, 0, []int64{}},
		{"wrong job", "abc", "does not match job", 0, []int64{}},
		{"first rejected", "abc", "HTTP 503", 1, []int64{0}},
		{"second rejected", "abcdefg", "HTTP 503", 2, []int64{0, 3}},
		{"flush partial batch", strings.Repeat("x", 300), "HTTP 503", 4, []int64{0, 3, 9}},
		{"redirect to GET", "abc", "changed HTTP method", 1, []int64{0}},
		{"bad checksum", "abc", "checksum mismatch", 0, []int64{0, 3}},
		{"many parts", strings.Repeat("x", 300), "", 0, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var puts atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				puts.Add(1)
				part, err := strconv.Atoi(strings.TrimPrefix(r.RequestURI, exportPath))
				if err != nil || part < 1 || r.RequestURI != fmt.Sprintf("%s%d", exportPath, part) || r.Header.Get("X-Airlock-Upload-Token") != "private-grant" {
					t.Errorf("unexpected export request: %s, %v", r.RequestURI, r.Header)
					return
				}
				body, err := io.ReadAll(r.Body)
				if tt.failPart > 0 && part > tt.failPart && err != nil {
					return // The failed predecessor cancels its in-flight successor.
				}
				start := (part - 1) * 3
				if err != nil || r.Method != http.MethodPut || start >= len(tt.data) || string(body) != tt.data[start:min(start+3, len(tt.data))] {
					t.Errorf("part %d: %s %q, err=%v", part, r.Method, body, err)
				}
				if part == tt.failPart {
					if tt.failure == "changed HTTP method" {
						http.Redirect(w, r, "/other", http.StatusSeeOther)
					} else {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				w.Header().Set("ETag", "private-etag")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			provider := LocalDirectory(t.TempDir(), LocalDirectoryOptions{HTTPClient: server.Client()})
			t.Cleanup(func() { _ = provider.Close() })
			provider.setOrigins([]string{server.URL})
			if _, err := provider.Write(protocol.DirectoryWriteRequest{Path: "private.bin", Data: []byte(tt.data)}); err != nil {
				t.Fatal(err)
			}
			runtime, job := requestRuntime(t), requestJob()
			var frames bytes.Buffer
			runtime.encoder = protocol.NewChildEncoder(&frames)
			runtime.directories["files"] = directoryRegistration{descriptor: protocol.DirectoryDescriptor{Revision: 1, Read: true}, provider: provider}
			job.Kind, job.Mode, job.Operation, job.Revision = protocol.JobKindDirectoryExport, protocol.CommandModeJob, "files", 1
			request := protocol.DirectoryExportRequest{Path: "private.bin", PartSize: 3, Grant: testExportGrant(server.URL)}
			if tt.failure == "checksum mismatch" {
				request.Grant.ExpectedSHA256 = strings.Repeat("0", 64)
			}
			if tt.name == "wrong job" {
				request.Grant.URL = strings.Replace(request.Grant.URL, "/job/", "/other/", 1)
			}
			var err error
			job.Input, err = json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if tt.name == "parts field" {
				job.Input = append(job.Input[:len(job.Input)-1], `,"parts":[{"number":1,"url":"https://example.com"}]}`...)
			}
			ctx, cancel, key, err := runtime.prepareDispatch(t.Context(), job)
			if err != nil {
				t.Fatal(err)
			}
			completion := runtime.dispatch(ctx, cancel, key, job, make(chan struct{}, 1))
			if tt.failure != "" {
				if completion.Status != "error" || !strings.Contains(completion.Error, tt.failure) || len(completion.Output) != 0 {
					t.Fatalf("completion = %+v", completion)
				}
			} else {
				var output protocol.DirectoryExportResponse
				if completion.Status != "success" || strictUnmarshal(completion.Output, &output) != nil || output.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(tt.data))) || output.Size != int64(len(tt.data)) || bytes.Contains(completion.Output, []byte(`"parts"`)) || int(puts.Load()) != (len(tt.data)+2)/3 {
					t.Fatalf("completion = %+v, output = %+v", completion, output)
				}
			}
			if strings.Contains(frames.String(), "private") {
				t.Fatal("progress contains private transfer data")
			}
			decoder := protocol.NewChildDecoder(&frames)
			var counts []int64
			for {
				var frame protocol.ChildEnvelope
				if err := decoder.Decode(&frame); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				event := frame.Event
				if frame.Type != protocol.ChildMessageEvent || event == nil || event.AttemptToken != job.AttemptToken || event.Sequence != int64(len(counts)+1) || event.Time.IsZero() || event.Time.Location() != time.UTC || event.Phase != "uploading" || event.Message != "" || event.Total != int64(len(tt.data)) {
					t.Fatalf("unexpected progress frame: %+v", event)
				}
				if len(counts) != 0 && event.Completed <= counts[len(counts)-1] {
					t.Fatalf("non-increasing progress: %v then %d", counts, event.Completed)
				}
				counts = append(counts, event.Completed)
			}
			if tt.want != nil {
				// A rejected lookahead can cancel the preceding response before
				// the transport acknowledges it, even after its bytes arrived.
				if tt.failPart == 2 && slices.Equal(counts, []int64{0}) || tt.failPart == 4 && slices.Equal(counts, []int64{0, 3, 6}) {
					return
				}
				if !slices.Equal(counts, tt.want) {
					t.Fatalf("progress = %v, want %v", counts, tt.want)
				}
			} else if len(counts) < 3 || len(counts) > maxExportProgressEvents || counts[0] != 0 || counts[len(counts)-1] != int64(len(tt.data)) {
				t.Fatalf("unbounded or incomplete progress: %v", counts)
			}
		})
	}
}
