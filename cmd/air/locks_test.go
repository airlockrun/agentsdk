package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestLocksCLIUsesExactOperatorTargetAndDoesNotReplay(t *testing.T) {
	const lock = "22222222-2222-2222-2222-222222222222"
	for _, tt := range []struct {
		name       string
		authorized bool
		status     int
	}{{"authorized", true, 202}, {"revoked", false, 202}, {"unknown acceptance", true, 503}} {
		t.Run(tt.name, func(t *testing.T) {
			posts := 0
			server := setupEnvCommand(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if !strings.HasSuffix(r.URL.Path, "/locks") {
						t.Errorf("wrong target: %s", r.URL.Path)
					}
					json.NewEncoder(w).Encode(map[string]any{"locks": []any{map[string]any{"id": lock, "owner": "platform"}}, "canRecover": tt.authorized})
					return
				}
				posts++
				var body map[string]string
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["lockId"] != lock || !strings.HasSuffix(r.URL.Path, "/locks/recover") {
					t.Error("wrong recovery identity", body, err)
				}
				w.WriteHeader(tt.status)
				if tt.status == 202 {
					w.Write([]byte(`{"id":"task:exact","kind":"upgrade","status":"queued"}`))
				} else {
					w.Write([]byte(`{"error":"unavailable"}`))
				}
			})
			defer server.Close()
			output, err := invokeFixture(t, "locks", "recover", lock, "--json")
			if (err == nil) != (tt.authorized && tt.status == 202) {
				t.Fatal("wrong admission outcome", err, output)
			}
			want := 0
			if tt.authorized {
				want = 1
			}
			if posts != want {
				t.Fatal("replayed or unauthorized lock recovery", posts)
			}
			if strings.Contains(output, testAccessToken) {
				t.Fatal("operator token leaked")
			}
		})
	}
}
