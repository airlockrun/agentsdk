package agentsdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/airlockrun/agentsdk/wire"
	"github.com/airlockrun/goai/tool"
)

// App declares a native application dependency. Administrators select its
// provider deployment and access independently of this declaration.
type App struct {
	noUnkeyedLiterals
	Slug           string
	Name           string
	Description    string
	RequiredAccess Access // user when omitted; declaring admin does not grant it
	OnChange       func(context.Context, ResourceChange) error
}

// AppHandle identifies a dependency registered on one consumer application.
type AppHandle struct {
	slug  string
	agent *Agent
}

// ResourceStatus is a host eligibility snapshot, not a reservation or health probe.
type ResourceStatus = wire.ResourceStatus

func (h *AppHandle) context(ctx context.Context) (context.Context, error) {
	if h == nil || h.agent == nil {
		return nil, errors.New("agentsdk: unbound AppHandle")
	}
	if _, registered := h.agent.apps[h.slug]; !registered {
		return nil, errors.New("agentsdk: unregistered AppHandle")
	}
	if !h.agent.runtimeAvailable() {
		return nil, h.agent.runtimeUnavailable("AppHandle")
	}
	r := h.agent.runForCall(ctx)
	if r.agent != h.agent {
		return nil, errors.New("agentsdk: AppHandle belongs to a different application")
	}
	return contextWithRun(ctx, r), nil
}

// CallTool invokes an accessible native provider tool as the consumer application.
// Failed calls are never retried. Native output, metadata and attachments are
// retained on tool failure; admission failures return no provider output.
func (h *AppHandle) CallTool(ctx context.Context, name string, args any) (tool.Result, error) {
	ctx, err := h.context(ctx)
	if err != nil {
		return tool.Result{}, err
	}
	input, err := encodeMCPArgs(args)
	if err != nil {
		return tool.Result{}, fmt.Errorf("AppHandle.CallTool: encode arguments: %w", err)
	}
	if !json.Valid(input) {
		return tool.Result{}, errors.New("agentsdk: AppHandle.CallTool requires valid JSON arguments")
	}
	var response wire.AppToolCallResponse
	err = h.agent.client.doJSON(ctx, "POST", "/api/agent/apps/"+url.PathEscape(h.slug)+"/tools/call", wire.AppToolCallRequest{Tool: name, ToolCallID: newCallID(), Arguments: input}, &response)
	if err != nil {
		return tool.Result{}, fmt.Errorf("AppHandle.CallTool %s/%s: %w", h.slug, name, err)
	}
	if response.Error != "" {
		return response.Result, errors.New(response.Error)
	}
	return response.Result, nil
}

// Status resolves current binding eligibility without invoking the provider.
// Every call independently rechecks this state immediately before dispatch.
func (h *AppHandle) Status(ctx context.Context) (ResourceStatus, error) {
	ctx, err := h.context(ctx)
	if err != nil {
		return ResourceStatus{}, err
	}
	var status ResourceStatus
	err = h.agent.client.doJSON(ctx, "GET", "/api/agent/resource-status/app/"+url.PathEscape(h.slug), nil, &status)
	if err == nil {
		err = status.Validate()
	}
	return status, err
}

// RegisterApp snapshots a dependency declaration and returns its local handle.
// Provider tool descriptions and schemas come from the bound native manifest.
func (a *Agent) RegisterApp(app *App) *AppHandle {
	done := a.beginRegistration("RegisterApp")
	defer done()
	if app == nil {
		panic("agentsdk: RegisterApp: nil *App")
	}
	def := wire.AppDef{Slug: app.Slug, Name: app.Name, Description: app.Description, RequiredAccess: wire.Access(app.RequiredAccess)}
	if def.RequiredAccess == "" {
		def.RequiredAccess = wire.AccessUser
	}
	if err := wire.ValidateApps([]wire.AppDef{def}); err != nil {
		panic("agentsdk: RegisterApp: " + err.Error())
	}
	if _, exists := a.apps[def.Slug]; exists {
		panic("agentsdk: duplicate RegisterApp: " + def.Slug)
	}
	a.apps[def.Slug] = def
	a.registerResourceChange("app", def.Slug, app.OnChange)
	return &AppHandle{agent: a, slug: def.Slug}
}
