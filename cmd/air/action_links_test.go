package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestNonsecretEnvironmentPayloadSeparator(t *testing.T) {
	posts := 0
	server := setupEnvCommand(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprint(w, `{"envVars":[{"slug":"OPTIONS","isSecret":false}]}`)
			return
		}
		posts++
		var body struct {
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Value != "--verbose" {
			t.Errorf("changed payload: %v %+v", err, body)
		}
		w.WriteHeader(204)
	})
	defer server.Close()
	if output, err := invokeFixture(t, "env", "set", "OPTIONS", "--", "--verbose"); err != nil || posts != 1 {
		t.Fatalf("non-secret payload refused: %v %s", err, output)
	}
}

func TestEnvironmentWriteRequiresExplicitClassification(t *testing.T) {
	for _, value := range []string{`{"envVars":[{"slug":"API_KEY"}]}`, `{"envVars":[{"slug":"API_KEY","isSecret":null}]}`, `{"envVars":[{"slug":"API_KEY","isSecret":true}]}`, `{"env_vars":[{"slug":"API_KEY"}]}`} {
		t.Run(value, func(t *testing.T) {
			posts := 0
			server := setupEnvCommand(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprint(w, value)
				} else {
					posts++
					w.WriteHeader(204)
				}
			})
			defer server.Close()
			output, err := invokeFixture(t, "env", "set", "API_KEY", "DO-NOT-REFLECT", "--json")
			if err == nil || posts != 0 || strings.Contains(output+err.Error(), "DO-NOT-REFLECT") {
				t.Fatalf("secret metadata failed open: %v posts=%d %s", err, posts, output)
			}
		})
	}
}

func TestRejectedEnvironmentArgumentsDoNotReflectValues(t *testing.T) {
	for _, value := range []string{"-REVIEW_SECRET", "--REVIEW_SECRET", "--token=REVIEW_SECRET", "REVIEW_SECRET\n\"encoded", `{"token":"REVIEW_SECRET"}`} {
		for _, jsonOutput := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/json=%v", value, jsonOutput), func(t *testing.T) {
				posts := 0
				server := setupEnvCommand(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == "GET" {
						fmt.Fprint(w, `{"envVars":[{"slug":"API_KEY","isSecret":true}]}`)
						return
					}
					posts++
					w.WriteHeader(204)
				})
				defer server.Close()
				for _, suffix := range [][]string{{value}, {value, "extra"}, {"--", value}, {value, "--remote", "invalid/remote"}, {value, "--target", "preview"}} {
					args := append([]string{"env", "set", "API_KEY"}, suffix...)
					if jsonOutput {
						args = append([]string{"--json"}, args...)
					}
					output, err := invokeFixture(t, args...)
					if err == nil || posts != 0 || strings.Contains(output+err.Error(), "REVIEW_SECRET") {
						t.Fatalf("rejected input reflected or mutated: %v %s", err, output)
					}
				}
			})
		}
	}
}
