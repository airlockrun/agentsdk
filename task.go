package agentsdk

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/airlockrun/agentsdk/wire"
)

// TaskInfo is the native durable job snapshot, including its raw eventual output.
// Provider-owned jobs retain their provider agentId; application caller ownership
// authorizes only work accepted under that application's delegated origin.
type TaskInfo = wire.JobInfo

func taskJobID(handle string) (string, error) {
	id, ok := strings.CutPrefix(handle, "job:")
	if !ok {
		return "", errors.New("agentsdk: task handle must use job:UUID")
	}
	if err := validateJobID(id); err != nil {
		return "", err
	}
	return id, nil
}

// GetTask reads a durable task owned by this application caller. A job handle
// grants no authority over other provider jobs or their storage namespaces.
func (a *Agent) GetTask(ctx context.Context, handle string) (TaskInfo, error) {
	if !a.runtimeAvailable() {
		return TaskInfo{}, a.runtimeUnavailable("GetTask")
	}
	id, err := taskJobID(handle)
	if err != nil {
		return TaskInfo{}, err
	}
	var response wire.GetJobResponse
	if err := a.client.doJSON(ctx, "GET", "/api/agent/jobs/"+id, nil, &response); err != nil {
		return TaskInfo{}, err
	}
	if response.Job.ID != id || response.Job.AgentID == "" {
		return TaskInfo{}, errors.New("agentsdk: task response identity mismatch")
	}
	switch JobStatus(response.Job.Status) {
	case JobStatusQueued, JobStatusRunning, JobStatusSucceeded, JobStatusFailed, JobStatusCancelled:
	default:
		return TaskInfo{}, fmt.Errorf("agentsdk: invalid task status %q", response.Job.Status)
	}
	return response.Job, nil
}

// WaitTask observes for at most timeout (0–30 seconds). Timeout returns the
// current snapshot. Cancelling observation never cancels the durable job.
func (a *Agent) WaitTask(ctx context.Context, handle string, timeout time.Duration) (TaskInfo, error) {
	if timeout < 0 || timeout > 30*time.Second {
		return TaskInfo{}, errors.New("agentsdk: task wait timeout must be between 0 and 30 seconds")
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return TaskInfo{}, err
		}
		info, err := a.GetTask(ctx, handle)
		if err != nil || info.Status == string(JobStatusSucceeded) || info.Status == string(JobStatusFailed) || info.Status == string(JobStatusCancelled) || !time.Now().Before(deadline) {
			return info, err
		}
		timer := time.NewTimer(min(250*time.Millisecond, time.Until(deadline)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return TaskInfo{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// CancelTask requests cancellation of this application's accepted durable work.
// It does not roll back completed effects or authorize a retry.
func (a *Agent) CancelTask(ctx context.Context, handle string) error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("CancelTask")
	}
	id, err := taskJobID(handle)
	if err != nil {
		return err
	}
	return a.client.doJSON(ctx, "DELETE", "/api/agent/jobs/"+id, nil, nil)
}
