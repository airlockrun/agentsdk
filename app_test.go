package agentsdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/airlockrun/agentsdk/wire"
	"github.com/airlockrun/goai/tool"
)

func TestRegisterAppSnapshotsAndFreezes(t *testing.T) {
	a := New(Config{Description: "consumer"})
	declaration := &App{Slug: "provider", Name: "Provider", Description: "Native provider tools"}
	handle := a.RegisterApp(declaration)
	if handle.agent != a || handle.slug != declaration.Slug {
		t.Fatal("handle lost owner or declaration identity")
	}
	declaration.Name = "mutated"
	first := a.Manifest()
	if len(first.Apps) != 1 || first.Apps[0].Name != "Provider" || first.Apps[0].RequiredAccess != wire.AccessUser {
		t.Fatalf("declaration snapshot=%+v", first.Apps)
	}
	first.Apps[0].Name = "mutated manifest"
	if a.Manifest().Apps[0].Name != "Provider" {
		t.Fatal("manifest aliases registration")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registration after freeze did not panic")
		}
	}()
	a.RegisterApp(&App{Slug: "late", Name: "Late", Description: "Late declaration"})
}

func TestRegisterAppRejectsInvalidDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  *App
	}{
		{"nil", nil},
		{"slug", &App{Slug: "../provider", Name: "Provider", Description: "Dependency"}},
		{"name", &App{Slug: "provider", Description: "Dependency"}},
		{"description", &App{Slug: "provider", Name: "Provider"}},
		{"internal requirement", &App{Slug: "provider", Name: "Provider", Description: "Dependency", RequiredAccess: AccessInternal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{Description: "consumer"})
			defer func() {
				if recover() == nil {
					t.Fatal("invalid declaration accepted")
				}
			}()
			a.RegisterApp(tc.app)
		})
	}
	t.Run("duplicate", func(t *testing.T) {
		a := New(Config{Description: "consumer"})
		app := &App{Slug: "provider", Name: "Provider", Description: "Dependency"}
		a.RegisterApp(app)
		defer func() {
			if recover() == nil {
				t.Fatal("duplicate accepted")
			}
		}()
		a.RegisterApp(app)
	})
}

func TestAppHandlePreservesNativeResultAndDoesNotRetry(t *testing.T) {
	for _, toolError := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "tool failure"}[toolError], func(t *testing.T) {
			var calls atomic.Int32
			want := tool.Result{Output: `{"answer":42}`, Title: "Native result", Metadata: map[string]any{"native": true}, Attachments: []tool.Attachment{{Data: "airlock-file:/apps/consumer/tmp/result.txt", MimeType: "text/plain"}}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/api/agent/apps/provider/tools/call" || r.Header.Get("X-Airlock-Run-ID") != "consumer-run" || r.Header.Get(wire.InvocationTokenHeader) != "consumer-proof" {
					t.Errorf("request lost binding/run scope: %s %+v", r.URL.Path, r.Header)
				}
				var request wire.AppToolCallRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Tool != "inspect" || request.ToolCallID == "" || string(request.Arguments) != `{"key":"value"}` {
					t.Errorf("request=%+v error=%v", request, err)
				}
				response := wire.AppToolCallResponse{Result: want}
				if toolError {
					response.Error = "native tool failed"
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()
			a := newTestAgent(t, server.URL)
			handle := a.RegisterApp(&App{Slug: "provider", Name: "Provider", Description: "Dependency"})
			run := newRun(a, "consumer-run", "", "", context.Background())
			run.invocationToken = "consumer-proof"
			got, err := handle.CallTool(contextWithRun(t.Context(), run), "inspect", map[string]string{"key": "value"})
			if (err != nil) != toolError || !reflect.DeepEqual(got, want) || calls.Load() != 1 {
				t.Fatalf("native result=%+v error=%v calls=%d", got, err, calls.Load())
			}
		})
	}
}

func TestRegisterAgentAppMembershipAndHash(t *testing.T) {
	a := New(Config{Description: "consumer"})
	taskModel(a)
	app := a.RegisterApp(&App{Slug: "provider", Name: "Provider", Description: "Dependency"})
	d := taskDefinition()
	d.Apps = []*AppHandle{app}
	handle := RegisterAgent(a, d)
	manifest := a.Manifest()
	if !reflect.DeepEqual(manifest.AgentDefinitions[0].Apps, []string{"provider"}) {
		t.Fatal("definition omitted dependency selection")
	}
	changed := manifest.AgentDefinitions[0]
	changed.Apps = nil
	hash, err := wire.AgentDefinitionHash(changed)
	if err != nil || hash == handle.ContractHash() {
		t.Fatal("dependency selection is absent from immutable definition hash")
	}
	d.Apps[0] = nil
	manifest.AgentDefinitions[0].Apps[0] = "mutated"
	if a.Manifest().AgentDefinitions[0].Apps[0] != "provider" {
		t.Fatal("mutable dependency selection escaped registration")
	}
	for _, name := range []string{"foreign", "nil", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			consumer := New(Config{Description: "consumer"})
			taskModel(consumer)
			other := New(Config{Description: "other"})
			local := consumer.RegisterApp(&App{Slug: "local", Name: "Local", Description: "Dependency"})
			def := taskDefinition()
			switch name {
			case "foreign":
				def.Apps = []*AppHandle{other.RegisterApp(&App{Slug: "foreign", Name: "Foreign", Description: "Dependency"})}
			case "nil":
				def.Apps = []*AppHandle{nil}
			case "duplicate":
				def.Apps = []*AppHandle{local, local}
			}
			defer func() {
				if recover() == nil {
					t.Fatal("invalid dependency reference accepted")
				}
			}()
			RegisterAgent(consumer, def)
		})
	}
}

func TestRestrictedChildCannotExpandAppDependencies(t *testing.T) {
	for _, childOutside := range []bool{false, true} {
		t.Run(map[bool]string{false: "subset", true: "outside parent"}[childOutside], func(t *testing.T) {
			a := New(Config{Description: "consumer"})
			taskModel(a)
			first := a.RegisterApp(&App{Slug: "first", Name: "First", Description: "Dependency"})
			second := a.RegisterApp(&App{Slug: "second", Name: "Second", Description: "Dependency"})
			child := taskDefinition()
			child.Slug = "child"
			child.Capabilities = &AgentCapabilityPolicy{}
			child.Apps = []*AppHandle{first}
			if childOutside {
				child.Apps = []*AppHandle{second}
			}
			leaf := RegisterAgent(a, child)
			parent := taskDefinition()
			parent.Capabilities = &AgentCapabilityPolicy{}
			parent.Apps = []*AppHandle{first}
			parent.Subagents = []Subagent{leaf}
			parent.MaxSubagentCalls, parent.MaxConcurrentSubagents = 1, 1
			defer func() {
				if panicked := recover() != nil; panicked != childOutside {
					t.Fatalf("panic=%t, outside parent selection=%t", panicked, childOutside)
				}
			}()
			RegisterAgent(a, parent)
		})
	}
}
