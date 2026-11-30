package agentsdk

import "github.com/airlockrun/agentsdk/wire"

// JobQueueFullError means no new job was accepted. Retrying with the same ID
// after capacity becomes available is safe; use bounded backoff, not a busy loop.
type JobQueueFullError struct {
	wire.JobQueueFullResponse
}

func (e *JobQueueFullError) Error() string { return e.JobQueueFullResponse.Error }
