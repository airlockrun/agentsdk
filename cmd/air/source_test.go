package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

const testSourceRevision = "33333333-3333-3333-3333-333333333333"

func TestCmdCloneCreatesBoundWorkspace(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const agentID = "11111111-1111-1111-1111-111111111111"
	source := t.TempDir()
	mustWrite(t, filepath.Join(source, "go.mod"), "module cloned\n")
	mustWrite(t, filepath.Join(source, "main.go"), "package main\n")
	mustWrite(t, filepath.Join(source, "setup.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(source, "setup.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	state, err := sourcebundle.Digest(source)
	if err != nil {
		t.Fatal(err)
	}
	srv := sourceServer(t, agentID, "cloned-agent", source, state)
	defer srv.Close()
	if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "clone")
	if err := cmdClone([]string{agentID, dst, "--url", srv.URL, "--target", "production"}); err != nil {
		t.Fatalf("cmdClone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "main.go")); err != nil {
		t.Fatalf("cloned source missing: %v", err)
	}
	binding, ok, err := loadAgentBinding(dst)
	if err != nil || !ok {
		t.Fatalf("binding = %#v, ok=%v, err=%v", binding, ok, err)
	}
	remote, ok := binding.remote(defaultRemoteName)
	if binding.SourceBase != (workspaceSourceBase{Origin: srv.URL, RuntimeID: agentID, RevisionID: testSourceRevision}) {
		t.Fatalf("clone did not bind directory to its actual source base: %+v", binding.SourceBase)
	}
	if !ok || remote.AgentID != agentID || remote.Targets[agentID].SourceState != state || remote.Targets[agentID].SourceETag == "" || remote.AirlockURL != srv.URL {
		t.Fatalf("remote = %#v, ok=%v", remote, ok)
	}
	if _, err := os.Stat(filepath.Join(dst, ".airlock", "local", "agent.toml")); err != nil {
		t.Fatalf("local binding missing: %v", err)
	}
}

func TestCmdCloneReplacesBootstrapModule(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const agentID = "11111111-1111-1111-1111-111111111111"
	source := t.TempDir()
	mustWrite(t, filepath.Join(source, "go.mod"), "module cloned\n")
	mustWrite(t, filepath.Join(source, "main.go"), "package main\n")
	state, err := sourcebundle.Digest(source)
	if err != nil {
		t.Fatal(err)
	}
	srv := sourceServer(t, agentID, "cloned-agent", source, state)
	defer srv.Close()
	if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	mustWrite(t, filepath.Join(dst, "go.mod"), "module airlock.bootstrap\n\ngo 1.26\n\nrequire github.com/airlockrun/agentsdk v0.4.0-rc.32\n\ntool github.com/airlockrun/agentsdk/cmd/air\n")
	mustWrite(t, filepath.Join(dst, "go.sum"), "bootstrap sum\n")

	if err := cmdClone([]string{agentID, dst, "--url", srv.URL, "--target", "production"}); err != nil {
		t.Fatalf("cmdClone: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(dst, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "module cloned\n" {
		t.Fatalf("go.mod = %q, want cloned module", body)
	}
	if _, err := os.Stat(filepath.Join(dst, "go.sum")); !os.IsNotExist(err) {
		t.Fatalf("bootstrap go.sum remains: %v", err)
	}
}

func TestCmdClonePreservesBootstrapModuleOnDownloadFailure(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const agentID = "11111111-1111-1111-1111-111111111111"
	source := t.TempDir()
	mustWrite(t, filepath.Join(source, "go.mod"), "module cloned\n")
	srv := sourceServer(t, agentID, "cloned-agent", source, "sha256:wrong")
	defer srv.Close()
	if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	bootstrapMod := "module airlock.bootstrap\n\ngo 1.26\n\nrequire github.com/airlockrun/agentsdk v0.4.0-rc.32\n\ntool github.com/airlockrun/agentsdk/cmd/air\n"
	mustWrite(t, filepath.Join(dst, "go.mod"), bootstrapMod)

	err := cmdClone([]string{agentID, dst, "--url", srv.URL, "--target", "production"})
	if err == nil {
		t.Fatal("cmdClone succeeded with invalid source state")
	}
	body, readErr := os.ReadFile(filepath.Join(dst, "go.mod"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(body) != bootstrapMod {
		t.Fatalf("bootstrap go.mod changed after failure:\n%s", body)
	}
}

func TestRestoreBootstrapFilesRemovesPartialClone(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"go.mod": []byte("module airlock.bootstrap\n"),
		"go.sum": []byte("sum\n"),
	}
	mustWrite(t, filepath.Join(dir, "go.mod"), "module cloned\n")
	mustWrite(t, filepath.Join(dir, "main.go"), "package main\n")
	mustWrite(t, filepath.Join(dir, ".airlock", "local", "agent.toml"), "partial\n")
	t.Chdir(dir)

	if err := restoreBootstrapFiles(".", files); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0].Name() != ".airlock" || entries[1].Name() != "go.mod" || entries[2].Name() != "go.sum" {
		t.Fatalf("restored entries = %v", entries)
	}
	if body, err := os.ReadFile(filepath.Join(dir, ".airlock/local/agent.toml")); err != nil || string(body) != "partial\n" {
		t.Fatal("unexplained metadata was removed", err)
	}
	for name, want := range files {
		body, err := os.ReadFile(name)
		if err != nil || string(body) != string(want) {
			t.Fatalf("%s = %q, %v; want %q", name, body, err, want)
		}
	}
}

func TestCmdCloneRetainsStableLockOnInvalidState(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const agentID = "11111111-1111-1111-1111-111111111111"
	source := t.TempDir()
	mustWrite(t, filepath.Join(source, "go.mod"), "module cloned\n")
	srv := sourceServer(t, agentID, "cloned-agent", source, "sha256:wrong")
	defer srv.Close()
	if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "clone")
	err := cmdClone([]string{agentID, dst, "--url", srv.URL, "--target", "production"})
	if err == nil || !strings.Contains(err.Error(), "response declared sha256:wrong") {
		t.Fatalf("cmdClone error = %v", err)
	}
	if files, err := sourcebundle.Files(dst); err != nil || len(files) != 0 {
		t.Fatalf("failed clone retained source: %v %v", files, err)
	}
	if info, err := os.Lstat(filepath.Join(dst, ".airlock/local/source-sync/lock")); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatal("stable lock missing", err)
	}
}

func TestCmdPullRefusesTwoSidedChange(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const agentID = "11111111-1111-1111-1111-111111111111"
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module initial\n")
	baseState, err := sourcebundle.Digest(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "local.txt"), "local change")
	remoteSource := t.TempDir()
	mustWrite(t, filepath.Join(remoteSource, "go.mod"), "module remote\n")
	remoteState, err := sourcebundle.Digest(remoteSource)
	if err != nil {
		t.Fatal(err)
	}
	srv := sourceServer(t, agentID, "agent", remoteSource, remoteState)
	defer srv.Close()
	if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	binding := agentBinding{}
	binding.putRemote(defaultRemoteName, agentRemoteBinding{
		AirlockURL: srv.URL, AgentID: agentID, Slug: "agent", Targets: map[string]targetSourceBinding{agentID: {Name: "production", SourceState: baseState}},
	})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	err = cmdPull([]string{dir, "--target", "production"})
	if err == nil || !strings.Contains(err.Error(), "local and remote source both changed") || !strings.Contains(err.Error(), "pull --merge --target") {
		t.Fatalf("cmdPull error = %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(dir, "local.txt")); err != nil || string(body) != "local change" {
		t.Fatalf("local source changed: %q, %v", body, err)
	}
}

func TestResolveSourceAirlockCloneDoesNotRebindCurrentWorkspace(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, agentBindingPath), "not valid TOML")

	flags := sourceFlags{url: "https://other.example", remote: "prod"}
	baseURL, remoteName, err := resolveSourceAirlock(dir, flags, false)
	if err != nil {
		t.Fatalf("clone resolveSourceAirlock: %v", err)
	}
	if baseURL != "https://other.example" || remoteName != "prod" {
		t.Fatalf("baseURL=%q remoteName=%q", baseURL, remoteName)
	}
	if _, _, err := resolveSourceAirlock(dir, flags, true); err == nil {
		t.Fatalf("pull resolveSourceAirlock error = %v", err)
	}
}

func TestUploadSourceSendsPrecondition(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module test\n")
	state, err := sourcebundle.Digest(dir)
	if err != nil {
		t.Fatal(err)
	}
	version := wire.SourceVersion{Revision: testSourceRevision, Generation: 4}
	var gotMatch, gotMessage, gotBaseRuntime, gotBaseRevision string
	srv := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMatch = r.Header.Get("If-Match")
		gotMessage = r.Header.Get("X-Airlock-Commit-Message")
		gotBaseRuntime, gotBaseRevision = r.Header.Get(wire.SourceBaseRuntimeHeader), r.Header.Get(wire.SourceBaseRevisionHeader)
		w.Header().Set(wire.SourceStateHeader, state)
		w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
		w.Header().Set(wire.SourceGenerationHeader, "4")
		w.Header().Set(wire.SourceTaskHeader, "44444444-4444-4444-4444-444444444444")
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	base := workspaceSourceBase{RuntimeID: testBuildAgentID, RevisionID: previewOwnerID}
	got, err := uploadSource(context.Background(), srv.URL, "token", "/api/v1/agents/agent/source", dir, version.ETag(), "Add reminders", "", base)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != state || unquoteETag(gotMatch) != version.ETag() || gotMessage != "Add reminders" {
		t.Fatalf("accepted=%#v If-Match=%q message=%q", got, gotMatch, gotMessage)
	}
	if gotBaseRuntime != base.RuntimeID || gotBaseRevision != base.RevisionID || gotBaseRevision == version.Revision {
		t.Fatalf("actual source base replaced by fresh target metadata: runtime=%s revision=%s", gotBaseRuntime, gotBaseRevision)
	}
}

func sourceServer(t *testing.T, agentID, slug, source, state string) *httptest.Server {
	t.Helper()
	return newProductionTargetServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + agentID:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agent":{"id":"` + agentID + `","slug":"` + slug + `"}}`))
		case "/api/v1/agents/" + agentID + "/source":
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()))
			w.Header().Set(wire.SourceStateHeader, state)
			w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
			w.Header().Set(wire.SourceGenerationHeader, "1")
			if _, err := sourcebundle.WriteArchive(w, source); err != nil {
				t.Errorf("WriteArchive: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
}
