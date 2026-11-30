package agentsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
)

func TestApplicationTaskObservationAndCancellation(t *testing.T) {
	id := uuid.NewString()
	var reads, cancels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/jobs/"+id || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("incorrect task/caller coordinate: %s %+v", r.URL.Path, r.Header)
		}
		if r.Method == http.MethodDelete {
			cancels.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		status := "queued"
		var output json.RawMessage
		if reads.Add(1) >= 2 {
			status, output = "succeeded", json.RawMessage(`{"answer":42}`)
		}
		_ = json.NewEncoder(w).Encode(wire.GetJobResponse{Job: wire.JobInfo{ID: id, AgentID: "provider", Status: status, Output: output, SourceRunID: "provider-tool-run"}})
	}))
	defer server.Close()
	a := newTestAgent(t, server.URL)
	info, err := a.WaitTask(t.Context(), "job:"+id, time.Second)
	if err != nil || info.Status != "succeeded" || string(info.Output) != `{"answer":42}` || info.AgentID != "provider" || info.SourceRunID != "provider-tool-run" || reads.Load() != 2 || cancels.Load() != 0 {
		t.Fatalf("native task snapshot=%+v error=%v reads=%d cancels=%d", info, err, reads.Load(), cancels.Load())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.WaitTask(ctx, "job:"+id, time.Second); !errors.Is(err, context.Canceled) || reads.Load() != 2 || cancels.Load() != 0 {
		t.Fatal("cancelled observation performed I/O or cancelled durable work")
	}
	if err := a.CancelTask(t.Context(), "job:"+id); err != nil || cancels.Load() != 1 {
		t.Fatalf("explicit cancellation=%v calls=%d", err, cancels.Load())
	}
	for _, invalid := range []string{id, "job:../secret", "developer:" + id} {
		if _, err := a.GetTask(t.Context(), invalid); err == nil {
			t.Fatalf("invalid task handle accepted: %s", invalid)
		}
	}
	if reads.Load() != 2 || cancels.Load() != 1 {
		t.Fatal("invalid handles dispatched requests")
	}
}

func TestApplicationTaskDoesNotInventSuccess(t *testing.T) {
	id := uuid.NewString()
	for _, tc := range []struct {
		name, status string
		responseID   string
		httpStatus   int
		wantError    bool
	}{
		{"failed snapshot", "failed", id, 200, false},
		{"unknown state", "", id, 200, true},
		{"wrong identity", "succeeded", uuid.NewString(), 200, true},
		{"revoked caller", "", "", 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.httpStatus)
				_ = json.NewEncoder(w).Encode(wire.GetJobResponse{Job: wire.JobInfo{ID: tc.responseID, AgentID: "provider", Status: tc.status, LastError: "recorded provider failure"}})
			}))
			defer server.Close()
			a := newTestAgent(t, server.URL)
			info, err := a.WaitTask(t.Context(), "job:"+id, 0)
			if (err != nil) != tc.wantError || calls.Load() != 1 {
				t.Fatalf("snapshot=%+v error=%v requests=%d", info, err, calls.Load())
			}
			if !tc.wantError && (info.Status != "failed" || info.LastError != "recorded provider failure") {
				t.Fatal("failed task was disguised or retried")
			}
		})
	}
}
