package agentsdk

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/airlockrun/agentsdk/wire"
)

type ResourceChange = wire.ResourceChange
type UpgradeRequest = wire.RequestUpgradeRequest
type UpgradeResult = wire.RequestUpgradeResponse

// RequestUpgrade admits one exact external-change adaptation. Admission does not
// accept the change. Disabled permission and later outcomes remain inspectable.
func (a *Agent) RequestUpgrade(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
	if !a.runtimeAvailable() {
		return UpgradeResult{}, a.runtimeUnavailable("RequestUpgrade")
	}
	if request.ChangeID == "" || request.Reason == "" {
		return UpgradeResult{}, errors.New("agentsdk: RequestUpgrade requires ChangeID and Reason")
	}
	var result UpgradeResult
	err := a.client.doJSON(ctx, "POST", "/api/agent/changes/upgrade", request, &result)
	return result, err
}

func resourceChanges(ctx context.Context, a *Agent, kind, slug string) ([]ResourceChange, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("Changes")
	}
	var result wire.ResourceChangesResponse
	err := a.client.doJSON(ctx, "GET", "/api/agent/changes/"+kind+"/"+url.PathEscape(slug), nil, &result)
	return result.Changes, err
}
func acceptResourceChange(ctx context.Context, a *Agent, kind, slug, id string) error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("AcceptChange")
	}
	return a.client.doJSON(ctx, "POST", "/api/agent/changes/"+kind+"/"+url.PathEscape(slug)+"/accept", wire.AcceptResourceChangeRequest{ChangeID: id}, nil)
}
func (h *AppHandle) Changes(ctx context.Context) ([]ResourceChange, error) {
	return resourceChanges(ctx, h.agent, "app", h.slug)
}
func (h *AppHandle) AcceptChange(ctx context.Context, id string) error {
	return acceptResourceChange(ctx, h.agent, "app", h.slug, id)
}
func (h *MCPHandle) Changes(ctx context.Context) ([]ResourceChange, error) {
	return resourceChanges(ctx, h.agent, "mcp_server", h.slug)
}
func (h *MCPHandle) AcceptChange(ctx context.Context, id string) error {
	return acceptResourceChange(ctx, h.agent, "mcp_server", h.slug, id)
}

func resourceStatus(ctx context.Context, a *Agent, kind, slug string) (ResourceStatus, error) {
	if !a.runtimeAvailable() {
		return ResourceStatus{}, a.runtimeUnavailable("Status")
	}
	var result ResourceStatus
	err := a.client.doJSON(ctx, "GET", "/api/agent/resource-status/"+kind+"/"+url.PathEscape(slug), nil, &result)
	if err == nil {
		err = result.Validate()
	}
	return result, err
}
func (h *MCPHandle) Status(ctx context.Context) (ResourceStatus, error) {
	return resourceStatus(ctx, h.agent, "mcp_server", h.slug)
}
func (h *ConnectionHandle) Status(ctx context.Context) (ResourceStatus, error) {
	return resourceStatus(ctx, h.agent, "connection", h.slug)
}
func (h *ConnectorHandle) Status(ctx context.Context) (ResourceStatus, error) {
	return resourceStatus(ctx, h.agent, "connector", h.slug)
}

// registerResourceChange runs under the existing registration lock. Notification
// is an ordinary durable job; callback return never means compatibility acceptance.
func (a *Agent) registerResourceChange(kind, slug string, handler func(context.Context, ResourceChange) error) {
	if handler == nil {
		return
	}
	if a.changeHandlers == nil {
		a.changeHandlers = make(map[string]func(context.Context, ResourceChange) error)
		registerJob(a, &Job[ResourceChange, struct{}]{Name: wire.ResourceChangeHandler, Version: 1, Description: "Assess observable external interface changes", Timeout: 5 * time.Minute, MaxAttempts: 10, MaxConcurrency: 1, Handler: func(ctx context.Context, _ JobContext, c ResourceChange) (struct{}, error) {
			changes, err := resourceChanges(ctx, a, c.ResourceType, c.Slug)
			if err != nil {
				return struct{}{}, err
			}
			current := false
			for _, change := range changes {
				if change.ID == c.ID && change.Status == "pending" {
					current = true
					c = change
				}
			}
			if !current {
				return struct{}{}, nil
			}
			callback := a.changeHandlers[c.ResourceType+":"+c.Slug]
			if callback == nil {
				return struct{}{}, errors.New("agentsdk: change callback is not registered")
			}
			return struct{}{}, callback(ctx, c)
		}}, []byte(`{"type":"object","required":["id","resourceType","slug"],"properties":{"id":{"type":"string"},"resourceType":{"type":"string"},"slug":{"type":"string"}},"additionalProperties":true}`))
	}
	a.changeHandlers[kind+":"+slug] = handler
}
