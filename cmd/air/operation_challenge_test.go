package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOperationNotApprovedRequiresStructuredCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"terminal approval", newHTTPStatusError(403, "403 Forbidden", []byte(`{"error":"operation_not_approved","detail":"safe guidance"}`)), true},
		{"ordinary denial", newHTTPStatusError(403, "403 Forbidden", []byte(`{"error":"forbidden","detail":"operation_not_approved"}`)), false},
		{"prose", errors.New("403 Forbidden: operation_not_approved"), false},
		{"wrong status", newHTTPStatusError(500, "500 Internal Server Error", []byte(`{"error":"operation_not_approved"}`)), false},
		{"pending", &approvalRequiredError{id: fixtureJobID}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := operationNotApproved(tc.err); got != tc.want {
				t.Fatalf("classification=%v want=%v: %v", got, tc.want, tc.err)
			}
		})
	}
}

func TestOperationChallengeUsesMachineChannel(t *testing.T) {
	id := "11111111-1111-4111-8111-111111111111"
	// AF_UNIX pathname limits apply on Windows and Unix; test names must not
	// consume the socket address budget.
	dir, err := os.MkdirTemp("", "oc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("SOL_COMMAND_CONTROL_SOCKET", socket)
	reported := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		var signal struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(conn).Decode(&signal) != nil {
			return
		}
		reported <- signal.ID
		_ = json.NewEncoder(conn).Encode(map[string]bool{"accepted": true})
	}()
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Airlock-Operation-Challenge", id)
		w.WriteHeader(428)
	}))
	defer server.Close()
	client := &http.Client{Transport: approvalTransport{next: http.DefaultTransport}}
	_, err = client.Get(server.URL)
	var approval *approvalRequiredError
	if !errors.As(err, &approval) || approval.id != id {
		t.Fatal("typed challenge lost", err)
	}
	select {
	case got := <-reported:
		if got != id {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("no structured supervisor report")
	}
}

func TestStandaloneOperationChallengeDoesNotWaitForHuman(t *testing.T) {
	t.Setenv("SOL_COMMAND_CONTROL_SOCKET", "")
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Airlock-Operation-Challenge", "11111111-1111-4111-8111-111111111111")
		w.WriteHeader(428)
	}))
	defer server.Close()
	client := &http.Client{Transport: approvalTransport{next: http.DefaultTransport}}
	_, err := client.Get(server.URL)
	var approval *approvalRequiredError
	if !errors.As(err, &approval) {
		t.Fatal(err)
	}
}
