package connector

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/connector/protocol"
)

func TestNewRequest(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "context deadline"}[bounded], func(t *testing.T) {
			ctx := t.Context()
			deadline := time.Now().Add(time.Second)
			if bounded {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, deadline)
				defer cancel()
			}
			request, err := NewRequest(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := request.Validate(time.Now()); err != nil {
				t.Fatal(err)
			}
			if bounded && !request.Deadline.Equal(deadline) {
				t.Fatalf("deadline = %v, want %v", request.Deadline, deadline)
			}
			seconds, nanos := request.ID.Time().UnixTime()
			if request.Deadline.After(time.Unix(seconds, nanos).Add(protocol.RequestTTL)) {
				t.Fatal("request exceeds bounded lifetime")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewRequest(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}
}
