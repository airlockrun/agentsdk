package agentsdk

import (
	"context"
	"errors"
	"fmt"

	"github.com/airlockrun/agentsdk/wire"
)

// ApplicationLock contains public diagnostics, never credentials or private logs.
type ApplicationLock struct {
	MessageMarkdown string
	Diagnostics     LockDiagnostics
}
type LockDiagnostics = wire.LockDiagnostics
type LockInfo = wire.ApplicationLockInfo

// Lock persists an exact deployment lock. Candidate startup stages the identity
// until successful publication of that exact build and runtime generation.
func (a *Agent) Lock(ctx context.Context, lock ApplicationLock) (string, error) {
	if !a.runtimeAvailable() {
		return "", a.runtimeUnavailable("Lock")
	}
	var result wire.LockApplicationResponse
	if err := a.client.doJSON(ctx, "POST", "/api/agent/locks", wire.LockApplicationRequest{MessageMarkdown: a.redactSensitive(lock.MessageMarkdown), Diagnostics: lock.Diagnostics}, &result); err != nil {
		return "", fmt.Errorf("agentsdk: lock: %w", err)
	}
	if result.LockID == "" {
		return "", errors.New("agentsdk: lock: host returned no lock identity")
	}
	return result.LockID, nil
}

// Locks inspects durable active and current-candidate lock identities.
func (a *Agent) Locks(ctx context.Context) ([]LockInfo, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("Locks")
	}
	var result wire.ListApplicationLocksResponse
	if err := a.client.doJSON(ctx, "GET", "/api/agent/locks", nil, &result); err != nil {
		return nil, fmt.Errorf("agentsdk: locks: %w", err)
	}
	return result.Locks, nil
}

// Unlock resolves only the exact application-owned lock after application
// verification. Candidate resolution is staged until that build publishes.
func (a *Agent) Unlock(ctx context.Context, lockID string) error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("Unlock")
	}
	if err := a.client.doJSON(ctx, "POST", "/api/agent/locks/resolve", wire.UnlockApplicationRequest{LockID: lockID}, nil); err != nil {
		return fmt.Errorf("agentsdk: unlock: %w", err)
	}
	return nil
}
