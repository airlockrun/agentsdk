package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestLogsKindsAndExactAttempt(t *testing.T) {
	const runID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const attemptID = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	for _, tc := range []struct {
		name    string
		args    []string
		want    string
		attempt bool
	}{
		{"run", []string{"run", runID}, "recorded run output", false},
		{"run shorthand", []string{runID}, "recorded run output", false},
		{"build", []string{"build", testBuildID}, "image compilation output", false},
		{"runtime list", []string{"runtime", "--build", testBuildID}, attemptID, false},
		{"runtime attempt", []string{"runtime", "--build", testBuildID, "--attempt", attemptID}, "startup panic tail", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
			prefix := "/api/v1/agents/" + testBuildAgentID
			srv := newProductionTargetServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				switch r.URL.Path {
				case prefix:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"logs-test","status":"active"}}`, testBuildAgentID)
				case prefix + "/runs/" + runID + "/logs":
					fmt.Fprint(w, "recorded run output")
				case prefix + "/builds/" + testBuildID:
					fmt.Fprintf(w, `{"build":{"id":%q,"agentId":%q,"status":"failed","dockerLog":"image compilation output","solLog":"build progress"}}`, testBuildID, testBuildAgentID)
				case prefix + "/builds/" + testBuildID + "/runtime-logs":
					payload := ""
					if tc.attempt {
						if r.URL.Query().Get("attempt") != attemptID {
							t.Error("exact attempt missing")
						}
						payload = `,"payload":{"stderr":"startup panic tail","exitCode":2}`
					} else if r.URL.Query().Get("attempt") != "" {
						t.Error("list chose attempt")
					}
					fmt.Fprintf(w, `{"attempts":[{"attemptId":%q,"buildId":%q,"runtimeId":%q,"appId":%q,"status":"captured","imageRef":"sha256:failed-candidate"}]%s}`, attemptID, testBuildID, testBuildAgentID, testBuildAgentID, payload)
				default:
					t.Errorf("unexpected request %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			if err := saveLoginCredentials(srv.URL, "logs@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			binding := agentBinding{}
			binding.putRemote("prod", agentRemoteBinding{AirlockURL: srv.URL, AgentID: testBuildAgentID, Slug: "logs-test"})
			if err := writeAgentBinding(dir, binding); err != nil {
				t.Fatal(err)
			}
			args := append(append([]string{}, tc.args...), "--dir", dir, "--remote", "prod", "--target", "production")
			output, err := captureCommandStdoutResult(t, func() error { return cmdLogs(args) })
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(output, tc.want) {
				t.Fatalf("missing %q: %s", tc.want, output)
			}
			if !tc.attempt && strings.Contains(output, "startup panic tail") {
				t.Fatal("implicit runtime payload read")
			}
		})
	}
}

func TestRuntimeLogsRejectImplicitSelection(t *testing.T) {
	for _, args := range [][]string{
		{"runtime"},
		{"runtime", "--build", testBuildID},
		{"runtime", "--target", "production"},
		{"runtime", "--target", "production", "--build", testBuildID, "--wait"},
		{"runtime", "--target", "production", "--build", testBuildID, "--attempt", "latest"},
		{"runtime", "--target", "production", "--build", testBuildID, "--build", testBuildID},
		{"build", testBuildID, "--target", "production", "--wait"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			if err := cmdLogs(args); err == nil {
				t.Fatal("accepted implicit/ambiguous log selection")
			}
		})
	}
}
