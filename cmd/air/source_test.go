package main

import (
	"bytes"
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

func TestDownloadSourceUsesDeclaredProjection(t *testing.T) {
	root := t.TempDir()
	mustWrite(t, filepath.Join(root, ".airlockignore"), "private\n")
	mustWrite(t, filepath.Join(root, "private"), "historical member")
	var archive bytes.Buffer
	historical, err := sourcebundle.WriteArchive(&archive, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, projection := range []string{"", "1"} {
		t.Run("projection="+projection, func(t *testing.T) {
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()))
				w.Header().Set(wire.SourceStateHeader, historical)
				w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
				w.Header().Set(wire.SourceGenerationHeader, "1")
				if projection != "" {
					w.Header().Set(wire.SourceProjectionHeader, projection)
				}
				_, _ = w.Write(archive.Bytes())
			}))
			defer server.Close()
			tmp, metadata, err := downloadSource(t.Context(), server.URL, testAccessToken, "/source")
			if tmp != "" {
				defer os.RemoveAll(tmp)
			}
			if projection != "" {
				if err == nil || !strings.Contains(err.Error(), "declared deployment projection") {
					t.Fatal("inconsistent projection accepted", err)
				}
				return
			}
			if err != nil || metadata.Projection != "" || metadata.State != historical {
				t.Fatal(metadata, err)
			}
			if data, err := os.ReadFile(filepath.Join(tmp, "private")); err != nil || string(data) != "historical member" {
				t.Fatal("historical archive was reprojected", err)
			}
		})
	}
}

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

func TestCmdPullHistoricalAirlockignoreMembers(t *testing.T) {
	const agentID = "11111111-1111-1111-1111-111111111111"
	for _, scenario := range []string{"fast forward", "force", "protected transition", "unbound historical target", "observed historical target"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root, remote := t.TempDir(), t.TempDir()
			for _, dir := range []string{root, remote} {
				mustWrite(t, filepath.Join(dir, ".airlockignore"), "private/\n")
				mustWrite(t, filepath.Join(dir, "go.mod"), "module fixture\n")
			}
			mustWrite(t, filepath.Join(root, "private/key"), "original")
			mustWrite(t, filepath.Join(remote, "private/key"), "historical member")
			base, err := sourcebundle.Digest(root)
			if err != nil {
				t.Fatal(err)
			}
			projection := ""
			if scenario == "protected transition" {
				projection = "1"
				base, err = sourcebundle.DeploymentDigest(root)
				if err != nil {
					t.Fatal(err)
				}
			}
			state, err := sourcebundle.Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			srv := sourceServer(t, agentID, "agent", remote, state)
			defer srv.Close()
			if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			binding := agentBinding{}
			targets := map[string]targetSourceBinding{agentID: {Name: "production", SourceState: base, SourceProjection: projection}}
			crossTarget := scenario == "unbound historical target" || scenario == "observed historical target"
			if crossTarget {
				const preview = "22222222-2222-4222-8222-222222222222"
				binding.SourceBase = workspaceSourceBase{Origin: srv.URL, RuntimeID: preview, RevisionID: testSourceRevision}
				projected, err := sourcebundle.DeploymentDigest(root)
				if err != nil {
					t.Fatal(err)
				}
				targets[preview] = targetSourceBinding{Name: "preview", SourceState: projected, SourceProjection: "1",
					SourceETag: (wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()}
				if scenario == "unbound historical target" {
					delete(targets, agentID)
				}
			}
			binding.putRemote(defaultRemoteName, agentRemoteBinding{
				AirlockURL: srv.URL, AgentID: agentID, Slug: "agent",
				Targets: targets,
			})
			if err := writeAgentBinding(root, binding); err != nil {
				t.Fatal(err)
			}
			args := []string{root, "--target", "production"}
			if scenario != "fast forward" {
				mustWrite(t, filepath.Join(root, "private/key"), "local edit")
				args = append(args, "--force")
			}
			err = cmdPull(args)
			want := "historical member"
			if scenario == "protected transition" || crossTarget {
				if err == nil || !strings.Contains(err.Error(), "excluded local data") {
					t.Fatal("expected protection before mutation", err)
				}
				want = "local edit"
			} else if err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(body) != want {
				t.Fatal("wrong historical file", err)
			}
			got, _, err := loadAgentBinding(root)
			if err != nil || got.Remotes[defaultRemoteName].Targets[agentID].SourceProjection != projection {
				t.Fatal(got.SourceBase, err)
			}
			if crossTarget && got.SourceBase != binding.SourceBase {
				t.Fatal("refusal changed workspace coordinates")
			}
			if scenario != "protected transition" && got.SourceBase.RevisionID != testSourceRevision {
				t.Fatal("historical base not adopted")
			}
		})
	}
}

func TestCmdPullDeploymentPreservesLocalExclusions(t *testing.T) {
	const agentID = "11111111-1111-1111-1111-111111111111"
	for _, scenario := range []string{"fast forward", "force", "force collision", "force policy removal", "unknown projection"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			root, remote := t.TempDir(), t.TempDir()
			for _, dir := range []string{root, remote} {
				mustWrite(t, filepath.Join(dir, ".gitignore"), "*.env\n!é.env\n")
				mustWrite(t, filepath.Join(dir, "go.mod"), "module fixture\n")
			}
			mustWrite(t, filepath.Join(root, ".airlockignore"), "private/\n")
			mustWrite(t, filepath.Join(root, "é.env"), "previous")
			mustWrite(t, filepath.Join(root, "private/key"), "private bytes")
			mustWrite(t, filepath.Join(remote, "é.env"), "incoming")
			if scenario != "force collision" && scenario != "force policy removal" {
				mustWrite(t, filepath.Join(remote, ".airlockignore"), "private/\n")
			}
			if scenario == "force collision" {
				mustWrite(t, filepath.Join(remote, "private/key"), "replacement")
			}
			base, err := sourcebundle.DeploymentDigest(root)
			if err != nil {
				t.Fatal(err)
			}
			d, err := sourcebundle.FreezeDeployment(remote)
			if err != nil {
				t.Fatal(err)
			}
			srv := newProductionTargetServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/agents/"+agentID {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"agent":{"id":"` + agentID + `","slug":"agent"}}`))
					return
				}
				if r.URL.Path != "/api/v1/agents/"+agentID+"/source" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()))
				w.Header().Set(wire.SourceStateHeader, d.Digest())
				w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
				w.Header().Set(wire.SourceGenerationHeader, "1")
				w.Header().Set(wire.SourceProjectionHeader, "1")
				if scenario == "unknown projection" {
					w.Header().Set(wire.SourceProjectionHeader, "99")
				}
				_, _ = w.Write(d.Archive())
			}))
			defer srv.Close()
			if err := saveLoginCredentials(srv.URL, "dev@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			binding := agentBinding{}
			binding.putRemote(defaultRemoteName, agentRemoteBinding{
				AirlockURL: srv.URL, AgentID: agentID, Slug: "agent",
				Targets: map[string]targetSourceBinding{agentID: {Name: "production", SourceState: base, SourceProjection: "1"}},
			})
			if err := writeAgentBinding(root, binding); err != nil {
				t.Fatal(err)
			}
			args := []string{root, "--target", "production"}
			if strings.HasPrefix(scenario, "force") {
				mustWrite(t, filepath.Join(root, "edited"), "discardable")
				args = append(args, "--force")
			}
			err = cmdPull(args)
			success := scenario == "fast forward" || scenario == "force"
			if (err == nil) != success {
				t.Fatalf("success=%t err=%v", success, err)
			}
			if !success && !strings.Contains(err.Error(), "excluded local data") && !strings.Contains(err.Error(), "unsupported or ambiguous target source projection") {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(data) != "private bytes" {
				t.Fatal("lost private file", err)
			}
			got, _, err := loadAgentBinding(root)
			if err != nil {
				t.Fatal(err)
			}
			if success {
				state, err := sourcebundle.DeploymentDigest(root)
				if err != nil || state != d.Digest() || got.SourceBase.RevisionID != testSourceRevision || got.Remotes[defaultRemoteName].Targets[agentID].SourceProjection != "1" {
					t.Fatal(state, got.SourceBase, err)
				}
			} else if data, err := os.ReadFile(filepath.Join(root, "é.env")); err != nil || string(data) != "previous" || got.SourceBase.RevisionID != "" {
				t.Fatal("conflicting pull changed source or base", err)
			}
		})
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
	candidate, err := sourcebundle.FreezeDeployment(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := uploadSource(context.Background(), srv.URL, "token", "/api/v1/agents/agent/source", candidate, version.ETag(), "Add reminders", "", base, "")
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
