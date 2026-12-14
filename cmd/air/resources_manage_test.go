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

func TestResourceProxyRouting(t *testing.T) {
	for _, typ := range []string{"connection", "mcp_server"} {
		t.Run(typ, func(t *testing.T) {
			var calls []string
			setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				calls = append(calls, r.Method+" "+r.URL.RequestURI())
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"id":%q,"type":%q,"slug":"mail"}`, fixtureJobID, typ)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 1 || body["useProxy"] != (len(calls) == 2) {
					t.Errorf("unexpected proxy body: %v %v", body, err)
				}
				w.WriteHeader(204)
			})
			for _, mode := range []string{"on", "off"} {
				output, err := invokeFixture(t, "resources", "configure", "/mail", "--proxy", mode, "--json")
				result := decodeResult(t, output)
				if err != nil || result.Operation == nil || result.Operation.Admission != "accepted" || result.Operation.ResourceID != fixtureJobID {
					t.Fatalf("%v %s", err, output)
				}
			}
			pair := "GET /api/v1/resources/resolve/mail,PUT /api/v1/resources/" + typ + "/" + fixtureJobID + "/proxy"
			if strings.Join(calls, ",") != pair+","+pair {
				t.Fatal(calls)
			}
		})
	}
}

func TestResourceProxyInvalidInputIsLocal(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Chdir(t.TempDir())
	// Observe launcher handshakes as well as resource requests.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "operator@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"configure", "/mail", "--proxy"},
		{"configure", "/mail", "--proxy="},
		{"configure", "/mail", "--proxy", "ON"},
		{"configure", "/mail", "--proxy", "https://DO-NOT-REFLECT"},
		{"configure", "/mail", "--proxy", "on", "--proxy=off"},
		{"configure", "/mail", "--direct-runtime", "on", "--proxy", "off"},
		{"configure", "/mail", "--proxy", "on", "--direct-runtime", "off"},
		{"configure", "/mail", "--proxy", "on", "--endpoint", "https://DO-NOT-REFLECT"},
		{"configure", "prod/mail", "--proxy", "on"},
		{"create", "connection", "--proxy", "on"},
		{"delete", "/mail", "--proxy", "off"},
	} {
		output, err := invokeFixture(t, append([]string{"--json", "resources", args[0], "--url", server.URL}, args[1:]...)...)
		if err == nil || strings.Contains(output+err.Error(), "DO-NOT-REFLECT") {
			t.Fatalf("%v: %v %s", args, err, output)
		}
		if args[1] == "prod/mail" && !strings.Contains(err.Error(), "requires a global") {
			t.Fatalf("expected local address rejection: %v %s", err, output)
		}
	}
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "integration")
	if _, err := invokeFixture(t, "resources", "configure", "/mail", "--proxy", "on"); err == nil || !strings.Contains(err.Error(), "integration") {
		t.Fatalf("integration credentials: %v", err)
	}
}

func TestResourceProxyHandoffAndTypeGate(t *testing.T) {
	for _, typ := range []string{"host", "mcp_server"} {
		t.Run(typ, func(t *testing.T) {
			links := 0
			server := setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"id":%q,"type":%q}`, fixtureJobID, typ)
					return
				}
				links++
				var raw json.RawMessage
				var req v1.UIActionLinkRequest
				if r.Method != "POST" || r.URL.Path != "/api/v1/ui/action-links" || json.NewDecoder(r.Body).Decode(&raw) != nil || protoUnmarshal.Unmarshal(raw, &req) != nil || req.Action != v1.UIAction_UI_ACTION_RESOURCES_OPEN || req.GetResource().GetId() != fixtureJobID || req.GetResource().GetType() != typ {
					t.Errorf("unexpected handoff: %s %s %s", r.Method, r.URL, raw)
				}
				fmt.Fprint(w, `{"url":"https://public.example/actions/v1/resources.open"}`)
			})
			if typ == "mcp_server" {
				t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", previewWorkspaceID)
				t.Setenv("AIRLOCK_API_URL", server.URL)
				t.Setenv("AIRLOCK_TOKEN", testAccessToken)
			}
			output, err := invokeFixture(t, "resources", "configure", "/mail", "--proxy", "on", "--json")
			result := decodeResult(t, output)
			if typ == "host" {
				if err == nil || links != 0 || result.Operation != nil {
					t.Fatal(output)
				}
			} else if err != nil || links != 1 || result.Operation != nil || result.Data.(map[string]any)["requiresHumanAction"] != true {
				t.Fatalf("%v %s", err, output)
			}
		})
	}
}

func TestResourceProxyFailureAndRecovery(t *testing.T) {
	const unavailable = "resource proxy is unavailable on this server"
	for _, tt := range []struct {
		status                   int
		message, admission, code string
	}{
		{409, unavailable, "rejected", "command_failed"},
		{409, unavailable + " (other)", "unknown", "effect_unknown"},
		{503, unavailable, "unknown", "effect_unknown"},
		{403, "access denied", "blocked", "permission_denied"},
	} {
		t.Run(tt.admission+tt.message, func(t *testing.T) {
			mutations := 0
			setupResourceManagement(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					fmt.Fprintf(w, `{"id":%q,"type":"connection"}`, fixtureJobID)
					return
				}
				mutations++
				var body struct{ UseProxy *bool }
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.UseProxy == nil {
					t.Errorf("missing proxy setting: %v", err)
					return
				}
				if !*body.UseProxy {
					w.WriteHeader(204)
					return
				}
				w.WriteHeader(tt.status)
				fmt.Fprintf(w, `{"error":%q,"detail":%q}`, tt.message, tt.message)
			})
			args := []string{"resources", "configure", "/mail", "--proxy", "on"}
			output, err := invokeFixture(t, append(args, "--json")...)
			result := decodeResult(t, output)
			if err == nil || mutations != 1 || result.Operation == nil || result.Operation.Admission != tt.admission || result.Error.Code != tt.code {
				t.Fatalf("%v count=%d %s", err, mutations, output)
			}
			if tt.admission == "rejected" {
				_, err = invokeFixture(t, args...)
				if err == nil || mutations != 2 || !strings.Contains(err.Error(), unavailable) || strings.Contains(err.Error(), "not confirmed") || result.Error.Message != err.Error() {
					t.Fatalf("unclear rejection: %v %s", err, output)
				}
				if _, err := invokeFixture(t, "resources", "configure", "/mail", "--proxy", "off"); err != nil || mutations != 3 {
					t.Fatalf("explicit recovery: %v count=%d", err, mutations)
				}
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
