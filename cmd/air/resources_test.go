package main

import (
	"encoding/json"
	"fmt"
	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestNativeApplicationBindingUsesTargetConfiguration(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Error("lost authenticated configuration caller")
		}
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"app"}}`, testBuildAgentID)
		case "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewRuntimeID:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","ownerUserId":%q,"ownerWorkspaceId":%q,"name":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewOwnerID, previewWorkspaceID, previewName)
		case prefix + "/bindings":
			fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[{"type":"app","slug":"catalog","selection":"unbound","sourceKind":"UNBOUND"}]}`, previewRuntimeID)
		case prefix + "/bindings/app/catalog":
			puts++
			if r.Method != http.MethodPut {
				t.Errorf("unexpected mutation %s", r.Method)
			}
			var request airlockv1.SetTargetBindingRequest
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			if err := protoUnmarshal.Unmarshal(raw, &request); err != nil {
				t.Error(err)
			}
			if request.AppDependency == nil || request.AppDependency.ProviderRuntimeId != fixtureJobID || request.AppDependency.Access != "user" || request.ResourceId != "" {
				t.Errorf("unexpected consent: %v", &request)
			}
			fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[]}`, previewRuntimeID)
		default:
			t.Errorf("unexpected API %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "developer@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	binding := agentBinding{}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, Previews: map[string]previewReference{testBuildAgentID: {DeploymentID: previewRuntimeID, Name: previewName}}})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	if _, err := captureCommandStdoutResult(t, func() error {
		return cmdResources([]string{"bind", "preview/catalog", "--provider-runtime", fixtureJobID, "--access", "user", "--dir", dir})
	}); err != nil {
		t.Fatal(err)
	}
	if puts != 1 {
		t.Fatalf("configuration PUT count=%d", puts)
	}
}

func TestResourceDiscoverySeparationJourneys(t *testing.T) {
	var receipts []reviewReceipt
	for _, journey := range []string{"global", "name", "uuid", "slots", "slot", "candidates", "removed connector list", "resource help", "management help"} {
		for _, machine := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", journey, machine), func(t *testing.T) {
				t.Chdir(t.TempDir())
				setCaptureProfile(t)
				t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
				t.Setenv("SOL_COMMAND_CONTROL_SOCKET", "")
				root := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
				resource := fmt.Sprintf(`{"id":%q,"type":"connector","slug":"torrent","displayName":"Torrent host","hostId":%q,"authorized":true,"capabilities":["view","use"],"connectorStatus":{"readiness":"ready","artifactVersion":"1.2.3"}}`, fixtureJobID, fixtureHostID)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" {
						t.Errorf("discovery mutated: %s", r.Method)
					}
					if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
						t.Error("lost admitted credential")
					}
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/resources":
						fmt.Fprintf(w, `{"resources":[%s]}`, resource)
					case "/api/v1/resources/resolve/torrent", "/api/v1/resources/resolve/" + fixtureJobID, "/api/v1/resources/connector/" + fixtureJobID:
						fmt.Fprint(w, resource)
					case "/api/v1/agents/" + testBuildAgentID:
						fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"torrent-app"}}`, testBuildAgentID)
					case root:
						fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"name":%q,"kind":"personal_preview","ownerWorkspaceId":%q,"ownerUserId":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewName, previewWorkspaceID, previewOwnerID)
					case root + "/bindings":
						fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[{"type":"connector","slug":"torrent_host","selection":"resource","resourceId":%q}]}`, previewRuntimeID, fixtureJobID)
					case root + "/bindings/connector/torrent_host/candidates":
						fmt.Fprintf(w, `{"candidates":[{"resourceId":%q,"eligible":true}]}`, fixtureJobID)
					case "/api/v1/connectors":
						http.Error(w, "credential does not authorize this operation or target", 403)
					default:
						t.Errorf("unexpected route %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				for key, value := range map[string]string{"AIRLOCK_DEVELOPMENT_SESSION": previewWorkspaceID, "AIRLOCK_DEVELOPER_SESSION_ID": previewWorkspaceID, "AIRLOCK_API_URL": server.URL, "AIRLOCK_TOKEN": testAccessToken, "AIRLOCK_APP_ID": testBuildAgentID, "AIRLOCK_AGENT_ID": previewRuntimeID, "AIRLOCK_DEPLOYMENT_TARGET": previewName} {
					t.Setenv(key, value)
				}
				args := []string{"resources", "list"}
				switch journey {
				case "name":
					args = []string{"resources", "inspect", "/torrent"}
				case "uuid":
					args = []string{"resources", "inspect", "/" + fixtureJobID}
				case "slots":
					args = []string{"resources", "list", "preview"}
				case "slot":
					args = []string{"resources", "inspect", "preview/torrent_host", "--type", "connector"}
				case "candidates":
					args = []string{"resources", "candidates", "preview/torrent_host", "--type", "connector"}
				case "removed connector list":
					args = []string{"connectors", "list"}
				case "resource help":
					args = []string{"help", "resources", "list"}
				case "management help":
					args = []string{"help", "connectors"}
				}
				if machine {
					args = append(args, "--json")
				}
				receipt := captureReviewCommand(t, journey, args)
				receipts = append(receipts, receipt)
				if os.Getenv("AIR_CLI_COMPARE_BASELINE") != "" {
					return
				}
				if journey == "removed connector list" {
					if receipt.ExitCode != 1 || !strings.Contains(receipt.Stdout+receipt.Stderr, "resources list") {
						t.Fatalf("missing migration direction: %+v", receipt)
					}
				} else if receipt.ExitCode != 0 {
					t.Fatalf("journey failed: %+v", receipt)
				}
				if machine {
					decodeResult(t, receipt.Stdout)
				}
				if journey == "global" && (!strings.Contains(receipt.Stdout, "ready") || !strings.Contains(receipt.Stdout, "1.2.3")) {
					t.Fatalf("connector readiness absent: %+v", receipt)
				}
				if journey == "slot" && machine && !strings.Contains(receipt.Stdout, `"context"`) {
					t.Fatalf("slot context absent: %+v", receipt)
				}
			})
		}
	}
	if path := os.Getenv("AIR_CLI_DISCOVERY_RECEIPTS"); path != "" {
		raw, err := json.MarshalIndent(receipts, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResourceBindingCLI(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	const resourceID = "11111111-1111-4111-8111-111111111111"
	acknowledgment := strings.Repeat("a", 64)
	for _, typ := range []string{"connection", "mcp_server"} {
		t.Run(typ, func(t *testing.T) {
			bound := false
			root := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("binding lost operator credential")
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/agents/" + testBuildAgentID:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"app"}}`, testBuildAgentID)
				case "GET " + root:
					fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"name":"production","kind":"production"}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID)
				case "GET " + root + "/bindings":
					fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[{"type":"connection","slug":"provider_slot"},{"type":"mcp_server","slug":"provider_slot"}]}`, testBuildAgentID)
				case "GET /api/v1/resources/resolve/production":
					fmt.Fprintf(w, `{"id":%q,"type":%q}`, resourceID, typ)
				case "GET " + root + "/bindings/" + typ + "/provider_slot/candidates", "GET " + root + "/candidates/" + resourceID + "/resources/" + typ + "/next_slot":
					fmt.Fprintf(w, `{"candidates":[{"resourceId":%q,"eligible":true,"canOverride":true,"compatibility":{"matching":false,"overrideFingerprint":%q,"differences":[{"field":"base_url","actualJson":"\"https://selected.example\""}],"detailsVisible":true}}]}`, resourceID, acknowledgment)
				case "PUT " + root + "/bindings/" + typ + "/provider_slot":
					var input struct {
						ResourceID              string `json:"resourceId"`
						AcknowledgedFingerprint string `json:"acknowledgedFingerprint"`
					}
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ResourceID != resourceID || input.AcknowledgedFingerprint != acknowledgment {
						t.Errorf("binding payload = %+v, error = %v", input, err)
					}
					bound = true
					fmt.Fprintf(w, `{"runtimeAgentId":%q}`, testBuildAgentID)
				default:
					t.Errorf("unexpected resource route: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "operator@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			args := []string{"bind", "production/provider_slot", "--resource", "/production", "--url", server.URL, "--agent", testBuildAgentID}
			if err := cmdResources(args); err == nil || !strings.Contains(err.Error(), "multiple resource types") {
				t.Fatalf("ambiguous slot: %v", err)
			}
			if bound {
				t.Fatal("ambiguous slot mutated binding")
			}
			if err := cmdResources(append(args, "--type", typ, "--acknowledge", acknowledgment)); err != nil {
				t.Fatal(err)
			}
			if !bound {
				t.Fatal("binding PUT not sent")
			}
			for _, candidateArgs := range [][]string{
				{"candidates", "production/provider_slot", "--type", typ, "--url", server.URL, "--agent", testBuildAgentID},
				{"candidates", "production/next_slot", "--revision", resourceID, "--type", typ, "--url", server.URL, "--agent", testBuildAgentID},
			} {
				if err := cmdResources(candidateArgs); err != nil {
					t.Fatal("typed candidate discovery failed", err)
				}
			}
		})
	}
}

func TestResourceChangeDiagnosticsUseReadOnlyExactTarget(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	root := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
	diagnostics := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Error("diagnostics lost read-only operator scope", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"app"}}`, testBuildAgentID)
		case root:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"name":"production","kind":"production"}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID)
		case root + "/bindings":
			fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[{"type":"app","slug":"catalog"}]}`, testBuildAgentID)
		case root + "/bindings/app/catalog/changes":
			diagnostics++
			fmt.Fprint(w, `{"status":{"reason":"assessment_required","changeId":"exact-change","upgradeStatus":"denied"},"changes":[{"id":"exact-change","status":"pending","assessment":"awaiting_decision","upgradeStatus":"denied","denialReason":"permission_disabled","before":{"description":"old"},"after":{"description":"new behavior"}}]}`)
		default:
			t.Error("unexpected diagnostics route", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "operator@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"status", "changes"} {
		if err := cmdResources([]string{command, "production/catalog", "--type", "app", "--url", server.URL, "--agent", testBuildAgentID}); err != nil {
			t.Fatal(err)
		}
	}
	if diagnostics != 2 {
		t.Fatal("did not inspect exact target", diagnostics)
	}
}

func TestResourceCLIRejectsInvalidSelection(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"bare", []string{"inspect", "provider"}, "bare names are ambiguous"},
		{"extra segment", []string{"bind", "preview/provider/extra"}, "resource address requires"},
		{"target conflict", []string{"bind", "preview/provider", "--target", "production"}, "conflicts with --target"},
		{"list conflict", []string{"list", "preview", "--target", "production"}, "conflicts with --target"},
		{"global target", []string{"inspect", "/production", "--target", "preview"}, "user+remote scoped"},
		{"candidate flag", []string{"bind", "preview/provider", "--revision", "revision"}, "not supported"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := cmdResources(tt.args); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestResolveResourceRemoteHosted(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "workspace")
	t.Setenv("AIRLOCK_API_URL", "https://admitted.example")
	t.Setenv("AIRLOCK_TOKEN", "command-execution-token")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	dir := t.TempDir()
	binding := agentBinding{}
	binding.putRemote("same", agentRemoteBinding{AirlockURL: "https://admitted.example", AgentID: "unrelated-app-not-selected"})
	binding.putRemote("foreign", agentRemoteBinding{AirlockURL: "https://other.example"})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, remote, url string
		denied            bool
	}{
		{name: "injected host without a saved remote"},
		{name: "matching remote", remote: "same"},
		{name: "matching explicit host", url: "https://admitted.example"},
		{name: "foreign remote", remote: "foreign", denied: true},
		{name: "foreign URL", url: "https://other.example", denied: true},
		{name: "unknown remote", remote: "missing", denied: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base, token, err := resolveUserRemote(t.Context(), targetFlags{dir: dir, remote: tt.remote, url: tt.url})
			if (err != nil) != tt.denied {
				t.Fatalf("error=%v", err)
			}
			if tt.denied {
				if token != "" {
					t.Fatal("denied remote returned a credential")
				}
				return
			}
			if base != "https://admitted.example" || token != "command-execution-token" {
				t.Fatal("resource selection lost injected host/credential")
			}
		})
	}
	t.Setenv("AIRLOCK_TOKEN", "")
	if _, _, err := resolveUserRemote(t.Context(), targetFlags{dir: dir}); err == nil {
		t.Fatal("missing execution credential accepted")
	}
}

func TestHostedResourceRemoteDoesNotForwardCredential(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "workspace")
	t.Setenv("AIRLOCK_API_URL", "https://admitted.example")
	t.Setenv("AIRLOCK_TOKEN", "command-execution-token")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Chdir(t.TempDir())
	called := false
	foreign := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer foreign.Close()
	if err := cmdResources([]string{"list", "--url", foreign.URL}); err == nil {
		t.Fatal("foreign host accepted")
	}
	if called {
		t.Fatal("injected credential sent to foreign host")
	}
	for _, flag := range []string{"--agent", "--target"} {
		if err := cmdResources([]string{"inspect", "/personal-resource", flag, "preview"}); err == nil || !strings.Contains(err.Error(), "user+remote scoped") {
			t.Fatalf("%s: %v", flag, err)
		}
	}
}

func TestResolveResourceRemoteLogin(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := saveLoginCredentials("https://operator.example", "user@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	binding := agentBinding{}
	binding.putRemote("operator", agentRemoteBinding{AirlockURL: "https://operator.example"})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	base, token, err := resolveUserRemote(t.Context(), targetFlags{dir: dir, remote: "operator"})
	if err != nil || base != "https://operator.example" || token != testAccessToken {
		t.Fatalf("login resource selection failed: %v", err)
	}
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "build-token")
	if _, _, err := resolveUserRemote(t.Context(), targetFlags{dir: dir, remote: "operator"}); err == nil {
		t.Fatal("build token accessed user resource inventory")
	}
}

func TestResourceOperatorCommands(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	const id = "11111111-1111-4111-8111-111111111111"
	for _, tt := range []struct {
		name, method, path, response string
		args                         []string
	}{
		{"list", "GET", "/api/v1/resources", `{"resources":[]}`, []string{"list"}},
		{"inspect", "GET", "/api/v1/resources/connection/" + id, `{"id":"` + id + `","type":"connection"}`, []string{"inspect", "/" + id}},
		{"request", "POST", "/api/v1/resources/connections/" + id + "/request", `{"statusCode":200}`, []string{"request", "/" + id, "--path", "/v1/me"}},
		{"mcp-tools", "GET", "/api/v1/resources/mcp_servers/" + id + "/tools", `{"tools":[]}`, []string{"mcp-tools", "/" + id}},
		{"mcp-call", "POST", "/api/v1/resources/mcp_servers/" + id + "/call", `{"content":[]}`, []string{"mcp-call", "/" + id, "--tool", "lookup", "--data", `{"query":"airlock"}`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if strings.HasPrefix(r.URL.Path, "/api/v1/resources/resolve/") {
					typ := "connection"
					if strings.HasPrefix(tt.name, "mcp-") {
						typ = "mcp_server"
					}
					_, _ = w.Write([]byte(`{"id":"` + id + `","type":"` + typ + `"}`))
					return
				}
				if r.Method != tt.method || r.URL.Path != tt.path || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("operator resource route or authentication mismatch")
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.response))
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "operator@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			if err := cmdResources(append(tt.args, "--url", server.URL)); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("resource command did not reach operator API")
			}
		})
	}
}
