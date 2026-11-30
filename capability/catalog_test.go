package capability

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk/wire"
)

func TestNativeAppDependencyCatalogUsesSelectedNativeContracts(t *testing.T) {
	input, output := json.RawMessage(`{"type":"object","description":"native input","required":["query"],"properties":{"query":{"type":"string"}}}`), json.RawMessage(`{"type":"string","description":"native output"}`)
	native := wire.ToolDef{Name: "inspect", Description: "Provider description", Access: wire.AccessAdmin, InputSchema: input, OutputSchema: output, InputExamples: []json.RawMessage{json.RawMessage(`{"query":"example"}`)}}
	manifest := wire.AgentManifest{Apps: []wire.AppDef{{Slug: "first", Name: "First", Description: "First slot", RequiredAccess: wire.AccessUser}, {Slug: "second", Name: "Second", Description: "Second slot", RequiredAccess: wire.AccessAdmin}}}
	defs, err := Catalog(manifest, Discovery{AppTools: map[string][]wire.ToolDef{"first": {native}, "second": {native}, "undeclared": {native}}})
	if err != nil {
		t.Fatal(err)
	}
	var apps []Definition
	for _, d := range defs {
		if d.Path.Kind() == AppTool {
			apps = append(apps, d)
		}
	}
	if len(apps) != 2 || apps[0].Path.ID() == apps[1].Path.ID() || apps[0].Path.Direct() == apps[1].Path.Direct() || apps[0].Path.JS() == apps[1].Path.JS() {
		t.Fatalf("two consumer slots must have independent identities: %+v", apps)
	}
	for _, d := range apps {
		if d.Target != Platform || !strings.HasPrefix(d.Path.CanonicalNamespace(), "dependency:") || d.Description != native.Description || !reflect.DeepEqual(d.InputSchema, input) || !reflect.DeepEqual(d.OutputSchema, output) || !reflect.DeepEqual(d.InputExamples, native.InputExamples) {
			t.Fatalf("native contract was wrapped or lost: %+v", d)
		}
		if !strings.HasPrefix(d.Path.JS(), "apps.") || !strings.Contains(d.Path.JS(), ".tools.inspect") {
			t.Fatalf("unexpected native dependency namespace: %s", d.Path.JS())
		}
	}
	native.Access = wire.AccessInternal
	if _, err := Catalog(manifest, Discovery{AppTools: map[string][]wire.ToolDef{"first": {native}}}); err == nil {
		t.Fatal("private provider tool leaked into consumer catalog")
	}
}

func TestMCPOutputSchemaDescribesResponseEnvelope(t *testing.T) {
	remote := json.RawMessage(`{"type":"array","items":{"type":"integer"}}`)
	defs, err := Catalog(wire.AgentManifest{MCPServers: []wire.MCPDef{{Slug: "external", BindingMode: wire.BindingPerUser}}}, Discovery{MCPSchemas: map[string][]wire.MCPToolSchema{"external": {{Name: "lookup", OutputSchema: remote}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if d.Path.Kind() == MCP {
			var output struct {
				Type       string                     `json:"type"`
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(d.OutputSchema, &output); err != nil {
				t.Fatal(err)
			}
			var structured struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(output.Properties["structuredContent"], &structured); err != nil {
				t.Fatal(err)
			}
			if output.Type != "object" || structured.Type != "array" || len(output.Properties["content"]) == 0 || len(output.Properties["isError"]) == 0 {
				t.Fatalf("MCP envelope schema mismatch: %s", d.OutputSchema)
			}
			return
		}
	}
	t.Fatal("MCP tool not found")
}

func TestCatalog(t *testing.T) {
	for _, d := range Fixed() {
		if d.Path.CanonicalOperation() == "query_db" {
			t.Fatal("generic SQL is not a runtime capability")
		}
	}
	if len(Fixed()) != 29 {
		t.Fatalf("fixed inventory = %d, want 29", len(Fixed()))
	}
	manifest := wire.AgentManifest{
		Tools:       []wire.ToolDef{{Name: "output", Access: wire.AccessAdmin, InputSchema: []byte(`{"type":"object"}`)}},
		Connections: []wire.ConnectionDef{{Slug: "mail", BindingMode: wire.BindingPerUser}},
		Topics:      []wire.TopicDef{{Slug: "alerts", Access: wire.AccessPublic}},
		MCPServers:  []wire.MCPDef{{Slug: "github", BindingMode: wire.BindingShared}},
	}
	discovery := Discovery{MCPSchemas: map[string][]wire.MCPToolSchema{
		"github":     {{Name: "search/issues"}, {Name: "search_issues"}},
		"undeclared": {{Name: "execute"}},
	}}
	defs, err := Catalog(manifest, discovery)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != len(Fixed())+7 {
		t.Fatalf("inventory count = %d", len(defs))
	}
	for i, d := range defs {
		if i > 0 && defs[i-1].Path.ID() >= d.Path.ID() {
			t.Fatal("catalogue is not deterministic")
		}
		if strings.Contains(d.Path.ID(), "undeclared") {
			t.Fatal("undeclared MCP capability admitted")
		}
		if d.Path.Kind() == Tool && (d.Path.ID() != "tool//output" || d.Access != wire.AccessAdmin || !reflect.DeepEqual(d.InputSchema, manifest.Tools[0].InputSchema)) {
			t.Fatalf("declaration changed: %+v", d)
		}
	}
}

func TestCatalogRejectsConflictsBeforeSelection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		manifest  wire.AgentManifest
		discovery Discovery
	}{
		{"duplicate tool access", wire.AgentManifest{Tools: []wire.ToolDef{{Name: "check", Access: wire.AccessPublic}, {Name: "check", Access: wire.AccessAdmin}}}, Discovery{}},
		{"invalid access", wire.AgentManifest{Tools: []wire.ToolDef{{Name: "check", Access: "invalid"}}}, Discovery{}},
		{"invalid topic enrollment", wire.AgentManifest{Topics: []wire.TopicDef{{Slug: "alerts", Access: wire.AccessPublic, Enrollment: "invalid"}}}, Discovery{}},
		{"duplicate external name", wire.AgentManifest{MCPServers: []wire.MCPDef{{Slug: "github", BindingMode: wire.BindingPerUser}}}, Discovery{MCPSchemas: map[string][]wire.MCPToolSchema{"github": {{Name: "search"}, {Name: "search"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Catalog(tc.manifest, tc.discovery); err == nil {
				t.Fatal("conflicting inventory accepted")
			}
		})
	}
}

func TestCatalogBindingModeContract(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest wire.AgentManifest
		wantErr  bool
	}{
		{name: "no-auth connection omitted", manifest: wire.AgentManifest{Connections: []wire.ConnectionDef{{Slug: "public", AuthMode: wire.ConnectionAuthNone}}}},
		{name: "no-auth MCP omitted", manifest: wire.AgentManifest{MCPServers: []wire.MCPDef{{Slug: "public", AuthMode: wire.MCPAuthNone}}}},
		{name: "authenticated connection omitted", manifest: wire.AgentManifest{Connections: []wire.ConnectionDef{{Slug: "private", AuthMode: wire.ConnectionAuthToken}}}, wantErr: true},
		{name: "authenticated MCP omitted", manifest: wire.AgentManifest{MCPServers: []wire.MCPDef{{Slug: "private", AuthMode: wire.MCPAuthToken}}}, wantErr: true},
		{name: "no-auth connection unknown", manifest: wire.AgentManifest{Connections: []wire.ConnectionDef{{Slug: "public", AuthMode: wire.ConnectionAuthNone, BindingMode: "tenant"}}}, wantErr: true},
		{name: "no-auth MCP unknown", manifest: wire.AgentManifest{MCPServers: []wire.MCPDef{{Slug: "public", AuthMode: wire.MCPAuthNone, BindingMode: "tenant"}}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Catalog(tc.manifest, Discovery{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("Catalog() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestIdentityDoesNotUsePresentationAliases(t *testing.T) {
	first, err := External(MCP, "canonical", "alias_one", []string{"search/issues"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := External(MCP, "canonical", "alias_two", []string{"search/issues"})
	if err != nil {
		t.Fatal(err)
	}
	if first["search/issues"].ID() != second["search/issues"].ID() || first["search/issues"].Direct() == second["search/issues"].Direct() {
		t.Fatal("identity depends on presentation")
	}
	if first["search/issues"].ID() == Local(MCP, "canonical/search", "issues").ID() {
		t.Fatal("identity path ambiguity")
	}
}

func TestDefinitionCatalogPrivacy(t *testing.T) {
	d := wire.AgentDefinition{Slug: "worker", Description: "Work", Instructions: "Finish", ModelSlot: "reasoning",
		InputSchema: []byte(`{"type":"object"}`), OutputSchema: []byte(`{"type":"object"}`), Budget: wire.AgentBudget{Steps: 150}, MaxAttempts: 1, MaxConcurrency: 1,
		Apps: []string{"private_app"},
		MCPs: []string{"private"}, Tools: []wire.AgentToolDefinition{{Name: "private_tool", Description: "Private", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`)}}}
	d.ContractHash, _ = wire.AgentDefinitionHash(d)
	m := wire.AgentManifest{AgentDefinitions: []wire.AgentDefinition{d}, ModelSlots: []wire.ModelSlotDef{{Slug: "reasoning", Capability: "text"}},
		Apps:  []wire.AppDef{{Slug: "private_app", Name: "Private", Description: "Task dependency", RequiredAccess: wire.AccessUser}, {Slug: "chat_app", Name: "Chat", Description: "Chat dependency", RequiredAccess: wire.AccessUser}},
		Tools: []wire.ToolDef{{Name: "global_tool", Access: wire.AccessUser}}, MCPServers: []wire.MCPDef{{Slug: "private", BindingMode: wire.BindingShared}, {Slug: "chat", BindingMode: wire.BindingPerUser}}}
	discovery := Discovery{MCPSchemas: map[string][]wire.MCPToolSchema{"private": {{Name: "lookup"}}, "chat": {{Name: "search"}}}}
	discovery.AppTools = map[string][]wire.ToolDef{"private_app": {{Name: "lookup", Access: wire.AccessUser}}, "chat_app": {{Name: "search", Access: wire.AccessUser}}}
	for _, scoped := range []bool{false, true} {
		t.Run(map[bool]string{false: "chat", true: "task"}[scoped], func(t *testing.T) {
			var defs []Definition
			var err error
			if scoped {
				defs, err = DefinitionCatalog(m, wire.RuntimeAgentDefinition{Slug: d.Slug, ContractHash: d.ContractHash}, discovery)
			} else {
				defs, err = Catalog(m, discovery)
			}
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			for _, def := range defs {
				found[def.Path.ID()] = true
			}
			wantPrivateMCP := true
			if found["tool//private_tool"] != scoped || found["mcp/private/lookup"] != wantPrivateMCP || found["tool//global_tool"] == scoped || found["mcp/chat/search"] == scoped {
				t.Fatalf("inventory=%v", found)
			}
			if !found[AppDependency("private_app", "lookup").ID()] || found[AppDependency("chat_app", "search").ID()] == scoped {
				t.Fatalf("task dependency selection escaped its immutable definition: %v", found)
			}
		})
	}
	if m.MCPServers[0].BindingMode != wire.BindingShared || m.Tools[0].Name != "global_tool" {
		t.Fatal("catalog mutated manifest")
	}
	if _, err := DefinitionCatalog(m, wire.RuntimeAgentDefinition{Slug: d.Slug, ContractHash: "wrong"}, discovery); err == nil {
		t.Fatal("wrong contract accepted")
	}
}

func TestDefinitionCapabilitySelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *wire.AgentCapabilityPolicy
		want   []string
	}{
		{"unset", nil, []string{"air//file_read", "conn/source/request", "topic/events/subscribe"}},
		{"empty", &wire.AgentCapabilityPolicy{}, nil},
		{"files and images", &wire.AgentCapabilityPolicy{Allow: []wire.AgentCapability{wire.CapabilityFileRead, wire.CapabilityFileStat, wire.CapabilityAttachToContext}}, []string{"air//file_read", "air//file_stat", "air//attach_to_context"}},
		{"one connection operation", &wire.AgentCapabilityPolicy{Allow: []wire.AgentCapability{"conn/source/request"}}, []string{"conn/source/request"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := wire.AgentDefinition{Slug: "worker", Description: "Work", Instructions: "Finish", ModelSlot: "reasoning", Capabilities: tc.policy,
				InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`), Budget: wire.AgentBudget{Steps: 10}, MaxAttempts: 1, MaxConcurrency: 1,
				MCPs: []string{"private"}, Tools: []wire.AgentToolDefinition{{Name: "private", Description: "Private", InputSchema: []byte(`{}`), OutputSchema: []byte(`{}`)}}}
			d.ContractHash, _ = wire.AgentDefinitionHash(d)
			m := wire.AgentManifest{AgentDefinitions: []wire.AgentDefinition{d}, ModelSlots: []wire.ModelSlotDef{{Slug: "reasoning", Capability: "text"}},
				Connections: []wire.ConnectionDef{{Slug: "source", AuthMode: wire.ConnectionAuthNone}}, Topics: []wire.TopicDef{{Slug: "events"}},
				MCPServers: []wire.MCPDef{{Slug: "private", AuthMode: wire.MCPAuthNone}}}
			defs, err := DefinitionCatalog(m, wire.RuntimeAgentDefinition{Slug: d.Slug, ContractHash: d.ContractHash}, Discovery{MCPSchemas: map[string][]wire.MCPToolSchema{"private": {{Name: "lookup"}}}})
			if err != nil {
				t.Fatal(err)
			}
			found := map[string]bool{}
			for _, def := range defs {
				found[def.Path.ID()] = true
			}
			for _, id := range []string{"tool//private", "mcp/private/lookup", "air//log"} {
				if !found[id] {
					t.Fatalf("declared private or intrinsic capability missing: %s", id)
				}
				delete(found, id)
			}
			if tc.policy == nil {
				for _, id := range tc.want {
					if !found[id] {
						t.Fatalf("unset policy lost %s", id)
					}
				}
				return
			}
			if len(found) != len(tc.want) {
				t.Fatalf("inventory=%v want=%v", found, tc.want)
			}
			for _, id := range tc.want {
				if !found[id] {
					t.Fatalf("missing %s", id)
				}
			}
		})
	}
}
