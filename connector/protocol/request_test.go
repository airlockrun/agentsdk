package protocol

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestValidateRequestIdentity(t *testing.T) {
	id := uuid.Must(uuid.NewV7())
	seconds, nanos := id.Time().UnixTime()
	issued := time.Unix(seconds, nanos).UTC()
	for _, tt := range []struct {
		name          string
		id            string
		deadline, now time.Time
		wantError     bool
	}{
		{"valid", id.String(), issued.Add(RequestTTL), issued, false},
		{"shorter original expiry", id.String(), issued.Add(time.Second), issued, false},
		{"invalid UUID", "broken", issued.Add(RequestTTL), issued, true},
		{"random UUID", uuid.NewString(), issued.Add(RequestTTL), issued, true},
		{"missing expiry", id.String(), time.Time{}, issued, true},
		{"expiry before birth", id.String(), issued, issued, true},
		{"millisecond clock skew", id.String(), issued.Add(RequestTTL), issued.Add(-time.Millisecond), false},
		{"maximum clock skew", id.String(), issued.Add(RequestTTL), issued.Add(-RequestClockSkew), false},
		{"excessive clock skew", id.String(), issued.Add(RequestTTL), issued.Add(-RequestClockSkew - time.Nanosecond), true},
		{"clock skew does not extend TTL", id.String(), issued.Add(RequestTTL + time.Nanosecond), issued.Add(-RequestClockSkew), true},
		{"clock skew does not extend expiry", id.String(), issued.Add(time.Second), issued.Add(time.Second), true},
		{"extended expiry", id.String(), issued.Add(RequestTTL + time.Nanosecond), issued, true},
		{"expired", id.String(), issued.Add(RequestTTL), issued.Add(RequestTTL), true},
		{"refreshed after cleanup", id.String(), issued.Add(3 * RequestTTL), issued.Add(2 * RequestTTL), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRequestIdentity(tt.id, tt.deadline, tt.now)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v", err)
			}
		})
	}
	if err := ValidateRequestIdentity(id.String(), issued.Add(RequestTTL), issued.Add(RequestTTL)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired = %v", err)
	}
}
