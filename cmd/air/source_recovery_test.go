package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	launcherprotocol "github.com/airlockrun/agentsdk/internal/launcher"
	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
	"github.com/google/uuid"
)

func TestOrdinaryPullRecovery(t *testing.T) {
	const app = "11111111-1111-4111-8111-111111111111"
	for _, phase := range []string{"preparing", "staged", "applying", "binding published"} {
		t.Run(phase, func(t *testing.T) {
			config, root, incoming := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Setenv("APPDATA", config)
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("pull recovery contacted the server", r.Method, r.URL.Path)
				http.Error(w, "unexpected request", http.StatusForbidden)
			}))
			defer server.Close()
			mustWrite(t, filepath.Join(config, "profile"), "unchanged")
			profile := sourceRecoveryTreeState(t, config)
			for _, dir := range []string{root, incoming} {
				mustWrite(t, filepath.Join(dir, ".airlockignore"), "private/\n")
			}
			mustWrite(t, filepath.Join(root, "private/key"), "private bytes")
			mustWrite(t, filepath.Join(root, "value"), "old")
			mustWrite(t, filepath.Join(incoming, "value"), "new")
			before, err := sourcebundle.DeploymentDigest(root)
			if err != nil {
				t.Fatal(err)
			}
			after, err := sourcebundle.DeploymentDigest(incoming)
			if err != nil {
				t.Fatal(err)
			}
			binding := agentBinding{}
			binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL, AgentID: app, Slug: "pull"})
			if err := writeAgentBinding(root, binding); err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(filepath.Join(root, agentBindingPath))
			if err != nil {
				t.Fatal(err)
			}
			binding.SourceBase = workspaceSourceBase{Origin: server.URL, RuntimeID: app, RevisionID: testSourceRevision}
			remote, _ := binding.remote(defaultRemoteName)
			remote.Targets = map[string]targetSourceBinding{app: {
				Name: "production", SourceProjection: "1", SourceState: after,
				SourceETag: (wire.SourceVersion{Revision: testSourceRevision, Generation: 7}).ETag(),
			}}
			binding.putRemote(defaultRemoteName, remote)
			final, err := encodeSourceBinding(binding)
			if err != nil {
				t.Fatal(err)
			}
			s, err := sourcebundle.OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.StagePull(incoming, sourcebundle.SyncState{State: before, ProjectionVersion: 1}, sourcebundle.SyncState{State: after, ProjectionVersion: 1}, final); err != nil {
				t.Fatal(err)
			}
			descriptor, err := s.ValidateRecoveryExecutable()
			if err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "preparing":
				s.Journal.State = "preparing"
				s.Journal.Paths = nil
			case "applying":
				s.Journal.State = "applying"
				key := sha256.Sum256([]byte("value"))
				if err := os.Mkdir(filepath.Join(s.Area, "backup"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(root, "value"), filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))); err != nil {
					t.Fatal(err)
				}
			case "binding published":
				if err := s.Apply(); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(root, agentBindingPath), string(final))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			writeJournal := func(j sourcebundle.SyncJournal) {
				t.Helper()
				raw, err := json.Marshal(j)
				if err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(s.Area, "journal.json"), string(raw))
			}
			writeJournal(s.Journal)
			args := []string{root, s.Journal.ID, descriptor.SHA256}
			mustRefuse := func(args []string) {
				t.Helper()
				saved := sourceRecoveryTreeState(t, root)
				if err := cmdSourceRecovery(args); err == nil {
					t.Fatal("invalid recovery accepted")
				}
				if !maps.Equal(saved, sourceRecoveryTreeState(t, root)) {
					t.Fatal("rejected recovery changed workspace or receipt")
				}
			}
			if writer, err := lockSourceWriter(root); err == nil {
				writer.Close()
				t.Fatal("ordinary writer bypassed recovery")
			}
			mustRefuse(append(args, "--resolve"))
			if phase == "preparing" {
				mustRefuse(args)
				if err := cmdSourceRecovery(append(args, "--restart")); err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "old" {
					t.Fatal("retirement applied the pull", err)
				}
			} else {
				if phase == "staged" {
					mustRefuse([]string{root, uuid.NewString(), descriptor.SHA256})
					damaged := s.Journal
					damaged.NewBinding = []byte("different origin and revision")
					writeJournal(damaged)
					mustRefuse(args)
					damaged = s.Journal
					damaged.Paths = nil
					writeJournal(damaged)
					mustRefuse(args)
					writeJournal(s.Journal)
					mustWrite(t, filepath.Join(root, "value"), "late edit")
					mustRefuse(args)
					mustWrite(t, filepath.Join(root, "value"), "old")
				}
				if phase == "applying" {
					mustRefuse(append(args, "--restart"))
					mustWrite(t, filepath.Join(root, agentBindingPath), "different binding")
					mustRefuse(args)
					if runtime.GOOS != "windows" {
						name := filepath.Join(root, agentBindingPath)
						if err := os.Remove(name); err != nil {
							t.Fatal(err)
						}
						mustWrite(t, filepath.Join(filepath.Dir(name), "alias"), string(original))
						if err := os.Symlink("alias", name); err != nil {
							t.Fatal(err)
						}
						mustRefuse(args)
						if err := os.Remove(name); err != nil {
							t.Fatal(err)
						}
					}
					mustWrite(t, filepath.Join(root, agentBindingPath), string(original))
					mustWrite(t, filepath.Join(root, "value"), "late file")
					mustRefuse(args)
					if err := os.Remove(filepath.Join(root, "value")); err != nil {
						t.Fatal(err)
					}
				}
				mustWrite(t, filepath.Join(incoming, "value"), "changed after staging")
				if err := cmdSourceRecovery(args); err != nil {
					t.Fatal(err)
				}
				if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "new" {
					t.Fatal("recovery did not install the staged result", err)
				}
				if data, err := os.ReadFile(filepath.Join(root, agentBindingPath)); err != nil || string(data) != string(final) {
					t.Fatal("recovery changed the final binding", err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(data) != "private bytes" {
				t.Fatal("recovery changed private bytes", err)
			}
			if !maps.Equal(profile, sourceRecoveryTreeState(t, config)) {
				t.Fatal("local recovery changed the profile")
			}
			if err := checkSourceRecovery(root); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoveryApplyLockHandoff(t *testing.T) {
	if os.Getenv("AIRLOCK_TEST_RECOVERY_CHILD") == "1" {
		err := cmdSourceRecovery([]string{os.Getenv("AIRLOCK_TEST_ROOT"), os.Getenv("AIRLOCK_TEST_OPERATION"), os.Getenv("AIRLOCK_TEST_DIGEST")})
		if err == nil {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stderr, err)
		return
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unpause := func() { releaseOnce.Do(func() { close(release) }) }
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		http.Error(w, "paused target lookup ended", http.StatusInternalServerError)
	}))
	defer server.Close()
	defer unpause()
	if err := saveLoginCredentials(server.URL, "sync@example.com", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	const app = "11111111-1111-4111-8111-111111111111"
	binding := agentBinding{}
	binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL, AgentID: app, Slug: "sync"})
	if err := writeAgentBinding(root, binding); err != nil {
		t.Fatal(err)
	}
	image, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s, err := sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RetainExecutable(image); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	request, err := json.Marshal(sourceSyncRequest{RemoteName: defaultRemoteName, AppID: app, Target: "production", Origin: server.URL, RuntimeID: app, Path: "/api/v1/agents/" + app + "/deployments/production/source/reconciliations/" + id, Metadata: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(id, request); err != nil {
		t.Fatal(err)
	}
	descriptor, err := s.ValidateRecoveryExecutable()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(image, "-test.run=^TestRecoveryApplyLockHandoff$")
	command.Env = append(os.Environ(), "AIR_AUTH_HELPER=1", "AIR_AUTH_HELPER_PROFILE="+cliTestProfile, "AIRLOCK_TEST_RECOVERY_CHILD=1", "AIRLOCK_TEST_ROOT="+root, "AIRLOCK_TEST_OPERATION="+id, "AIRLOCK_TEST_DIGEST="+descriptor.SHA256)
	done := make(chan error, 1)
	go func() {
		output, err := command.CombinedOutput()
		done <- fmt.Errorf("child exit %v: %s", err, output)
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("child exited before target-resolution barrier: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("child did not reach target-resolution barrier")
	}
	// This is precisely the interval between image/UUID verification and the
	// apply section's target resolution. A concurrent restart cannot get in.
	if successor, err := sourcebundle.OpenSourceSync(root); err == nil {
		successor.Close()
		t.Fatal("restart acquired the verified recovery child's apply lock")
	}
	unpause()
	select {
	case err := <-done:
		if !strings.Contains(err.Error(), "paused target lookup ended") {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("paused child did not finish")
	}
	s, err = sourcebundle.OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Journal.ID != id {
		t.Fatal("dispatched operation identity changed")
	}
}

func TestRecoveryActualLauncherWithoutUsableGoMod(t *testing.T) {
	bin := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	cli, launcher := filepath.Join(bin, "air"+suffix), filepath.Join(bin, "airlock"+suffix)
	for output, source := range map[string]string{cli: ".", launcher: "../airlock"} {
		command := exec.Command("go", "build", "-o", output, source)
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("build: %v %s", err, out)
		}
	}
	for _, state := range []string{"absent", "malformed"} {
		t.Run(state, func(t *testing.T) {
			config := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", config)
			if runtime.GOOS == "windows" {
				t.Setenv("APPDATA", config)
			}
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
			parent := t.TempDir()
			mustWrite(t, filepath.Join(parent, "go.mod"), "module enclosing\n\ntool github.com/airlockrun/agentsdk/cmd/air\n")
			root := filepath.Join(parent, "workspace")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			originalModule := "module original\n"
			if state == "malformed" {
				originalModule = "not a valid Go module {\n"
			}
			mustWrite(t, filepath.Join(root, "go.mod"), originalModule)
			mustWrite(t, filepath.Join(root, "value"), "original")
			merged := t.TempDir()
			if state == "malformed" {
				mustWrite(t, filepath.Join(merged, "go.mod"), "not a valid Go module {\n")
			}
			mustWrite(t, filepath.Join(merged, "value"), "merged")
			remoteState, err := sourcebundle.Digest(merged)
			if err != nil {
				t.Fatal(err)
			}
			const app = "11111111-1111-4111-8111-111111111111"
			upstream := sourceServer(t, app, "recovery", merged, remoteState)
			defer upstream.Close()
			var upgraded atomic.Bool
			var upgradeProbes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if upgraded.Load() && r.URL.Path == launcherprotocol.MetadataPath {
					upgradeProbes.Add(1)
					fmt.Fprint(w, `{"minimumLauncherVersion":"v99.0.0"}`)
					return
				}
				upstream.Config.Handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			if err := saveLoginCredentials(server.URL, "recovery@example.com", testAccessToken, ""); err != nil {
				t.Fatal(err)
			}
			binding := agentBinding{SourceBase: workspaceSourceBase{Origin: server.URL, RuntimeID: app, RevisionID: testSourceRevision}}
			binding.putRemote(defaultRemoteName, agentRemoteBinding{AirlockURL: server.URL, AgentID: app, Slug: "recovery"})
			if err := writeAgentBinding(root, binding); err != nil {
				t.Fatal(err)
			}
			selected, err := resolveDeployment(t.Context(), targetFlags{dir: root, target: "production"}, false)
			if err != nil {
				t.Fatal(err)
			}
			sync, err := sourcebundle.OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := sync.RetainExecutable(cli); err != nil {
				t.Fatal(err)
			}
			input, err := sourcebundle.Digest(root)
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			etag := (wire.SourceVersion{Revision: testSourceRevision, Generation: 1}).ETag()
			request := &airlockv1.SourceReconciliationRequest{OperationId: id, InputSourceState: input, BaseRuntimeId: app, BaseRevisionId: testSourceRevision, ExpectedTargetEtag: etag}
			raw, err := sourceSyncRequestBytes(selected, request)
			if err != nil {
				t.Fatal(err)
			}
			if err := sync.Begin(id, raw); err != nil {
				t.Fatal(err)
			}
			info := &airlockv1.SourceReconciliationInfo{OperationId: id, RuntimeId: app, InputSourceState: input, TaskStatus: "succeeded", Outcome: "clean", TargetEtag: etag, ResultRevisionId: uuid.NewString(), ResultSourceState: remoteState}
			response, err := protoMarshal.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			if err := sync.SaveResponse(response); err != nil {
				t.Fatal(err)
			}
			if err := sync.StageResult(merged, remoteState); err != nil {
				t.Fatal(err)
			}
			// Crash in the application phase with no usable module. The durable
			// original remains in input; the retained result stays untouched.
			sync.Journal.State = "applying"
			if state == "absent" {
				if err := os.Remove(filepath.Join(root, "go.mod")); err != nil {
					t.Fatal(err)
				}
				for _, path := range sync.Journal.Paths {
					if path.Path == "go.mod" {
						// Deletion is already applied; preserve the real original backup.
						key := sha256.Sum256([]byte(path.Path))
						backup := filepath.Join(sync.Area, "backup", hex.EncodeToString(key[:]))
						mustWrite(t, backup, "module original\n")
					}
				}
			}
			journal, err := json.Marshal(sync.Journal)
			if err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(sync.Area, "journal.json"), string(journal))
			if err := sync.Close(); err != nil {
				t.Fatal(err)
			}
			invoke := func(args ...string) ([]byte, error) {
				command := exec.Command(launcher, args...)
				command.Dir = root
				// Any Go fallback or version download is unavailable.
				command.Env = append(os.Environ(), "PATH="+bin, "GOWORK=off")
				return command.CombinedOutput()
			}
			upgraded.Store(true)
			if out, err := invoke("status"); err == nil || !strings.Contains(string(out), "recover") {
				t.Fatalf("ordinary command bypassed recovery: %v %s", err, out)
			}
			if out, err := invoke("recover", "--status"); err != nil {
				t.Fatalf("read-only recovery status: %v %s", err, out)
			}
			retainedPath := filepath.Join(root, ".airlock/local/source-sync/recovery-cli"+suffix)
			retainedBytes, readErr := os.ReadFile(retainedPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err := os.WriteFile(retainedPath, []byte("unrecognized executable bytes"), 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := invoke("recover"); err == nil || !strings.Contains(string(out), "integrity") {
				t.Fatalf("tampered executable was dispatched: %v %s", err, out)
			}
			if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "original" {
				t.Fatal("integrity failure changed user source", err)
			}
			// Restore the controlled fixture image, not a production repair path.
			if err := os.WriteFile(retainedPath, retainedBytes, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := invoke("recover"); err != nil {
				t.Fatalf("explicit recovery: %v %s", err, out)
			}
			if upgradeProbes.Load() != 0 {
				t.Fatal("retained exact recovery queried the upgraded server's launcher floor")
			}
			if data, err := os.ReadFile(filepath.Join(root, "value")); err != nil || string(data) != "merged" {
				t.Fatal("recovery lost result", err)
			}
			for _, name := range []string{"journal.json", "executable.json", "recovery-cli" + suffix} {
				if _, err := os.Stat(filepath.Join(root, ".airlock/local/source-sync", name)); !os.IsNotExist(err) {
					t.Fatal("completed recovery retained active executable/receipt", name, err)
				}
			}
			if out, err := invoke("status"); err == nil || !strings.Contains(string(out), "go.mod") {
				t.Fatalf("ordinary missing/broken module diagnostic: %v %s", err, out)
			}
		})
	}
}
