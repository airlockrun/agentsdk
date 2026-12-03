package connector

import (
	"context"
	"time"

	"github.com/airlockrun/agentsdk/connector/protocol"
	"github.com/google/uuid"
)

// Request is an immutable admission identity. Keep both fields unchanged when
// retrying an uncertain submission; a new identity authorizes a new operation.
type Request struct {
	ID       uuid.UUID
	Deadline time.Time
}

// NewRequest creates a request valid for at most 30 seconds, bounded by ctx.
// Execution of an admitted long job has a separate deadline.
func NewRequest(ctx context.Context) (Request, error) {
	if err := ctx.Err(); err != nil {
		return Request{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Request{}, err
	}
	seconds, nanos := id.Time().UnixTime()
	deadline := time.Unix(seconds, nanos).UTC().Add(protocol.RequestTTL)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	return Request{ID: id, Deadline: deadline}, nil
}

func (r Request) Validate(now time.Time) error {
	return protocol.ValidateRequestIdentity(r.ID.String(), r.Deadline, now)
}
