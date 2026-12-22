package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk"
	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

const previewRuntimeID = "22222222-2222-2222-2222-222222222222"

func TestCandidateAcknowledgmentSyntax(t *testing.T) {
	id, fingerprint := "11111111-1111-4111-8111-111111111111", strings.Repeat("a", 64)
	header, err := candidateConfigHeader([]string{"connection:crm=" + id + "@" + fingerprint}, nil)
	if err != nil || !strings.Contains(header, `"resourceId":"`+id+`"`) || !strings.Contains(header, `"acknowledgedFingerprint":"`+fingerprint+`"`) {
		t.Fatal("candidate acknowledgment did not survive typed serialization", err)
	}
	for _, suffix := range []string{"@", "@short", "@" + strings.Repeat("A", 64)} {
		if _, err := candidateConfigHeader([]string{"crm=" + id + suffix}, nil); err == nil {
			t.Fatal("invalid acknowledgment accepted", suffix)
		}
	}
}

const previewOwnerID = "55555555-5555-5555-5555-555555555555"
const previewTaskID = "66666666-6666-6666-6666-666666666666"
const previewWorkspaceID = "77777777-7777-7777-7777-777777777777"
const previewName = "p-0123456789abcdef0123456789abcdef"

func TestPreviewUploadsCompleteCandidateAndScopesSource(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	mustWrite(t, filepath.Join(dir, "integration", "app_test.go"), "//go:build airlockintegration\n\npackage integration\n")
	mustWrite(t, filepath.Join(dir, "testdata", "items.json"), `[{"id":1}]`)
	mustWrite(t, filepath.Join(dir, "preview-fixtures.json"), `{"version":1,"fixtures":[]}`)
	var paths []string
	var archiveState string
	version := wire.SourceVersion{Revision: testSourceRevision, Generation: 7}
	appURL := "https://exact-preview.server-selected.example.test"
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/preview"
	concretePrefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Errorf("wrong credential")
		}
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
		case "/api/v1/agent-sdk":
			fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
		case prefix, concretePrefix:
			body, err := protoMarshal.Marshal(&airlockv1.GetDeploymentResponse{Deployment: &airlockv1.DeploymentInfo{
				Id: previewRuntimeID, AppId: testBuildAgentID, RuntimeAgentId: previewRuntimeID, Kind: "personal_preview", Name: previewName, OwnerUserId: previewOwnerID,
				Status: "active", Running: boolPointer(true), ImageRef: "candidate@sha256:123", SourceRevisionId: testSourceRevision,
				RouteBaseUrl: appURL, WorkspaceUrl: "https://dashboard.example.test/chat/" + previewWorkspaceID,
			}})
			if err != nil {
				t.Error(err)
			}
			_, _ = w.Write(body)
		case concretePrefix + "/source":
			if r.Method == http.MethodPut {
				if !strings.Contains(r.Header.Get(wire.CandidateConfigHeader), `"fixtureName":"canned-crm"`) {
					t.Error("fixture plan was not attached atomically to source PUT")
				}
				if r.Header.Get("If-Match") != "" {
					t.Errorf("preview inherited production ETag")
				}
				extracted := t.TempDir()
				var err error
				archiveState, err = sourcebundle.ExtractArchiveState(r.Body, extracted)
				if err != nil {
					t.Error(err)
				}
				for _, name := range []string{"go.mod", "integration/app_test.go", "testdata/items.json", "preview-fixtures.json"} {
					if _, err := os.Stat(filepath.Join(extracted, name)); err != nil {
						t.Errorf("missing candidate file %s: %v", name, err)
					}
				}
				if _, err := os.Stat(filepath.Join(extracted, agentBindingPath)); !os.IsNotExist(err) {
					t.Error("local state entered archive")
				}
			}
			w.Header().Set("ETag", quoteETag(version.ETag()))
			w.Header().Set(wire.SourceStateHeader, archiveState)
			w.Header().Set(wire.SourceProjectionHeader, "1")
			w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
			w.Header().Set(wire.SourceGenerationHeader, "7")
			if r.Method == http.MethodPut {
				w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 6}).ETag()))
				w.Header().Set(wire.SourceGenerationHeader, "6")
				w.Header().Set(wire.SourceTaskHeader, previewTaskID)
				w.WriteHeader(http.StatusAccepted)
			}
		case "/api/v1/tasks/" + previewTaskID:
			w.Header().Set("X-Airlock-Build-ID", testBuildID)
			fmt.Fprintf(w, `{"id":%q,"status":"succeeded","kind":"build"}`, previewTaskID)
		case concretePrefix + "/builds/" + testBuildID:
			fmt.Fprintf(w, `{"build":{"id":%q,"agentId":%q,"status":"complete"}}`, testBuildID, previewRuntimeID)
		default:
			t.Errorf("unexpected API %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "developer@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	binding := agentBinding{}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, SourceETag: "production-etag", Targets: map[string]targetSourceBinding{
		testBuildAgentID: {Name: "production", SourceETag: "production-target-etag", SourceState: "production-state"},
	}})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	out, err := captureCommandStdoutResult(t, func() error {
		return cmdPreview([]string{dir, "--wait", "--fixture", "crm=canned-crm", "-m", "Candidate"})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "App URL: "+appURL) || strings.Contains(out, "https://dashboard.example.test/chat/") {
		t.Fatalf("preview URL: %s", out)
	}
	updated, _, err := loadAgentBinding(dir)
	if err != nil {
		t.Fatal(err)
	}
	remote, _ := updated.remote("corp")
	preview := remote.Targets[previewRuntimeID]
	if updated.SourceBase != (workspaceSourceBase{Origin: server.URL, RuntimeID: previewRuntimeID, RevisionID: testSourceRevision}) {
		t.Fatalf("published source base = %+v", updated.SourceBase)
	}
	if preview.SourceETag != version.ETag() || preview.SourceState != archiveState || preview.PendingTask != "" || preview.OwnerUserID != previewOwnerID {
		t.Fatalf("preview source = %+v", preview)
	}
	if remote.Targets[testBuildAgentID].SourceState != "production-state" || remote.SourceETag != "production-etag" {
		t.Fatal("preview modified production state")
	}
	if !reflect.DeepEqual(paths[:3], []string{"GET /api/v1/agents/" + testBuildAgentID, "POST " + prefix, "GET /api/v1/agent-sdk"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func boolPointer(value bool) *bool { return &value }

func TestDelayedPublicationReceipt(t *testing.T) {
	for _, scenario := range []string{"status", "watch", "edited", "another base", "failed", "cancelled", "unknown", "another revision", "another generation", "another digest", "another task", "new receipt", "missing v1", "historical rebuild", "historical mismatch", "v1 rebuild", "missing receipt projection", "unknown admission", "unchanged"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
			mustWrite(t, filepath.Join(dir, ".airlockignore"), "private\n")
			mustWrite(t, filepath.Join(dir, "private"), "not part of the frozen publication")
			index := filepath.Join(dir, ".git", "index")
			mustWrite(t, index, "staged")
			prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
			before := wire.SourceVersion{Revision: previewWorkspaceID, Generation: 4}
			published := wire.SourceVersion{Revision: testSourceRevision, Generation: 5}
			historical := scenario == "historical rebuild" || scenario == "historical mismatch" || scenario == "missing receipt projection"
			prior := targetSourceBinding{Name: "production", SourceETag: before.ETag(), SourceState: "old"}
			if historical || scenario == "v1 rebuild" {
				digest, err := sourcebundle.DeploymentDigest(dir)
				if err != nil {
					t.Fatal(err)
				}
				prior.SourceState = digest
			}
			var uploaded string
			uploads := 0
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("missing selected credential")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v1/agents/" + testBuildAgentID:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"candidate"}}`, testBuildAgentID)
				case "GET /api/v1/agent-sdk":
					fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
				case "GET " + prefix:
					revision, task := published.Revision, previewTaskID
					if uploads == 0 || scenario == "another revision" {
						revision = before.Revision
					}
					if scenario == "another task" {
						task = previewOwnerID
					}
					fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"production","name":"production","status":"active","running":true,"imageRef":"image","sourceRevisionId":%q,"buildTaskId":%q}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID, revision, task)
				case "PUT " + prefix + "/source":
					uploads++
					var err error
					uploaded, err = sourcebundle.ExtractArchiveState(r.Body, t.TempDir())
					if err != nil {
						t.Error(err)
					}
					w.Header().Set(wire.SourceStateHeader, uploaded)
					w.Header().Set(wire.SourceRevisionHeader, published.Revision)
					w.Header().Set(wire.SourceGenerationHeader, "4")
					if scenario == "unknown admission" {
						w.WriteHeader(http.StatusCreated)
						return
					}
					if scenario == "unchanged" {
						w.Header().Set(wire.SourceRevisionHeader, before.Revision)
						w.Header().Set(wire.SourceProjectionHeader, "1")
						w.WriteHeader(http.StatusOK)
						return
					}
					if !historical && scenario != "missing v1" {
						w.Header().Set(wire.SourceProjectionHeader, "1")
					}
					w.Header().Set(wire.SourceTaskHeader, previewTaskID)
					w.WriteHeader(http.StatusAccepted)
				case "GET /api/v1/tasks/" + previewTaskID:
					status := "succeeded"
					if scenario == "failed" || scenario == "cancelled" || scenario == "unknown" {
						status = scenario
					}
					w.Header().Set("X-Airlock-Build-ID", testBuildID)
					fmt.Fprintf(w, `{"id":%q,"kind":"upgrade","status":%q}`, previewTaskID, status)
				case "GET " + prefix + "/builds/" + testBuildID:
					fmt.Fprintf(w, `{"build":{"id":%q,"agentId":%q,"status":"complete"}}`, testBuildID, testBuildAgentID)
				case "HEAD " + prefix + "/source":
					if scenario == "another revision" || scenario == "another task" {
						t.Error("queried unrelated target source")
					}
					if scenario == "new receipt" {
						latest, _, err := loadAgentBinding(dir)
						if err != nil {
							t.Error(err)
							return
						}
						newer := latest.Remotes["corp"].Targets[testBuildAgentID]
						newer.PendingTask = previewWorkspaceID
						latest.Remotes["corp"].Targets[testBuildAgentID] = newer
						if err := writeAgentBinding(dir, latest); err != nil {
							t.Error(err)
						}
					}
					version, digest := published, uploaded
					if scenario == "another generation" {
						version.Generation++
					}
					if scenario == "another digest" {
						digest = "sha256:different"
					}
					w.Header().Set("ETag", quoteETag(version.ETag()))
					w.Header().Set(wire.SourceRevisionHeader, version.Revision)
					w.Header().Set(wire.SourceGenerationHeader, fmt.Sprint(version.Generation))
					w.Header().Set(wire.SourceStateHeader, digest)
					if scenario != "missing v1" && (!historical || scenario == "historical mismatch") {
						w.Header().Set(wire.SourceProjectionHeader, "1")
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "developer@example.test", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			base := workspaceSourceBase{Origin: server.URL, RuntimeID: previewRuntimeID, RevisionID: previewOwnerID}
			other := targetSourceBinding{Name: previewName, PendingTask: previewOwnerID}
			binding := agentBinding{SourceBase: base}
			binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, Targets: map[string]targetSourceBinding{
				testBuildAgentID: prior,
				previewRuntimeID: other,
			}})
			if err := writeAgentBinding(dir, binding); err != nil {
				t.Fatal(err)
			}
			_, err := captureCommandStdoutResult(t, func() error {
				return deployToTarget(deployFlags{dir: dir, remote: "corp", target: "production", message: "Publish", timeout: time.Minute})
			})
			if (err != nil) != (scenario == "unknown admission") {
				t.Fatalf("admission: %v", err)
			}
			saved, _, err := loadAgentBinding(dir)
			if err != nil || saved.SourceBase != base {
				t.Fatalf("admission changed workspace base: %+v %v", saved, err)
			}
			receipt := saved.Remotes["corp"].Targets[testBuildAgentID]
			if scenario == "unknown admission" || scenario == "unchanged" {
				if scenario == "unchanged" && (receipt.SourceProjection != "1" || receipt.SourceState != uploaded) {
					t.Fatal("unchanged response lost the settled source projection")
				}
				if receipt.PendingTask != "" || uploads != 1 {
					t.Fatal("unexpected submission or receipt")
				}
				return
			}
			wantProjection := "1"
			if historical {
				wantProjection = historicalPendingProjection
			}
			if receipt.PendingTask != previewTaskID || receipt.PendingPublication != published.ETag() || receipt.PendingBase != base || receipt.PendingSourceState != uploaded || receipt.SourceETag != before.ETag() || receipt.PendingProjection != wantProjection {
				t.Fatalf("wrong pending receipt: %+v", receipt)
			}
			if scenario == "missing receipt projection" {
				receipt.PendingProjection = ""
				saved.Remotes["corp"].Targets[testBuildAgentID] = receipt
				if err := writeAgentBinding(dir, saved); err != nil {
					t.Fatal(err)
				}
			}
			mustWrite(t, index, "new staged work")
			if scenario == "edited" {
				mustWrite(t, filepath.Join(dir, "go.mod"), "module edited\n")
			}
			if scenario == "another base" {
				base.RevisionID = testBuildID
				saved.SourceBase = base
				if err := writeAgentBinding(dir, saved); err != nil {
					t.Fatal(err)
				}
			}
			_, err = captureCommandStdoutResult(t, func() error {
				if scenario == "watch" {
					return cmdDeploy([]string{"status", dir, "--target", "production", "--wait"})
				}
				return cmdTargetStatus([]string{"--dir", dir, "--target", "production", "--wait", "--timeout", "1s"})
			})
			adopt := scenario == "status" || scenario == "watch" || scenario == "historical rebuild" || scenario == "v1 rebuild"
			success := adopt || scenario == "edited" || scenario == "another base"
			if (err == nil) != success || uploads != 1 {
				t.Fatalf("observation: uploads=%d err=%v", uploads, err)
			}
			if adopt {
				base = workspaceSourceBase{Origin: server.URL, RuntimeID: testBuildAgentID, RevisionID: published.Revision}
			}
			after, _, err := loadAgentBinding(dir)
			if err != nil || after.SourceBase != base || after.Remotes["corp"].Targets[previewRuntimeID] != other {
				t.Fatalf("observation changed unrelated state: %+v %v", after, err)
			}
			if success {
				receipt.SourceETag, receipt.SourceState = published.ETag(), uploaded
				if !historical {
					receipt.SourceProjection = "1"
				}
			}
			if success || scenario == "failed" || scenario == "cancelled" {
				receipt.clearPending()
			}
			if scenario == "new receipt" {
				receipt.PendingTask = previewWorkspaceID
			}
			if got := after.Remotes["corp"].Targets[testBuildAgentID]; got != receipt {
				t.Fatalf("state = %+v, want %+v", got, receipt)
			}
			if data, err := os.ReadFile(index); err != nil || string(data) != "new staged work" {
				t.Fatal("index changed during observation")
			}
			if scenario == "edited" {
				if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err != nil || string(data) != "module edited\n" {
					t.Fatal("newer workspace edits were lost")
				}
			}
		})
	}
}

func TestHostedPreviewUsesAdmittedContextWithoutRemoteOrLogin(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", previewWorkspaceID)
	t.Setenv("AIRLOCK_DEVELOPER_SESSION_ID", previewWorkspaceID)
	t.Setenv("AIRLOCK_DEVELOPER_RUN_ID", previewTaskID)
	t.Setenv("AIRLOCK_APP_ID", testBuildAgentID)
	t.Setenv("AIRLOCK_AGENT_ID", previewRuntimeID)
	t.Setenv("AIRLOCK_DEPLOYMENT_TARGET", previewName)
	t.Setenv("AIRLOCK_TOKEN", testAccessToken)
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
	var paths []string
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Error("request did not use the admitted token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + prefix:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","name":%q,"ownerWorkspaceId":%q,"ownerUserId":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewName, previewWorkspaceID, previewOwnerID)
		case "GET /api/v1/agent-sdk":
			fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
		case "PUT " + prefix + "/source":
			if r.Header.Get("X-Airlock-Developer-Session") != previewWorkspaceID || r.Header.Get("X-Airlock-Developer-Run") != previewTaskID {
				t.Error("source upload did not carry the exact admitted session/run")
			}
			state, err := sourcebundle.ExtractArchiveState(r.Body, t.TempDir())
			if err != nil {
				t.Error(err)
				http.Error(w, "invalid source", http.StatusBadRequest)
				return
			}
			w.Header().Set(wire.SourceStateHeader, state)
			w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
			w.Header().Set(wire.SourceGenerationHeader, "1")
			w.Header().Set(wire.SourceTaskHeader, previewTaskID)
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected hosted API request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("AIRLOCK_API_URL", server.URL)
	if _, err := captureCommandStdoutResult(t, func() error {
		return cmdPreview([]string{dir, "-m", "Hosted preview"})
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"GET " + prefix, "GET /api/v1/agent-sdk", "PUT " + prefix + "/source", "GET " + prefix}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("hosted preview requests = %v, want %v", paths, want)
	}
}

func TestNeverRunLocalHost(t *testing.T) {
	if err := run([]string{"run", "--local"}); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("local run = %v", err)
	}
	if err := cmdPreview([]string{"--target", "production", "-m", "No fallback"}); err == nil {
		t.Fatal("preview accepted production selector")
	}
}

func TestDeployForcePreservesActualWorkspaceBase(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
	current := wire.SourceVersion{Revision: testSourceRevision, Generation: 9}
	base := workspaceSourceBase{RuntimeID: previewRuntimeID, RevisionID: previewWorkspaceID}
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/production"
	uploads := 0
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"provenance"}}`, testBuildAgentID)
		case "GET " + prefix:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"production","name":"production","sourceRevisionId":%q}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID, current.Revision)
		case "GET /api/v1/agent-sdk":
			fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
		case "HEAD " + prefix + "/source":
			w.Header().Set("ETag", quoteETag(current.ETag()))
			w.Header().Set(wire.SourceStateHeader, "sha256:current")
			w.Header().Set(wire.SourceRevisionHeader, current.Revision)
			w.Header().Set(wire.SourceGenerationHeader, "9")
		case "PUT " + prefix + "/source":
			uploads++
			if r.Header.Get("If-Match") != quoteETag(current.ETag()) || r.Header.Get(wire.SourceBaseRuntimeHeader) != base.RuntimeID || r.Header.Get(wire.SourceBaseRevisionHeader) != base.RevisionID {
				t.Errorf("force replaced true source base: %v", r.Header)
			}
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"reconcile with current source and retest"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "developer@example.test", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	base.Origin = server.URL
	binding := agentBinding{SourceBase: base}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	err := deployToTarget(deployFlags{dir: dir, remote: "corp", target: "production", force: true, message: "Publish local work", timeout: time.Minute})
	if err == nil || !strings.Contains(err.Error(), "reconcile") || uploads != 1 {
		t.Fatalf("stale force deployment: uploads=%d err=%v", uploads, err)
	}
	after, _, err := loadAgentBinding(dir)
	if err != nil || after.SourceBase != base {
		t.Fatalf("failed publication rebased source: %+v %v", after.SourceBase, err)
	}
}

func TestHostedPreviewLaunchSourceAdmissionBeforeStart(t *testing.T) {
	for _, tt := range []struct {
		name, status         string
		uploadStatus, starts int
		buildFails           bool
	}{
		{"stopped available", "stopped", http.StatusOK, 1, false},
		{"suspended available", "active", http.StatusOK, 1, false},
		{"stopped missing", "stopped", http.StatusAccepted, 1, false},
		{"pinned historical rebuild", "stopped", http.StatusAccepted, 1, false},
		{"pin mismatch", "stopped", 0, 0, false},
		{"stopped build failure", "stopped", http.StatusAccepted, 0, true},
		{"suspended missing", "active", http.StatusAccepted, 0, false},
		{"source conflict", "stopped", http.StatusPreconditionFailed, 0, false},
		{"daemon failure", "stopped", http.StatusInternalServerError, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status := tt.status
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", previewWorkspaceID)
			t.Setenv("AIRLOCK_DEVELOPER_SESSION_ID", previewWorkspaceID)
			t.Setenv("AIRLOCK_DEVELOPER_RUN_ID", previewTaskID)
			t.Setenv("AIRLOCK_APP_ID", testBuildAgentID)
			t.Setenv("AIRLOCK_AGENT_ID", previewRuntimeID)
			t.Setenv("AIRLOCK_DEPLOYMENT_TARGET", previewName)
			t.Setenv("AIRLOCK_TOKEN", testAccessToken)
			t.Setenv("AIRLOCK_WORKSPACE_COMMAND_TASK", previewTaskID)
			t.Setenv("AIRLOCK_WORKSPACE_COMMAND_OWNER", previewOwnerID)
			version := wire.SourceVersion{Revision: testSourceRevision, Generation: 7}
			t.Setenv("AIRLOCK_DEPLOYMENT_SOURCE_ETAG", version.ETag())
			if status == "active" {
				if err := os.Unsetenv("AIRLOCK_DEPLOYMENT_SOURCE_ETAG"); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "go.mod"), "module candidate\n")
			historical := tt.name == "pinned historical rebuild"
			baselineState := "observed-state"
			if historical {
				var err error
				baselineState, err = sourcebundle.DeploymentDigest(dir)
				if err != nil {
					t.Fatal(err)
				}
			}
			prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
			starts, uploads, observations := 0, 0, 0
			built := false
			var uploaded string
			server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
					t.Error("missing admitted credential")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET " + prefix:
					fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","name":%q,"ownerWorkspaceId":%q,"ownerUserId":%q,"imageRef":"image","sourceRevisionId":%q,"status":%q,"running":false}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewName, previewWorkspaceID, previewOwnerID, testSourceRevision, status)
				case "POST " + prefix + "/start":
					if uploads != 1 {
						t.Error("runtime start preceded source/image admission")
					}
					if tt.uploadStatus == http.StatusAccepted && !built {
						t.Error("start did not wait for the replacement build")
					}
					starts++
					w.WriteHeader(http.StatusNoContent)
				case "GET /api/v1/agent-sdk":
					fmt.Fprintf(w, `{"version":%q}`, agentsdk.Version)
				case "HEAD " + prefix + "/source":
					observations++
					w.Header().Set("ETag", quoteETag(version.ETag()))
					w.Header().Set(wire.SourceStateHeader, baselineState)
					w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
					w.Header().Set(wire.SourceGenerationHeader, "7")
					if tt.name == "pin mismatch" {
						w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 9}).ETag()))
						w.Header().Set(wire.SourceGenerationHeader, "9")
					}
					if built {
						w.Header().Set("ETag", quoteETag((wire.SourceVersion{Revision: testSourceRevision, Generation: 8}).ETag()))
						w.Header().Set(wire.SourceGenerationHeader, "8")
						w.Header().Set(wire.SourceStateHeader, uploaded)
						if !historical {
							w.Header().Set(wire.SourceProjectionHeader, "1")
						}
					}
				case "PUT " + prefix + "/source":
					uploads++
					if r.Header.Get("If-Match") != quoteETag(version.ETag()) {
						t.Errorf("source CAS = %q", r.Header.Get("If-Match"))
					}
					if r.Header.Get("X-Airlock-Workspace-Command") != previewTaskID || r.Header.Get("X-Airlock-Workspace-Owner") != previewOwnerID {
						t.Error("source upload lacks task fence")
					}
					state, err := sourcebundle.ExtractArchiveState(r.Body, t.TempDir())
					if err != nil {
						t.Error(err)
					}
					w.Header().Set(wire.SourceStateHeader, state)
					uploaded = state
					w.Header().Set(wire.SourceRevisionHeader, testSourceRevision)
					w.Header().Set(wire.SourceGenerationHeader, "7")
					if tt.uploadStatus == http.StatusAccepted {
						w.Header().Set(wire.SourceTaskHeader, previewTaskID)
					}
					w.WriteHeader(tt.uploadStatus)
				case "GET /api/v1/tasks/" + previewTaskID:
					if tt.buildFails {
						w.Header().Set("X-Airlock-Task-Error", "build failed")
						fmt.Fprintf(w, `{"id":%q,"status":"failed"}`, "task:"+previewTaskID)
					} else {
						built = true
						w.Header().Set("X-Airlock-Build-ID", previewTaskID)
						fmt.Fprintf(w, `{"id":%q,"status":"succeeded","kind":"upgrade"}`, "task:"+previewTaskID)
					}
				case "GET " + prefix + "/builds/" + previewTaskID:
					fmt.Fprintf(w, `{"build":{"id":%q,"agentId":%q,"status":"complete"}}`, previewTaskID, previewRuntimeID)
				default:
					t.Errorf("unexpected request/wait: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("AIRLOCK_API_URL", server.URL)
			if historical || tt.name == "pin mismatch" {
				binding := agentBinding{}
				binding.putRemote("hosted", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, Targets: map[string]targetSourceBinding{
					previewRuntimeID: {Name: previewName, OwnerUserID: previewOwnerID, SourceETag: (wire.SourceVersion{Revision: testSourceRevision, Generation: 6}).ETag(), SourceState: "stale", SourceProjection: "1"},
				}})
				if err := writeAgentBinding(dir, binding); err != nil {
					t.Fatal(err)
				}
			}
			_, err := captureCommandStdoutResult(t, func() error { return cmdPreview([]string{dir, "-m", "Launch", "--launch"}) })
			if tt.name == "pin mismatch" {
				if err == nil || !strings.Contains(err.Error(), "pinned") || observations != 1 || uploads != 0 || starts != 0 {
					t.Fatalf("moved pin: observations=%d uploads=%d starts=%d err=%v", observations, uploads, starts, err)
				}
				return
			}
			if (err != nil) != (tt.uploadStatus >= 400 || tt.buildFails) {
				t.Fatalf("launch error = %v", err)
			}
			if starts != tt.starts || uploads != 1 {
				t.Fatalf("start=%d upload=%d", starts, uploads)
			}
			if tt.uploadStatus == http.StatusAccepted && status == "active" {
				binding, _, err := loadAgentBinding(dir)
				if err != nil {
					t.Fatal(err)
				}
				remote, ok := binding.remote(binding.DefaultRemote)
				if !ok || remote.Targets[previewRuntimeID].PendingTask != previewTaskID {
					t.Fatalf("missing durable build handle: %+v", binding)
				}
			}
			if historical {
				binding, _, err := loadAgentBinding(dir)
				state := binding.Remotes["hosted"].Targets[previewRuntimeID]
				if err != nil || state.PendingTask != "" || state.SourceState != baselineState || state.SourceProjection != "" || state.SourceETag != (wire.SourceVersion{Revision: testSourceRevision, Generation: 8}).ETag() || binding.SourceBase.RevisionID != testSourceRevision {
					t.Fatalf("historical rebuild did not settle: %+v %v", binding, err)
				}
			}
			wantObservations := 1
			if built {
				wantObservations++
			}
			if observations != wantObservations {
				t.Fatalf("unexpected source observation count %d", observations)
			}
		})
	}
}

func TestLocalTestsRejectSimulatorImportsBeforeAnyInfrastructure(t *testing.T) {
	for _, imported := range []string{"github.com/airlockrun/agentsdk/agenttest", "github.com/airlockrun/agentsdk/localruntime", "github.com/testcontainers/testcontainers-go"} {
		t.Run(imported, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "domain_test.go"), "package domain\nimport _ "+strconvQuote(imported)+"\n")
			if err := cmdTest([]string{dir}); err == nil || !strings.Contains(err.Error(), imported) {
				t.Fatalf("error = %v", err)
			}
		})
	}
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "remote_test.go"), "//go:build airlockintegration\n\npackage integration\nimport _ \"github.com/airlockrun/agentsdk/agenttest\"\n")
	if err := validateUnitTestImports(dir); err != nil {
		t.Fatal(err)
	}
}

func TestUnitCommandRunsWithNoDatabaseOrDocker(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("DOCKER_HOST", "unix:///nonexistent")
	t.Setenv("TEST_DB_URL", "")
	t.Setenv("AIRLOCK_API_URL", "")
	t.Setenv("AIRLOCK_AGENT_TOKEN", "")
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module deterministic-fixture\n\ngo 1.26\n")
	mustWrite(t, filepath.Join(dir, "domain_test.go"), `package domain
import("os"; "testing")
func TestNoInfrastructureInjected(t *testing.T) {
 if os.Getenv("TEST_DB_URL") != "" || os.Getenv("AIRLOCK_AGENT_TOKEN") != "" || os.Getenv("AIRLOCK_API_URL") != "" { t.Fatal("host infrastructure entered local tests") }
}
`)
	if _, err := captureCommandStdoutResult(t, func() error { return cmdTest([]string{dir}) }); err != nil {
		t.Fatal(err)
	}
}

func strconvQuote(value string) string { return fmt.Sprintf("%q", value) }

func TestDirectResourcesDoNotRequireAnApp(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/resources" || r.Method != "GET" {
			t.Errorf("unexpected path %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"resources":[]}`)
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "user@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := captureCommandStdoutResult(t, func() error { return cmdResources([]string{"list", "--url", server.URL, "--dir", t.TempDir()}) }); err != nil {
		t.Fatal(err)
	}
	if err := cmdResources([]string{"list", "--target", "production"}); err == nil {
		t.Fatal("direct resource operation accepted app target")
	}
}

func TestBindingStateSeparatesRemoteAndPreviewOwner(t *testing.T) {
	binding := agentBinding{DefaultRemote: "corp-a", Remotes: map[string]agentRemoteBinding{
		"corp-a": {AirlockURL: "https://a.example", AgentID: testBuildAgentID, Targets: map[string]targetSourceBinding{
			previewRuntimeID: {Name: "preview-a", OwnerUserID: previewOwnerID, SourceETag: "etag-a"},
			previewTaskID:    {Name: "preview-b", OwnerUserID: testSourceRevision, SourceETag: "etag-b"},
		}},
		"corp-b": {AirlockURL: "https://b.example", AgentID: testBuildAgentID, Targets: map[string]targetSourceBinding{
			previewRuntimeID: {Name: "preview-a", OwnerUserID: previewOwnerID, SourceETag: "etag-other-instance"},
		}},
	}}
	dir := t.TempDir()
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	actual, _, err := loadAgentBinding(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, binding) {
		t.Fatalf("roundtrip = %#v, want %#v", actual, binding)
	}
}

func TestFixtureBindingIsRevisionScopedAndServerStored(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	concretePrefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewName
	var puts int
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"app"}}`, testBuildAgentID)
		case "/api/v1/agents/" + testBuildAgentID + "/deployments/" + previewRuntimeID:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","ownerUserId":%q,"ownerWorkspaceId":%q,"name":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewOwnerID, previewWorkspaceID, previewName)
		case concretePrefix + "/bindings/connection/crm":
			puts++
			if r.Method != http.MethodPut {
				t.Errorf("method %s", r.Method)
			}
			raw, _ := io.ReadAll(r.Body)
			var request airlockv1.SetTargetBindingRequest
			if err := protoUnmarshal.Unmarshal(raw, &request); err != nil {
				t.Error(err)
			}
			if request.FixtureName != "canned-crm" || request.SourceRevisionId != testSourceRevision || request.ResourceId != "" {
				t.Errorf("fixture = %v", &request)
			}
			fmt.Fprintf(w, `{"runtimeAgentId":%q,"configRevision":"2","bindings":[]}`, previewRuntimeID)
		case concretePrefix + "/bindings":
			fmt.Fprintf(w, `{"runtimeAgentId":%q,"bindings":[{"type":"connection","slug":"crm","selection":"unbound"}]}`, previewRuntimeID)
		default:
			t.Errorf("unexpected API %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "developer@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	binding := agentBinding{}
	binding.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, Previews: map[string]previewReference{testBuildAgentID: {DeploymentID: previewRuntimeID, Name: previewName}}})
	if err := writeAgentBinding(dir, binding); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, agentBindingPath))
	if _, err := captureCommandStdoutResult(t, func() error {
		return cmdResources([]string{"fixture", "preview/crm", "--fixture", "canned-crm", "--revision", testSourceRevision, "--dir", dir})
	}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, agentBindingPath))
	if puts != 1 || string(before) != string(after) {
		t.Fatal("fixture selection wrote a local binding or missed server PUT")
	}
}

func TestPreviewCandidateConfigurationUsesPendingRevision(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	t.Setenv("AIRLOCK_INTEGRATION_TOKEN", "")
	var methods []string
	prefix := "/api/v1/agents/" + testBuildAgentID + "/deployments/"
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Error("unexpected credentials")
		}
		switch r.URL.Path {
		case "/api/v1/agents/" + testBuildAgentID:
			fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"app"}}`, testBuildAgentID)
		case prefix + previewRuntimeID:
			fmt.Fprintf(w, `{"deployment":{"id":%q,"runtimeAgentId":%q,"appId":%q,"kind":"personal_preview","name":%q,"ownerWorkspaceId":%q}}`, previewRuntimeID, previewRuntimeID, testBuildAgentID, previewName, previewWorkspaceID)
		case prefix + previewName + "/candidates/" + testSourceRevision + "/configuration":
			methods = append(methods, r.Method)
			if r.Method == http.MethodPut {
				raw, _ := io.ReadAll(r.Body)
				var input airlockv1.SetCandidateConfigurationRequest
				if err := protoUnmarshal.Unmarshal(raw, &input); err != nil {
					t.Error(err)
				}
				if len(input.Selections) != 1 || input.Selections[0].FixtureName != "canned-crm" || input.Selections[0].Slug != "crm" || input.Selections[0].Type != "connection" {
					t.Errorf("wrong candidate plan: %v", &input)
				}
			}
			fmt.Fprintf(w, `{"sourceRevisionId":%q,"configRevision":"2"}`, testSourceRevision)
		default:
			t.Errorf("unexpected API %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if err := saveLoginCredentials(server.URL, "user@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	b := agentBinding{}
	b.putRemote("corp", agentRemoteBinding{AirlockURL: server.URL, AgentID: testBuildAgentID, Previews: map[string]previewReference{testBuildAgentID: {DeploymentID: previewRuntimeID, Name: previewName}}})
	if err := writeAgentBinding(dir, b); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, agentBindingPath))
	for _, extra := range [][]string{nil, {"--fixture", "crm=canned-crm"}} {
		args := append([]string{"configuration", testSourceRevision, "--dir", dir}, extra...)
		if _, err := captureCommandStdoutResult(t, func() error { return cmdPreview(args) }); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := os.ReadFile(filepath.Join(dir, agentBindingPath))
	if !reflect.DeepEqual(methods, []string{"GET", "PUT"}) || string(before) != string(after) {
		t.Fatal("candidate continuation mutated local state or used wrong methods")
	}
}
