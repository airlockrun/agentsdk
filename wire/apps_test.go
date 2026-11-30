package wire

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNativeAppInterfaceProjectsAccessAndGuidance(t *testing.T) {
	m := AgentManifest{Description: "UI metadata", Tools: []ToolDef{
		{Name: "public", Access: AccessPublic}, {Name: "user", Access: AccessUser},
		{Name: "admin", Access: AccessAdmin}, {Name: "internal", Access: AccessInternal},
	}, ToolUsage: []ToolUsage{{Text: "shared"}, {Text: "user help", Access: []Access{AccessUser}}, {Text: "admin secret", Access: []Access{AccessAdmin}}, {Text: "internal secret", Access: []Access{AccessInternal}}}}
	user, err := NativeAppInterface(m, AccessUser)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"UI metadata", "admin", "internal"} {
		if strings.Contains(string(user), secret) {
			t.Fatalf("inaccessible metadata leaked: %s", user)
		}
	}
	var view struct {
		Tools     []ToolDef
		ToolUsage []ToolUsage
	}
	if err := json.Unmarshal(user, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Tools) != 2 || len(view.ToolUsage) != 2 || view.ToolUsage[0].Text != "shared" || view.ToolUsage[1].Text != "user help" {
		t.Fatalf("view = %s", user)
	}
	m.Description = "New UI metadata"
	m.ToolUsage[2].Text = "Changed admin-only help"
	m.Tools[2].Description = "Changed privileged behavior"
	unchanged, _ := NativeAppInterface(m, AccessUser)
	if string(unchanged) != string(user) {
		t.Fatal("inaccessible or UI metadata changed contract")
	}
	m.ToolUsage[1].Text = "Changed user help"
	changed, _ := NativeAppInterface(m, AccessUser)
	if string(changed) == string(user) {
		t.Fatal("applicable guidance missing from contract")
	}
	admin, _ := NativeAppInterface(m, AccessAdmin)
	if strings.Contains(string(admin), "Changed user help") || !strings.Contains(string(admin), "Changed admin-only help") || strings.Contains(string(admin), "internal secret") {
		t.Fatalf("guidance applicability must be exact: %s", admin)
	}
	if _, err := NativeAppInterface(m, AccessInternal); err == nil {
		t.Fatal("internal binding accepted")
	}
}
