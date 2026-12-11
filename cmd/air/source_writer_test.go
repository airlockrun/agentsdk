package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/sourcebundle"
)

func TestSourceWriterMixedCommands(t *testing.T) {
	installTestLauncher(t, true)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	const app = "11111111-1111-4111-8111-111111111111"
	root, remote := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(root, "value"), "local")
	mustWrite(t, filepath.Join(remote, "value"), "remote")
	state, err := sourcebundle.Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	upstream := sourceServer(t, app, "sync", remote, state)
	defer upstream.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var once, released sync.Once
	unpause := func() { released.Do(func() { close(release) }) }
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/source") {
			once.Do(func() { close(entered) })
			<-release
		}
		upstream.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	defer unpause()
	if err := saveLoginCredentials(server.URL, "sync@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	binding := agentBinding{}
	binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL, AgentID: app, Slug: "sync"})
	if err := writeAgentBinding(root, binding); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmdPull([]string{root, "--force"}) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("pull stopped before download: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("pull did not reach download barrier")
	}
	for _, args := range [][]string{{"pull", root, "--merge"}, {"build", root}, {"status", "--dir", root}, {"deploy", "status", root}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "owns this directory") {
			t.Fatalf("mixed writer %v: %v", args, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "local" {
		t.Fatal("blocked writer changed files", err)
	}
	unpause()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "remote" {
		t.Fatal("ordinary forced replacement changed semantics", err)
	}
	s, err := sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Begin("pending-operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"pull", root, "--force"}, {"build", root}, {"status", "--dir", root}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "airlock recover") {
			t.Fatalf("internal CLI journal gate %v: %v", args, err)
		}
	}
}

func TestInitializerWriterExclusion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	root, remote := t.TempDir(), t.TempDir()
	mustWrite(t, filepath.Join(remote, "value"), "cloned")
	state, err := sourcebundle.Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	const app = "11111111-1111-4111-8111-111111111111"
	server := sourceServer(t, app, "sync", remote, state)
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "sync@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	writer, err := sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(root, ".airlock/local/source-sync/lock")
	before, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdInit([]string{root}); err == nil || !strings.Contains(err.Error(), "owns this directory") {
		t.Fatalf("init bypassed writer: %v", err)
	}
	args := []string{app, root, "--url", server.URL, "--target", "production"}
	if err := cmdClone(args); err == nil || !strings.Contains(err.Error(), "owns this directory") {
		t.Fatalf("clone bypassed writer: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmdClone(args); err != nil {
		t.Fatal("clone could not reuse coordination-only destination", err)
	}
	after, err := os.Stat(lock)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("initializer replaced stable lock inode", err)
	}
}
