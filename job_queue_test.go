package agentsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/airlockrun/agentsdk/wire"
)

func TestJobQueueFullErrorDecoding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(wire.JobQueueFullResponse{Code: "job_queue_full", Error: "queue is full", Retryable: true, RuntimeID: "runtime", Limit: 1000, ObservedCount: 1000, CountRelation: "at_least"})
	}))
	defer server.Close()
	c := newAirlockClient(server.URL, "token", server.Client())
	err := c.doJSON(context.Background(), http.MethodPost, "/api/agent/jobs", nil, nil)
	var full *JobQueueFullError
	if !errors.As(err, &full) || full.Code != "job_queue_full" || !full.Retryable || full.Limit != 1000 || full.ObservedCount != 1000 || full.CountRelation != "at_least" || full.Error() != "queue is full" {
		t.Fatalf("typed rejection: %#v %v", full, err)
	}
	err = c.doJSON(context.Background(), http.MethodPost, "/other", nil, nil)
	if errors.As(err, &full) {
		t.Fatal("unrelated 429 treated as job quota")
	}
}
