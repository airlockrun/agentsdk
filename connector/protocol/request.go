package protocol

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ValidateRequestIdentity validates an immutable admission identity. The UUID's
// timestamp bounds its lifetime even after the host removes its replay receipt.
func ValidateRequestIdentity(id string, deadline, now time.Time) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.Variant() != uuid.RFC4122 {
		return errors.New("connector protocol: request ID must be a UUIDv7")
	}
	seconds, nanos := parsed.Time().UnixTime()
	issued := time.Unix(seconds, nanos).UTC()
	if issued.After(now.Add(RequestClockSkew)) {
		return errors.New("connector protocol: request timestamp exceeds the permitted 5-second clock skew")
	}
	if deadline.IsZero() || !deadline.After(issued) || deadline.After(issued.Add(RequestTTL)) {
		return errors.New("connector protocol: request deadline must be within 30 seconds of its UUIDv7 timestamp")
	}
	if !deadline.After(now) {
		return context.DeadlineExceeded
	}
	return nil
}
