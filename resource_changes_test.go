package agentsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
)

func TestResourceChangeCallbackCanEnqueueAndReturnWithoutAcceptance(t *testing.T) {
	change := ResourceChange{ID: uuid.NewString(), ResourceType: "app", Slug: "catalog", Status: "pending", Before: json.RawMessage(`{"description":"old"}`), After: json.RawMessage(`{"description":"new behavior"}`)}
	var requests []string
	accepted := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agent/changes/app/catalog":
			json.NewEncoder(w).Encode(wire.ResourceChangesResponse{Changes: []ResourceChange{change}})
		case "/api/agent/jobs":
			var req wire.EnqueueJobRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			requests = append(requests, req.ID)
			json.NewEncoder(w).Encode(wire.EnqueueJobResponse{Job: wire.JobInfo{ID: req.ID, HandlerName: req.Name, HandlerVersion: req.Version, InputSchemaHash: req.InputSchemaHash, OutputSchemaHash: req.OutputSchemaHash, Status: "queued"}})
		case "/api/agent/changes/app/catalog/accept":
			accepted++
			w.Write([]byte(`{}`))
		default:
			t.Error("unexpected route", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a := newTestAgent(t, server.URL)
	type input struct {
		ChangeID string `json:"changeId"`
	}
	job := RegisterJob(a, &Job[input, struct{}]{Name: "assess", Version: 1, Description: "Assess compatibility", Timeout: time.Minute, MaxAttempts: 3, MaxConcurrency: 1, Handler: func(context.Context, JobContext, input) (struct{}, error) { return struct{}{}, nil }})
	callbacks := 0
	a.RegisterApp(&App{Slug: "catalog", Name: "Catalog", Description: "Products", OnChange: func(ctx context.Context, c ResourceChange) error {
		callbacks++
		if string(c.After) != string(change.After) {
			t.Fatal("callback omitted whole current metadata")
		}
		id := uuid.NewSHA1(uuid.MustParse(c.ID), []byte("assess")).String()
		_, err := job.Enqueue(ctx, id, input{ChangeID: c.ID})
		return err
	}})
	notification := a.jobs[jobKey{name: wire.ResourceChangeHandler, version: 1}]
	raw, _ := json.Marshal(ResourceChange{ID: change.ID, ResourceType: "app", Slug: "catalog"})
	for _, runID := range []string{"first-attempt", "second-attempt"} {
		run := newRun(a, runID, "", "", context.Background())
		run.invocationToken = "exact-proof"
		if _, err := notification.handler(contextWithRun(t.Context(), run), JobContext{ID: change.ID, Attempt: 1}, raw); err != nil {
			t.Fatal(err)
		}
	}
	if callbacks != 2 || len(requests) != 2 || requests[0] != requests[1] || accepted != 0 {
		t.Fatal("callback completion accepted change or lost stable job key", callbacks, requests, accepted)
	}
}

func TestResourceChangeAcceptedReceiptDoesNotReplayCallback(t *testing.T) {
	change := ResourceChange{ID: uuid.NewString(), ResourceType: "app", Slug: "catalog", Status: "accepted"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(wire.ResourceChangesResponse{Changes: []ResourceChange{change}})
	}))
	defer server.Close()
	a := newTestAgent(t, server.URL)
	a.RegisterApp(&App{Slug: "catalog", Name: "Catalog", Description: "Products", OnChange: func(context.Context, ResourceChange) error { t.Fatal("accepted receipt replayed callback"); return nil }})
	raw, _ := json.Marshal(change)
	if _, err := a.jobs[jobKey{name: wire.ResourceChangeHandler, version: 1}].handler(t.Context(), JobContext{ID: change.ID, Attempt: 2}, raw); err != nil {
		t.Fatal(err)
	}
}
