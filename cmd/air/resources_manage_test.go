package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1 "github.com/airlockrun/agentsdk/internal/airlockv1"
)

func setupResourceManagement(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	server := newCLITestServer(handler)
	t.Cleanup(server.Close)
	if err := saveLoginCredentials(server.URL, "operator@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	binding := agentBinding{}
	binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return server
}
func TestResourceCreationAndHumanHandoff(t *testing.T) {
	for _, tt := range []struct {
		name, typ, mode string
		hosted          bool
		want            string
	}{
		{"ordinary HTTP", "connection", "none", false, "/api/v1/resources/connections"},
		{"ordinary MCP", "mcp_server", "none", false, "/api/v1/resources/mcp-servers"},
		{"token human form", "connection", "token", false, "/api/v1/ui/action-links"},
		{"OAuth human form", "connection", "oauth", false, "/api/v1/ui/action-links"},
		{"MCP consent", "mcp_server", "oauth_discovery", false, "/api/v1/ui/action-links"},
		{"hosted no elevation", "connection", "none", true, "/api/v1/ui/action-links"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			server := setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != tt.want || r.Method != "POST" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				var input map[string]any
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				for _, key := range []string{"token", "clientSecret", "apiKey"} {
					if value, ok := input[key]; ok && value != "" {
						t.Errorf("secret-bearing creation DTO: %s", key)
					}
				}
				if _, present := input["useProxy"]; present {
					t.Error("CLI creation must preserve the server default by omitting the proxy override")
				}
				if tt.want == "/api/v1/ui/action-links" {
					fmt.Fprint(w, `{"url":"https://public.example/actions/v1/resources.create.connection?url=https%3A%2F%2Fgmail.com"}`)
				} else {
					fmt.Fprintf(w, `{"id":%q,"slug":"resource"}`, fixtureJobID)
				}
			})
			if tt.hosted {
				t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", previewWorkspaceID)
				t.Setenv("AIRLOCK_API_URL", server.URL)
				t.Setenv("AIRLOCK_TOKEN", testAccessToken)
			}
			endpointFlag := "--base-url"
			if tt.typ == "mcp_server" {
				endpointFlag = "--endpoint"
			}
			output, err := invokeFixture(t, "resources", "create", tt.typ, "--name", "Work mail", endpointFlag, "https://gmail.com", "--auth", tt.mode, "--json")
			if err != nil || calls != 1 {
				t.Fatalf("creation: %v calls=%d %s", err, calls, output)
			}
			result := decodeResult(t, output)
			data := result.Data.(map[string]any)
			if tt.want == "/api/v1/ui/action-links" {
				if data["requiresHumanAction"] != true || data["actionUrl"] == nil || result.Operation != nil {
					t.Fatalf("handoff claimed creation: %s", output)
				}
			} else if data["id"] != fixtureJobID {
				t.Fatal(output)
			}
		})
	}
}
func TestRejectSecretResourceInput(t *testing.T) {
	for _, args := range [][]string{
		{"resources", "create", "connection", "--token=DO-NOT-REFLECT"},
		{"resources", "configure", "/mail", "--input", `{"token":"DO-NOT-REFLECT"}`},
		{"resources", "configure", "/mail", "--unknown=DO-NOT-REFLECT"},
		{"env", "configure", "API_KEY", "--secret=DO-NOT-REFLECT"},
		{"resources", "create", "connection", "--name", "--", "--token=DO-NOT-REFLECT"},
	} {
		t.Run(args[0]+args[1]+args[len(args)-1][:min(12, len(args[len(args)-1]))], func(t *testing.T) {
			output, err := invokeFixture(t, append(args, "--json")...)
			if err == nil || strings.Contains(output+err.Error(), "DO-NOT-REFLECT") {
				t.Fatalf("accepted/reflected secret: %v %s", err, output)
			}
		})
	}
}
func TestResourceMutationCommands(t *testing.T) {
	for _, tt := range []struct {
		command        string
		options        []string
		method, suffix string
	}{
		{"configure", nil, "POST", "/api/v1/ui/action-links"},
		{"configure", []string{"--direct-runtime", "on"}, "PUT", "/runtime"},
		{"rename", []string{"--name", "Work"}, "PATCH", ""},
		{"delete", nil, "DELETE", ""},
	} {
		t.Run(tt.command+tt.method, func(t *testing.T) {
			mutations := 0
			setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"id":%q,"type":"connection","slug":"mail","capabilities":["manage"]}`, fixtureJobID)
					return
				}
				mutations++
				if r.Method != tt.method || !strings.HasSuffix(r.URL.Path, tt.suffix) {
					t.Errorf("unexpected mutation %s %s", r.Method, r.URL)
				}
				if tt.suffix == "/api/v1/ui/action-links" {
					var request v1.UIActionLinkRequest
					var raw json.RawMessage
					_ = json.NewDecoder(r.Body).Decode(&raw)
					if err := protoUnmarshal.Unmarshal(raw, &request); err != nil || request.GetResource().GetId() != fixtureJobID {
						t.Errorf("invalid typed link: %v", err)
					}
					fmt.Fprint(w, `{"url":"https://public.example/actions/v1/resources.configure.connection?id=11111111-1111-4111-8111-111111111111"}`)
				} else {
					w.WriteHeader(204)
				}
			})
			args := append([]string{"resources", tt.command, "/mail"}, tt.options...)
			if output, err := invokeFixture(t, append(args, "--json")...); err != nil || mutations != 1 {
				t.Fatalf("%v mutations=%d %s", err, mutations, output)
			}
		})
	}
}

func TestResourceMutationAdmissionIsNotRetried(t *testing.T) {
	for _, tt := range []struct {
		status          int
		admission, code string
	}{
		{403, "blocked", "permission_denied"}, {503, "unknown", "effect_unknown"},
	} {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			mutations := 0
			setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"id":%q,"type":"connection","slug":"mail"}`, fixtureJobID)
					return
				}
				mutations++
				w.WriteHeader(tt.status)
				fmt.Fprint(w, `{"error":"fixture admission failure"}`)
			})
			output, err := invokeFixture(t, "resources", "delete", "/mail", "--json")
			result := decodeResult(t, output)
			if err == nil || mutations != 1 || result.Operation == nil || result.Operation.Admission != tt.admission || result.Error.Code != tt.code {
				t.Fatalf("unsafe mutation recovery: %v count=%d %s", err, mutations, output)
			}
		})
	}
}
