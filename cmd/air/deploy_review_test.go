package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk"
	"github.com/airlockrun/agentsdk/internal/launcher"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

func TestDeployRejectsMissingValuesBeforeDiscovery(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.Error(w, "unexpected", 500)
	}))
	defer server.Close()
	for _, args := range [][]string{{"-m", "--dry-run"}, {"--message", "--diff"}, {"--bind", "--dry-run", "-m", "publish"}, {"--target", "--dry-run", "-m", "publish"}, {"--description", "--dry-run", "--create", "-m", "publish"}, {"--agent", "-m", "publish"}} {
		if _, err := parseDeployFlags(args); err == nil {
			t.Fatalf("parsed missing value: %v", args)
		}
		if err := run(append([]string{"deploy", dir, "--url", server.URL}, args...)); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".airlock")); !os.IsNotExist(err) {
		t.Fatalf("invalid syntax created workspace state: %v", err)
	}
}

func TestDeployDryRunCredentialSnapshot(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	for _, scenario := range []string{"fresh", "missing", "expired", "target rejected", "download rejected", "launcher rejected"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config")
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Setenv("APPDATA", config)
			t.Setenv("HOME", root)
			dir := filepath.Join(root, "source")
			mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
			candidate, err := sourcebundle.FreezeDeployment(dir)
			if err != nil {
				t.Fatal(err)
			}
			prefix := "/api/v1/agents/" + testBuildAgentID
			target := prefix + "/deployments/production"
			requests := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected mutation: %s %s", r.Method, r.URL)
				}
				if r.URL.Path == launcher.MetadataPath {
					if r.Header.Get("Authorization") != "" {
						t.Error("credential sent to launcher discovery")
					}
					if scenario == "launcher rejected" {
						http.Error(w, "denied", 401)
						return
					}
					fmt.Fprint(w, `{}`)
					return
				}
				requests[r.URL.Path]++
				if requests[r.URL.Path] > 1 || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("unexpected retry or credential", r.URL)
				}
				switch r.URL.Path {
				case prefix:
					if scenario == "target rejected" {
						http.Error(w, "denied", 401)
						return
					}
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
				case target:
					fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"production","name":"production","sourceRevisionId":%q}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID, testSourceRevision)
				case target + "/source":
					if scenario == "download rejected" {
						http.Error(w, "denied", 401)
						return
					}
					w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()))
					w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
					w.Header().Set(wire.SourceStateHeader, candidate.Digest())
					w.Header().Set(wire.SourceGenerationHeader, "1")
					_, _ = w.Write(candidate.Archive())
				default:
					t.Error("unexpected request", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if scenario != "missing" {
				path, err := credentialsPath()
				if err != nil {
					t.Fatal(err)
				}
				token := testAccessToken
				if scenario == "expired" {
					token = "e30.eyJleHAiOjEsImNsaWVudF9raW5kIjoiY2xpIn0.signature"
				}
				writeAdmissionCredentials(t, path, map[string]credentialSession{server.URL + "/": {AccessToken: token, RefreshToken: "do-not-refresh"}}, 0o644)
			}
			before := admissionSnapshot(t, root)
			out, err := invokeFixture(t, "deploy", dir, "--url", server.URL, "--agent", testBuildAgentID, "--dry-run", "--json")
			if (err == nil) != (scenario == "fresh") || !reflect.DeepEqual(before, admissionSnapshot(t, root)) {
				t.Fatalf("credential or workspace change, or wrong outcome: %v %s", err, out)
			}
			if (scenario == "missing" || scenario == "expired" || scenario == "launcher rejected") && len(requests) != 0 {
				t.Fatal("sent stale credentials", requests)
			}
		})
	}
}

func TestDeployDryRunNewApp(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	mustWrite(t, filepath.Join(dir, ".airlockignore"), "private/\n")
	mustWrite(t, filepath.Join(dir, "private", "key"), "private bytes")
	for _, args := range [][]string{{"--diff", "-m", "message"}, {"--dry-run", "--wait"}, {"--dry-run", "--launch"}} {
		if err := run(append([]string{"deploy", dir}, args...)); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	out, err := invokeFixture(t, "deploy", dir, "--create", "--dry-run", "--diff", "--json")
	if err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, out)
	if result.Operation != nil || result.Status != "completed" || !strings.Contains(out, `"emptyBaseline":true`) || !strings.Contains(out, "+module candidate") || strings.Contains(out, "private bytes") {
		t.Fatalf("new app review: %s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".airlock")); !os.IsNotExist(err) {
		t.Fatalf("review created workspace state: %v", err)
	}
	mustWrite(t, filepath.Join(dir, "airlock.toml"), "[build]\nruntime_files = [\"private/key\"]\n")
	if err := run([]string{"deploy", dir, "--create", "--dry-run"}); err == nil || !strings.Contains(err.Error(), "runtime files") {
		t.Fatalf("accepted excluded runtime file: %v", err)
	}
}

func TestDeployDryRunExactTarget(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir, base := t.TempDir(), t.TempDir()
	for _, root := range []string{dir, base} {
		mustWrite(t, filepath.Join(root, "go.mod"), "module candidate\n")
		mustWrite(t, filepath.Join(root, "run"), "run\n")
	}
	mustWrite(t, filepath.Join(base, "edit"), "old\n")
	mustWrite(t, filepath.Join(base, "gone"), "removed\n")
	mustWrite(t, filepath.Join(base, "private"), "old secret")
	mustWrite(t, filepath.Join(dir, "edit"), "new\n")
	mustWrite(t, filepath.Join(dir, "added"), "added text\n")
	mustWrite(t, filepath.Join(dir, ".airlockignore"), "private\n")
	mustWrite(t, filepath.Join(dir, "private"), "new secret")
	mustWrite(t, filepath.Join(dir, "binary"), "\x00hidden")
	if err := os.Chmod(filepath.Join(dir, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	var baseline bytes.Buffer
	state, err := sourcebundle.WriteArchive(&baseline, base)
	if err != nil {
		t.Fatal(err)
	}
	target := wire.SourceVersion{Revision: testSourceRevision, Generation: 9}
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/"
	mode := ""
	reads := 0
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
		case prefix + previewRuntimeID:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","name":%q,"ownerUserId":%q,"sourceRevisionId":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewName, previewOwnerID, target.Revision)
		case prefix + previewName + "/source":
			reads++
			if mode == "first writer" || mode == "existing lock" {
				writer, err := sourcebundle.OpenSourceSync(dir)
				if mode == "first writer" {
					if err != nil {
						t.Error(err)
						return
					}
					if err := os.WriteFile(filepath.Join(dir, ".airlockignore"), []byte("private\nadded\n"), 0644); err != nil {
						t.Error(err)
					}
					if err := writer.Close(); err != nil {
						t.Error(err)
					}
				} else if err == nil {
					writer.Close()
					t.Error("writer entered during guarded review")
				} else if !strings.Contains(err.Error(), "owns this directory") {
					t.Error(err)
				}
			}
			if mode == "missing" {
				http.NotFound(w, r)
				return
			}
			version := target
			if mode == "moved" {
				version.Revision = previewWorkspaceID
			}
			w.Header().Set("ETag", quoteETag(version.ETag()))
			w.Header().Set(wire.SourceRevisionHeader, version.Revision)
			w.Header().Set(wire.SourceGenerationHeader, "9")
			w.Header().Set(wire.SourceStateHeader, state)
			if mode == "wrong digest" {
				w.Header().Set(wire.SourceStateHeader, "sha256:wrong")
			}
			if mode == "wrong generation" {
				w.Header().Set(wire.SourceGenerationHeader, "10")
			}
			if mode == "unknown projection" {
				w.Header().Set(wire.SourceProjectionHeader, "2")
			}
			if mode == "duplicate projection" {
				w.Header().Add(wire.SourceProjectionHeader, "1")
				w.Header().Add(wire.SourceProjectionHeader, "1")
			}
			_, _ = w.Write(baseline.Bytes())
		default:
			t.Errorf("unexpected task, preview creation or other request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "review@example.test", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	binding := agentBinding{SourceBase: workspaceSourceBase{Origin: server.URL, RuntimeID: previewRuntimeID, RevisionID: previewWorkspaceID}}
	binding.putRemote("corp", agentRemoteBinding{
		AirlockURL: server.URL, AgentID: testBuildAgentID,
		Previews: map[string]previewReference{testBuildAgentID: {DeploymentID: previewRuntimeID, Name: previewName}},
		Targets: map[string]targetSourceBinding{previewRuntimeID: {
			Name: previewName, OwnerUserID: previewOwnerID, SourceETag: "stale", PendingTask: previewTaskID,
		}},
	})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, agentBindingPath))
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := sourcebundle.FreezeDeployment(dir)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"deploy", dir, "--target", "preview", "--dry-run", "--force"}
	out, err := invokeFixture(t, append(args, "--diff", "--json")...)
	if err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, out)
	var document struct{ Data deploymentReview }
	if err := json.Unmarshal([]byte(out), &document); err != nil {
		t.Fatal(err)
	}
	got := document.Data
	if !got.DryRun || got.EmptyBaseline || !got.Stale || got.Conflict != "stale_target" || got.TargetETag != target.ETag() || got.TargetState != state || got.SourceState != candidate.Digest() || got.ProjectionVersion != sourcebundle.DeploymentVersion || got.Exclusions.Airlock != 1 || result.Operation != nil || reads != 1 {
		t.Fatalf("review: %s", out)
	}
	changes := map[string]sourcebundle.DeploymentChange{}
	for _, change := range got.Changes {
		changes[change.Path] = change
	}
	if changes["edit"].Kind != "modified" || !strings.Contains(changes["edit"].Diff, "-old\n+new\n") || changes["added"].Kind != "added" || changes["gone"].Kind != "deleted" || changes["private"].Kind != "deleted" || !changes["private"].Excluded || changes["binary"].Omitted != "binary" || strings.Contains(out, "secret") || strings.Contains(out, "hidden") {
		t.Fatalf("unverified changes: %s", out)
	}
	if runtime.GOOS != "windows" && changes["run"].Kind != "mode" {
		t.Fatal("executable change missing")
	}
	out, err = invokeFixture(t, args...)
	if err != nil || !strings.Contains(out, "Dry run:") || !strings.Contains(out, "stale") || strings.Contains(out, "added text") || strings.Contains(out, "secret") {
		t.Fatalf("human summary: %s %v", out, err)
	}
	for _, mode = range []string{"missing", "moved", "wrong digest", "wrong generation", "unknown projection", "duplicate projection"} {
		out, err = invokeFixture(t, append(args, "--diff", "--json")...)
		if err == nil || strings.Contains(out, "added text") || strings.Contains(out, "secret") || decodeResult(t, out).Operation != nil {
			t.Fatalf("%s: %v %s", mode, err, out)
		}
	}
	after, err := os.ReadFile(filepath.Join(dir, agentBindingPath))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("review changed the binding")
	}
	if _, err := os.Stat(filepath.Join(dir, ".airlock/local/source-sync")); !os.IsNotExist(err) {
		t.Fatal("review acquired a workspace writer")
	}
	mode = "first writer"
	out, err = invokeFixture(t, append(args, "--diff", "--json")...)
	if err == nil || !strings.Contains(err.Error(), "source synchronization changed") || strings.Contains(out, "added text") || strings.Contains(out, previewRuntimeID) || strings.Contains(out, "sourceState") {
		t.Fatalf("published invalidated review: %v %s", err, out)
	}
	mode = "existing lock"
	snapshot := admissionSnapshot(t, dir)
	out, err = invokeFixture(t, append(args, "--diff")...)
	if err != nil || !strings.Contains(out, "Dry run:") || strings.Contains(out, "added text") || !reflect.DeepEqual(snapshot, admissionSnapshot(t, dir)) {
		t.Fatalf("guarded review: %v %s", err, out)
	}
}

func TestDeployReplacementFlags(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_DEVELOPER_RUN_ID", "")
	const replace = "--replace-production-source"
	digest := "airlock-source-review-v1:" + strings.Repeat("a", 64)
	for _, args := range [][]string{
		{replace, "-m", "publish"}, {"--review-digest", digest, "-m", "publish"},
		{replace, "--review-digest", "invalid", "-m", "publish"},
		{replace, "--review-digest", digest, "--dry-run"},
		{replace, "--dry-run", "--force"}, {replace, "--dry-run", "--create"},
		{replace, "--dry-run", "--target", "preview"}, {replace, "--dry-run", "--target", previewName},
		{replace, "--dry-run", "--target", "unknown"}, {replace, "--review-digest", "--dry-run"},
		{replace, "--review-digest", digest, "--review-digest", digest, "-m", "publish"},
	} {
		if _, err := parseDeployFlags(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", previewWorkspaceID)
	if _, err := parseDeployFlags([]string{replace, "--target", "production", "--dry-run"}); err == nil {
		t.Fatal("accepted hosted replacement")
	}
}

func TestDeployProductionReplacement(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_DEVELOPER_RUN_ID", "")
	for _, scenario := range []string{"base", "absent", "source drift", "config drift", "base drift", "target drift", "unauthorized", "redirect", "unknown status"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
			mustWrite(t, filepath.Join(dir, ".gitignore"), "*.env\n!é.env\n")
			mustWrite(t, filepath.Join(dir, "é.env"), "deployed\n")
			baseline, err := sourcebundle.FreezeDeployment(dir)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(dir, "é.env"), "replacement\n")
			candidate, err := sourcebundle.FreezeDeployment(dir)
			if err != nil || candidate.Digest() == baseline.Digest() {
				t.Fatal("missing projected change", err)
			}
			version := wire.SourceVersion{Revision: testSourceRevision, Generation: 7}
			base := workspaceSourceBase{RuntimeID: previewRuntimeID, RevisionID: previewOwnerID}
			if scenario == "absent" {
				base = workspaceSourceBase{}
			}
			config := wire.CandidateConfig{Version: 1, Selections: []wire.CandidateSelection{{Type: "connection", Slug: "db", ResourceID: previewWorkspaceID}}}
			header, err := config.HeaderValue()
			if err != nil {
				t.Fatal(err)
			}
			want, err := (wire.SourceReview{
				AppID: testBuildAgentID, RuntimeID: testBuildAgentID, TargetRevisionID: version.Revision,
				TargetGeneration: version.Generation, TargetSourceState: baseline.Digest(),
				BaseRuntimeID: base.RuntimeID, BaseRevisionID: base.RevisionID, DeploymentDigest: candidate.Digest(),
				ProjectionVersion: 1, ReplaceProductionSource: true, CandidateConfig: config,
			}).Digest()
			if err != nil {
				t.Fatal(err)
			}
			prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
			uploads := 0
			status := "succeeded"
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/agents/" + testBuildAgentID:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
				case "GET /api/v1/agent-sdk":
					fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
				case "GET " + prefix:
					fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"production","name":"production","sourceRevisionId":%q,"buildTaskStatus":%q}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID, version.Revision, status)
				case "GET " + prefix + "/source":
					w.Header().Set("ETag", quoteETag(version.ETag()))
					w.Header().Set(wire.SourceRevisionHeader, version.Revision)
					w.Header().Set(wire.SourceGenerationHeader, fmt.Sprint(version.Generation))
					w.Header().Set(wire.SourceStateHeader, baseline.Digest())
					w.Header().Set(wire.SourceProjectionHeader, "1")
					_, _ = w.Write(baseline.Archive())
				case "PUT " + prefix + "/source":
					uploads++
					for name, value := range map[string]string{
						"If-Match": quoteETag(version.ETag()), wire.SourceProjectionHeader: "1",
						wire.SourceIntentHeader: wire.ReplaceProductionSourceIntent, wire.SourceReviewDigestHeader: want,
						wire.SourceBaseRuntimeHeader: base.RuntimeID, wire.SourceBaseRevisionHeader: base.RevisionID,
						wire.CandidateConfigHeader: header,
					} {
						if r.Header.Get(name) != value {
							t.Errorf("incorrect %s: %q", name, r.Header.Get(name))
						}
					}
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, candidate.Archive()) {
						t.Error("different candidate", err)
					}
					if scenario == "unauthorized" {
						http.Error(w, "expired", http.StatusUnauthorized)
						return
					}
					if scenario == "redirect" {
						http.Redirect(w, r, "/unexpected", http.StatusFound)
						return
					}
					w.Header().Set(wire.SourceStateHeader, candidate.Digest())
					w.Header().Set(wire.SourceRevisionHeader, previewWorkspaceID)
					w.Header().Set(wire.SourceGenerationHeader, "7")
					w.Header().Set(wire.SourceTaskHeader, previewTaskID)
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if base.RuntimeID != "" {
				base.Origin = server.URL
			}
			path, err := credentialsPath()
			if err != nil {
				t.Fatal(err)
			}
			writeAdmissionCredentials(t, path, map[string]credentialSession{server.URL + "/": {AccessToken: testAccessToken, RefreshToken: "never-refresh"}}, 0644)
			before := admissionSnapshot(t, filepath.Dir(path))
			binding := agentBinding{SourceBase: base}
			binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID})
			if err := writeAgentBinding(dir, binding); err != nil {
				t.Fatal(err)
			}
			args := []string{"deploy", dir, "--json", "--replace-production-source", "--bind", "db=" + previewWorkspaceID}
			out, err := invokeFixture(t, append(args, "--dry-run", "--diff")...)
			var doc struct{ Data deploymentReview }
			if err != nil || json.Unmarshal([]byte(out), &doc) != nil || doc.Data.ReviewDigest != want || !doc.Data.ReplaceSource || doc.Data.TargetProjection != "1" || len(doc.Data.Changes) != 1 || doc.Data.Changes[0].Path != "é.env" || uploads != 0 {
				t.Fatalf("review: %v %s", err, out)
			}
			switch scenario {
			case "source drift":
				mustWrite(t, filepath.Join(dir, "é.env"), "edited")
			case "config drift":
				args[len(args)-1] = "db=" + previewOwnerID
			case "base drift":
				binding.SourceBase = workspaceSourceBase{}
				if err := writeAgentBinding(dir, binding); err != nil {
					t.Fatal(err)
				}
			case "target drift":
				version.Generation++
			case "unknown status":
				status = "unrecognized"
			}
			out, err = invokeFixture(t, append(args, "--review-digest", want, "-m", "Replace")...)
			success := scenario == "base" || scenario == "absent"
			wantUploads := 0
			if success || scenario == "unauthorized" || scenario == "redirect" {
				wantUploads = 1
			}
			if (err == nil) != success || uploads != wantUploads || !reflect.DeepEqual(before, admissionSnapshot(t, filepath.Dir(path))) {
				t.Fatalf("submission: uploads=%d err=%v %s", uploads, err, out)
			}
			saved, _, err := loadAgentBinding(dir)
			remote, _ := saved.remote("corp")
			state := remote.Targets[testBuildAgentID]
			if err != nil || saved.SourceBase != binding.SourceBase || success && (state.PendingBase != base || state.PendingTask != previewTaskID || state.SourceETag != "") || !success && state.PendingTask != "" {
				t.Fatalf("wrong source provenance: %+v %v", saved, err)
			}
		})
	}
}

func TestDeployUsesFrozenProjection(t *testing.T) {
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	mustWrite(t, filepath.Join(dir, ".airlockignore"), "private\n")
	mustWrite(t, filepath.Join(dir, "private"), "not uploaded")
	expected, err := sourcebundle.FreezeDeployment(dir)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
	uploads := 0
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
		case "GET " + prefix:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"production","name":"production"}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID)
		case "GET /api/v1/agent-sdk":
			if err := os.WriteFile(filepath.Join(dir, ".airlockignore"), nil, 0o644); err != nil {
				t.Error(err)
			}
			fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
		case "PUT " + prefix + "/source":
			uploads++
			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, expected.Archive()) {
				t.Error("upload did not use frozen projected bytes", err)
			}
			w.Header().Set(wire.SourceStateHeader, expected.Digest())
			w.Header().Set(wire.SourceTaskHeader, previewTaskID)
			w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
			w.Header().Set(wire.SourceGenerationHeader, "0")
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "deploy@example.test", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	binding := agentBinding{}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	out, err := invokeFixture(t, "deploy", dir, "-m", "Publish", "--json")
	if err != nil || uploads != 1 || decodeResult(t, out).Operation.UploadedSourceState != expected.Digest() {
		t.Fatalf("upload: %v %s", err, out)
	}
}
