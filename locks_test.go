package agentsdk

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk/wire"
)

func TestApplicationLockUsesExactCredentialAndRedactsMessage(t *testing.T) {
	const secret = "private-configuration-secret"
	var resolved string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer exact-credential" {
			t.Error("wrong app authority")
		}
		switch {
		case r.URL.Path == "/api/agent/locks/resolve":
			var req wire.UnlockApplicationRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			resolved = req.LockID
			w.Write([]byte(`{}`))
		case r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(wire.ListApplicationLocksResponse{Locks: []wire.ApplicationLockInfo{{LockID: "exact-lock", Owner: "application"}}})
		default:
			var req wire.LockApplicationRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if strings.Contains(req.MessageMarkdown, secret) || !strings.Contains(req.MessageMarkdown, "[REDACTED]") {
				t.Error("public lock did not redact configured secret")
			}
			json.NewEncoder(w).Encode(wire.LockApplicationResponse{LockID: "exact-lock"})
		}
	}))
	defer server.Close()
	a := &Agent{phase: agentStarting, client: newAirlockClient(server.URL, "exact-credential", server.Client()), sensitiveSet: map[string]struct{}{secret: {}}}
	id, err := a.Lock(t.Context(), ApplicationLock{MessageMarkdown: "Configure " + secret, Diagnostics: LockDiagnostics{Code: "missing_environment"}})
	if err != nil || id != "exact-lock" {
		t.Fatal(id, err)
	}
	locks, err := a.Locks(t.Context())
	if err != nil || len(locks) != 1 || locks[0].LockID != id {
		t.Fatal(locks, err)
	}
	if err := a.Unlock(t.Context(), id); err != nil || resolved != id {
		t.Fatal(resolved, err)
	}
}
