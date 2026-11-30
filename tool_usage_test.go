package agentsdk

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/airlockrun/agentsdk/wire"
)

func TestToolUsageCopiesConfigurationAndSyncsInOrder(t *testing.T) {
	a, mock := testAgent(t)
	entries := []ToolUsage{{Text: "shared"}, {Text: "user help", Access: []Access{AccessUser}}, {Text: "admin help", Access: []Access{AccessAdmin}}}
	configured := New(Config{Description: "App", ToolUsage: entries})
	entries[0].Text = "mutated"
	entries[1].Access[0] = AccessInternal
	a.toolUsage = configured.toolUsage
	if err := a.syncWithAirlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := mock.RequestsByPath("/api/agent/sync")
	if len(reqs) != 1 {
		t.Fatalf("requests = %d", len(reqs))
	}
	var manifest wire.AgentManifest
	if err := json.Unmarshal(reqs[0].Body, &manifest); err != nil {
		t.Fatal(err)
	}
	want := []wire.ToolUsage{{Text: "shared"}, {Text: "user help", Access: []wire.Access{wire.AccessUser}}, {Text: "admin help", Access: []wire.Access{wire.AccessAdmin}}}
	if !reflect.DeepEqual(manifest.ToolUsage, want) {
		t.Fatalf("guidance = %+v", manifest.ToolUsage)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(reqs[0].Body, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["instructions"]; exists {
		t.Fatal("obsolete instructions field emitted")
	}
	if _, exists := reflect.TypeOf(a).MethodByName("AddInstruction"); exists {
		t.Fatal("obsolete AddInstruction method exposed")
	}
}

func TestToolUsageValidation(t *testing.T) {
	for _, tt := range []struct {
		name  string
		entry ToolUsage
		want  string
	}{
		{"empty text", ToolUsage{}, "Text is required"},
		{"unknown access", ToolUsage{Text: "help", Access: []Access{"member"}}, "invalid Access"},
		{"duplicate access", ToolUsage{Text: "help", Access: []Access{AccessUser, AccessUser}}, "duplicate Access"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			expectPanicContains(t, tt.want, func() { New(Config{Description: "App", ToolUsage: []ToolUsage{tt.entry}}) })
		})
	}
}
