package wire

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/airlockrun/goai/tool"
)

// AppDef declares a dependency slot, never a provider selection or grant.
// RequiredAccess is the minimum provider access required by application code.
type AppDef struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	RequiredAccess Access `json:"requiredAccess"`
}

// NativeAppInterface captures accessible tool contracts and applicable guidance. Matching
// schema structure alone is not an assessment of provider behavior.
func NativeAppInterface(m AgentManifest, access Access) ([]byte, error) {
	if access != AccessUser && access != AccessAdmin {
		return nil, errors.New("native app interface requires user or admin access")
	}
	tools := make([]ToolDef, 0, len(m.Tools))
	for _, t := range m.Tools {
		if t.Access == AccessPublic || t.Access == AccessUser || t.Access == AccessAdmin && access == AccessAdmin {
			tools = append(tools, t)
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return json.Marshal(struct {
		Tools     []ToolDef   `json:"tools"`
		ToolUsage []ToolUsage `json:"toolUsage"`
	}{tools, ApplicableToolUsage(m.ToolUsage, access)})
}

// ApplicableToolUsage preserves declaration order and exact access applicability.
// Returned entries contain only visible text, not inaccessible access selectors.
func ApplicableToolUsage(entries []ToolUsage, access Access) []ToolUsage {
	out := make([]ToolUsage, 0, len(entries))
	for _, entry := range entries {
		if len(entry.Access) == 0 || slices.Contains(entry.Access, access) {
			out = append(out, ToolUsage{Text: entry.Text})
		}
	}
	return out
}

type ResourceStatus struct {
	Ready         bool   `json:"ready"`
	Reason        string `json:"reason"`
	Message       string `json:"message,omitempty"`
	ChangeID      string `json:"changeId,omitempty"`
	UpgradeStatus string `json:"upgradeStatus,omitempty"`
}

func (s ResourceStatus) Validate() error {
	switch s.Reason {
	case "ready":
		if !s.Ready {
			return errors.New("ready resource status requires ready=true")
		}
	case "unbound", "authorization_required", "unavailable", "assessment_required":
		if s.Ready {
			return errors.New("ineligible resource status requires ready=false")
		}
	default:
		return errors.New("resource status requires a known explicit reason")
	}
	return nil
}

type AppToolCallRequest struct {
	Tool       string          `json:"tool"`
	ToolCallID string          `json:"toolCallId"`
	Arguments  json.RawMessage `json:"arguments"`
}

type AppToolCallResponse struct {
	Result tool.Result `json:"result"`
	Error  string      `json:"error,omitempty"`
}

var appSlotSlug = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)

func ValidateApps(apps []AppDef) error {
	seen := make(map[string]bool, len(apps))
	for _, app := range apps {
		if !appSlotSlug.MatchString(app.Slug) || len(app.Slug) > 58 || seen[app.Slug] {
			return fmt.Errorf("app dependency %q: invalid or duplicate slug", app.Slug)
		}
		seen[app.Slug] = true
		if strings.TrimSpace(app.Name) == "" || strings.TrimSpace(app.Description) == "" {
			return fmt.Errorf("app dependency %q: name and description are required", app.Slug)
		}
		if app.RequiredAccess != AccessUser && app.RequiredAccess != AccessAdmin {
			return fmt.Errorf("app dependency %q: required access must be user or admin", app.Slug)
		}
	}
	return nil
}
