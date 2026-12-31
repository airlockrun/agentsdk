package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/airlockrun/agentsdk"
	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/internal/launcher"
)

// Existing command fixtures model a server without a launcher version floor.
// Compatibility-policy tests use httptest directly and declare their metadata.
func newCLITestServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == launcher.MetadataPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
			return
		}
		handler.ServeHTTP(w, r)
	}))
}

func installTestLauncher(t *testing.T, keepPath bool) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	dir := t.TempDir()
	image := filepath.Join(dir, "airlock")
	if runtime.GOOS == "windows" {
		image += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", image, "../airlock")
	cmd.Dir = filepath.Dir(file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build real launcher: %v: %s", err, out)
	}
	path := dir
	if keepPath {
		path += string(os.PathListSeparator) + os.Getenv("PATH")
	}
	t.Setenv("PATH", path)
	t.Setenv(launcher.InvokingExecutableEnv, "")
	return image
}

func TestLauncherServerPolicyAndNoEffects(t *testing.T) {
	for _, metadata := range []string{`{}`, `{"minimumLauncherVersion":"v0.15.0"}`, `{"minimumLauncherVersion":""}`, `{"minimumLauncherVersion":"bad"}`, `{"minimumLauncherVersion":null}`} {
		t.Run(metadata, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			var mutations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == launcher.MetadataPath {
					fmt.Fprint(w, metadata)
					return
				}
				mutations.Add(1)
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()
			ctx := t.Context()
			err := doProto(ctx, server.URL, "POST", "/auth/device/begin", "", nil, nil)
			absent := metadata == `{}`
			if (err == nil) != absent || mutations.Load() != map[bool]int32{true: 1, false: 0}[absent] {
				t.Fatalf("err=%v mutations=%d", err, mutations.Load())
			}
			if !absent {
				if err := saveLoginCredentials(server.URL, "fixture@example.com", "stale", "fixture-refresh"); err != nil {
					t.Fatal(err)
				}
				credentialFile, err := credentialsPath()
				if err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadFile(credentialFile)
				if err != nil {
					t.Fatal(err)
				}
				root := filepath.Join(t.TempDir(), "new")
				err = runInit([]string{root, "--url", server.URL}, func(string) error { t.Fatal("tidy before admission"); return nil })
				if err == nil {
					t.Fatal("init admitted")
				}
				if _, err := os.Stat(root); !os.IsNotExist(err) {
					t.Fatalf("init created destination: %v", err)
				}
				if _, err := accessTokenForURLAfterRejection(ctx, server.URL, "stale"); err == nil {
					t.Fatal("refresh admitted")
				}
				if err := cmdLogout([]string{server.URL}); err == nil {
					t.Fatal("logout admitted")
				}
				if mutations.Load() != 0 {
					t.Fatal("auth mutation before launcher admission")
				}
				after, err := os.ReadFile(credentialFile)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("launcher refusal changed saved credentials", err)
				}
			}
		})
	}
}

const futureLauncherMinimum = "v0.20.0"

func TestLauncherObservationMultipleServersAndRecovery(t *testing.T) {
	image := installTestLauncher(t, false)
	for _, minimum := range []string{"v0.14.0", "v0.15.0", "v" + agentsdk.Version, futureLauncherMinimum} {
		t.Run(minimum, func(t *testing.T) {
			var reports, effects atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == launcher.MetadataPath {
					if r.Header.Get(launcher.VersionHeader) == "v"+agentsdk.Version {
						reports.Add(1)
					}
					fmt.Fprintf(w, `{"minimumLauncherVersion":%q}`, minimum)
					return
				}
				if r.Header.Get(launcher.VersionHeader) != "v"+agentsdk.Version {
					t.Error("operation did not report installed version")
				}
				effects.Add(1)
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()
			err := doJSON(t.Context(), server.URL, "POST", "/effect", "", nil, nil)
			if minimum == futureLauncherMinimum {
				if err == nil || effects.Load() != 0 {
					t.Fatalf("err=%v effects=%d", err, effects.Load())
				}
			} else if err != nil || effects.Load() != 1 || reports.Load() == 0 {
				t.Fatalf("err=%v effects=%d reports=%d", err, effects.Load(), reports.Load())
			}
		})
	}
	if _, err := launcher.Observe(t.Context(), nil, true, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv(launcher.InvokingExecutableEnv, filepath.Join(t.TempDir(), "missing"))
	minimum := "v0.15.0"
	if _, err := launcher.Observe(t.Context(), &minimum, false, os.Getenv(launcher.InvokingExecutableEnv)); err == nil || !strings.Contains(err.Error(), "invoking launcher") {
		t.Fatalf("invoking image not checked: %v", err)
	}
	t.Setenv(launcher.InvokingExecutableEnv, image)
	if _, err := launcher.Observe(t.Context(), &minimum, false, os.Getenv(launcher.InvokingExecutableEnv)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	root := t.TempDir()
	if err := cmdPullCLI([]string{root, "--merge"}); err == nil {
		t.Fatal("merge admitted without recovery launcher")
	}
	if _, err := os.Stat(filepath.Join(root, ".airlock")); !os.IsNotExist(err) {
		t.Fatalf("merge mutated workspace: %v", err)
	}
}

func TestRetainedRecoveryCompatibilityExemption(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == launcher.MetadataPath {
			t.Error("retained recovery queried current minimum")
			http.Error(w, "upgrade", 500)
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	ctx := context.WithValue(t.Context(), retainedRecoveryContextKey{}, true)
	if err := doProto(ctx, server.URL, "GET", "/retained-operation", "", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestActualGoToolAndLauncherAdmission(t *testing.T) {
	goImage, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	launcherImage := installTestLauncher(t, true)
	_, file, _, _ := runtime.Caller(0)
	moduleDir := filepath.Dir(filepath.Dir(filepath.Dir(file)))
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "go.mod"), []byte("module launcher-process-fixture\n\ngo 1.26.12\n\nrequire github.com/airlockrun/agentsdk v0.14.0\n\ntool github.com/airlockrun/agentsdk/cmd/air\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise this SDK source with its published dependency requirements, without
	// depending on companion repository checkouts.
	work := fmt.Sprintf("go 1.26.12\n\nuse (\n %q\n %q\n)\n", workspace, moduleDir)
	workPath := filepath.Join(workspace, "go.work")
	if err := os.WriteFile(workPath, []byte(work), 0600); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"go tool", "launcher"} {
		for _, minimum := range []string{"", "v0.15.0", "v" + agentsdk.Version, futureLauncherMinimum} {
			t.Run(entry+"/"+minimum, func(t *testing.T) {
				var effects, reports atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == launcher.MetadataPath {
						if r.Header.Get(launcher.VersionHeader) == "v"+agentsdk.Version {
							reports.Add(1)
						}
						if minimum == "" {
							fmt.Fprint(w, `{}`)
						} else {
							fmt.Fprintf(w, `{"minimumLauncherVersion":%q}`, minimum)
						}
						return
					}
					if r.URL.Path != "/auth/device/begin" {
						t.Errorf("unexpected operation %s", r.URL.Path)
					}
					effects.Add(1)
					fmt.Fprint(w, `{"deviceCode":"fixture-device","userCode":"fixture-code","verificationUrl":"https://example.com/verify","expiresInSeconds":300}`)
				}))
				defer server.Close()
				var cmd *exec.Cmd
				if entry == "go tool" {
					cmd = exec.Command(goImage, "tool", "air", "login", server.URL, "--no-wait")
				} else {
					cmd = exec.Command(launcherImage, "login", server.URL, "--no-wait")
				}
				cmd.Dir = workspace
				config := t.TempDir()
				cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "APPDATA="+config, "GOWORK="+workPath)
				out, err := cmd.CombinedOutput()
				if minimum == futureLauncherMinimum {
					if err == nil || effects.Load() != 0 || !strings.Contains(string(out), "go install github.com/airlockrun/agentsdk/cmd/airlock@"+minimum) {
						t.Fatalf("err=%v effects=%d output=%s", err, effects.Load(), out)
					}
				} else if err != nil || effects.Load() != 1 || minimum != "" && reports.Load() == 0 {
					t.Fatalf("err=%v effects=%d reports=%d output=%s", err, effects.Load(), reports.Load(), out)
				}
			})
		}
	}
	// This actual direct Go-tool invocation has no launcher anywhere on PATH.
	t.Setenv("PATH", t.TempDir())
	server := newCLITestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deviceCode":"fixture-device","userCode":"fixture-code","verificationUrl":"https://example.com/verify","expiresInSeconds":300}`)
	}))
	defer server.Close()
	cmd := exec.Command(goImage, "tool", "air", "login", server.URL, "--no-wait")
	cmd.Dir = workspace
	config := t.TempDir()
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+config, "APPDATA="+config, "GOWORK="+workPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("direct Go tool without global launcher: %v: %s", err, out)
	}
}

func TestRemoteClientLauncherAdmission(t *testing.T) {
	for _, minimum := range []string{"", "v0.16.0"} {
		t.Run(minimum, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "workspace")
			t.Setenv("AIRLOCK_TOKEN", "fixture-execution-token")
			var effects atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == launcher.MetadataPath {
					if minimum == "" {
						fmt.Fprint(w, `{}`)
					} else {
						fmt.Fprintf(w, `{"minimumLauncherVersion":%q}`, minimum)
					}
					return
				}
				effects.Add(1)
				fmt.Fprintf(w, `{"test":{"id":%q,"appId":%q,"deploymentId":%q,"sourceRevisionId":%q}}`, testSourceRevision, testBuildAgentID, testBuildAgentID, testSourceRevision)
			}))
			defer server.Close()
			t.Setenv("AIRLOCK_API_URL", server.URL)
			s := selectedDeployment{baseURL: server.URL, app: agentRemoteBinding{AgentID: testBuildAgentID}, info: &airlockv1.DeploymentInfo{Id: testBuildAgentID, Name: "production"}}
			client, err := s.client(testSourceRevision, "")
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.CancelTest(t.Context(), testSourceRevision)
			if minimum == "" {
				if err != nil || effects.Load() != 1 {
					t.Fatalf("err=%v effects=%d", err, effects.Load())
				}
			} else {
				if err == nil || effects.Load() != 0 {
					t.Fatalf("err=%v effects=%d", err, effects.Load())
				}
				root := t.TempDir()
				if err := run([]string{"test", root, "--url", server.URL, "--revision", testSourceRevision}); err == nil {
					t.Fatal("remote test admitted")
				}
				if _, err := os.Stat(filepath.Join(root, ".airlock")); !os.IsNotExist(err) {
					t.Fatalf("remote test created source-writer state before gate: %v", err)
				}
			}
		})
	}
}

func buildAdmissionTestCLI(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	image := filepath.Join(t.TempDir(), "air")
	if runtime.GOOS == "windows" {
		image += ".exe"
	}
	command := exec.Command("go", "build", "-o", image, ".")
	command.Dir = filepath.Dir(file)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build admission CLI: %v: %s", err, output)
	}
	return image
}

// Every subprocess uses an isolated OS profile, synthetic credentials and no
// inherited Airlock context. It cannot consult a developer's real credential store.
func admissionTestProfile(t *testing.T, root string) ([]string, string) {
	t.Helper()
	home := filepath.Join(root, "profile")
	config := filepath.Join(home, "config")
	if runtime.GOOS == "darwin" {
		config = filepath.Join(home, "Library", "Application Support")
	}
	emptyPath := filepath.Join(root, "empty-path")
	if err := os.MkdirAll(emptyPath, 0700); err != nil {
		t.Fatal(err)
	}
	var environment []string
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if strings.HasPrefix(key, "AIRLOCK_") {
			continue
		}
		switch key {
		case "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "PATH":
			continue
		}
		environment = append(environment, value)
	}
	environment = append(environment, "HOME="+home, "USERPROFILE="+home, "APPDATA="+config, "LOCALAPPDATA="+filepath.Join(home, "local"), "XDG_CONFIG_HOME="+config, "XDG_CACHE_HOME="+filepath.Join(home, "cache"), "PATH="+emptyPath)
	return environment, filepath.Join(config, "airlock", "credentials.json")
}

type admissionSnapshotEntry struct {
	Mode  os.FileMode
	Bytes string
}

func admissionSnapshot(t *testing.T, root string) map[string]admissionSnapshotEntry {
	t.Helper()
	entries := map[string]admissionSnapshotEntry{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var content []byte
		if info.Mode().IsRegular() {
			content, err = os.ReadFile(path)
			if err != nil {
				return err
			}
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries[relative] = admissionSnapshotEntry{info.Mode(), string(content)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func writeAdmissionCredentials(t *testing.T, path string, sessions map[string]credentialSession, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(credentialsFile{Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestActualTargetPreflightBeforeWriter(t *testing.T) {
	image := buildAdmissionTestCLI(t)
	for _, scenario := range []struct {
		name, selectedMinimum, otherMinimum string
		named, flagDirectory                bool
	}{
		{"ignore unrelated environment floor", "", "v99.0.0", false, false},
		{"actual floor precedes writer", "v99.0.0", "", false, true},
		{"named floor precedes writer", "v99.0.0", "", true, false},
		{"named no floor ignores default floor", "", "v99.0.0", true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			environment, credentialPath := admissionTestProfile(t, root)
			var metadata, operations, unrelated atomic.Int32
			selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == launcher.MetadataPath {
					metadata.Add(1)
					if scenario.selectedMinimum == "" {
						fmt.Fprint(w, `{}`)
					} else {
						fmt.Fprintf(w, `{"minimumLauncherVersion":%q}`, scenario.selectedMinimum)
					}
					return
				}
				operations.Add(1)
				switch r.URL.Path {
				case "/api/v1/agents/" + testBuildAgentID:
					fmt.Fprintf(w, `{"agent":{"id":%q,"slug":"fixture"}}`, testBuildAgentID)
				case "/api/v1/agents/" + testBuildAgentID + "/deployments/production":
					fmt.Fprintf(w, `{"deployment":{"id":%q,"appId":%q,"runtimeAgentId":%q,"name":"production","kind":"production","status":"active","running":true,"imageRef":"fixture"}}`, testBuildAgentID, testBuildAgentID, testBuildAgentID)
				default:
					t.Errorf("unexpected selected operation %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer selected.Close()
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				unrelated.Add(1)
				if scenario.otherMinimum == "" {
					fmt.Fprint(w, `{}`)
				} else {
					fmt.Fprintf(w, `{"minimumLauncherVersion":%q}`, scenario.otherMinimum)
				}
			}))
			defer other.Close()
			workspace, cwd := filepath.Join(root, "selected-workspace"), filepath.Join(root, "other-workspace")
			for _, directory := range []string{workspace, cwd} {
				if err := os.MkdirAll(directory, 0700); err != nil {
					t.Fatal(err)
				}
				mustWrite(t, filepath.Join(directory, "user.txt"), "unchanged user source\n")
			}
			binding := agentBinding{}
			binding.putRemote("default", agentRemoteBinding{AirlockURL: selected.URL, AgentID: testBuildAgentID})
			if scenario.named {
				binding.putRemote("chosen", agentRemoteBinding{AirlockURL: selected.URL, AgentID: testBuildAgentID})
				binding.Remotes["default"] = agentRemoteBinding{AirlockURL: other.URL, AgentID: testBuildAgentID}
			}
			if err := writeAgentBinding(workspace, binding); err != nil {
				t.Fatal(err)
			}
			otherBinding := agentBinding{}
			otherBinding.putRemote("default", agentRemoteBinding{AirlockURL: other.URL, AgentID: testBuildAgentID})
			if err := writeAgentBinding(cwd, otherBinding); err != nil {
				t.Fatal(err)
			}
			writeAdmissionCredentials(t, credentialPath, map[string]credentialSession{selected.URL: {AccessToken: testAccessToken}}, 0600)
			before := admissionSnapshot(t, root)
			args := []string{"status", workspace, "--target", "production", "--json"}
			if scenario.flagDirectory {
				args = []string{"status", "--dir", workspace, "--target", "production", "--json"}
			}
			if scenario.named {
				args = append(args, "--remote", "chosen")
			}
			command := exec.CommandContext(t.Context(), image, args...)
			command.Dir = cwd
			command.Env = append(environment, "AIRLOCK_API_URL="+other.URL)
			output, err := command.CombinedOutput()
			if unrelated.Load() != 0 || metadata.Load() == 0 {
				t.Fatalf("wrong origin queried: selected metadata=%d unrelated=%d", metadata.Load(), unrelated.Load())
			}
			if scenario.selectedMinimum == "" {
				if err != nil || operations.Load() == 0 {
					t.Fatalf("no-floor selected server blocked: %v: %s", err, output)
				}
			} else {
				if err == nil || operations.Load() != 0 || !strings.Contains(string(output), "v99.0.0") {
					t.Fatalf("floor refusal err=%v operations=%d: %s", err, operations.Load(), output)
				}
				if !reflect.DeepEqual(before, admissionSnapshot(t, root)) {
					t.Fatal("refusal changed source, binding, credentials, permissions or coordination files")
				}
			}
		})
	}
}

func TestCredentialDiscoveryAdmissionOrdering(t *testing.T) {
	image := buildAdmissionTestCLI(t)
	for _, scenario := range []struct {
		name, command             string
		multiple, conflict, allow bool
	}{
		{name: "source alias and insecure mode", command: "clone"},
		{name: "operator alias and insecure mode", command: "hosts"},
		{name: "multiple sessions without selection", command: "clone", multiple: true},
		{name: "conflicting canonical aliases", command: "clone", conflict: true},
		{name: "status without an explicit remote", command: "status"},
		{name: "admitted operator migrates aliases and mode", command: "hosts", allow: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			environment, credentialPath := admissionTestProfile(t, root)
			var metadata, operations atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == launcher.MetadataPath {
					metadata.Add(1)
					if scenario.allow {
						fmt.Fprint(w, `{}`)
					} else {
						fmt.Fprint(w, `{"minimumLauncherVersion":"v99.0.0"}`)
					}
					return
				}
				operations.Add(1)
				if r.URL.Path != "/api/v1/host-management-jobs/"+testBuildAgentID {
					t.Errorf("unexpected operation %s", r.URL.Path)
				}
				fmt.Fprintf(w, `{"job":{"id":%q,"hostId":%q,"kind":"shell","status":"succeeded"}}`, testBuildAgentID, testBuildAgentID)
			}))
			defer server.Close()
			sessions := map[string]credentialSession{server.URL + "/": {AccessToken: testAccessToken}}
			if scenario.multiple {
				sessions["https://unselected.invalid"] = credentialSession{AccessToken: testAccessToken}
			}
			if scenario.conflict {
				sessions[server.URL] = credentialSession{AccessToken: "different synthetic token"}
			}
			writeAdmissionCredentials(t, credentialPath, sessions, 0644)
			workspace := filepath.Join(root, "workspace")
			if err := os.Mkdir(workspace, 0700); err != nil {
				t.Fatal(err)
			}
			mustWrite(t, filepath.Join(workspace, "user.txt"), "unchanged user source\n")
			before := admissionSnapshot(t, root)
			args := []string{"clone", testBuildAgentID, filepath.Join(workspace, "destination"), "--target", "production", "--json"}
			if scenario.command == "hosts" {
				args = []string{"hosts", "job", testBuildAgentID, "--json"}
			}
			if scenario.command == "status" {
				args = []string{"status", "--target", "production", "--json"}
			}
			command := exec.CommandContext(t.Context(), image, args...)
			command.Dir = workspace
			command.Env = environment
			output, err := command.CombinedOutput()
			if scenario.allow {
				if err != nil || operations.Load() != 1 || metadata.Load() == 0 {
					t.Fatalf("admitted normal operation: %v effects=%d: %s", err, operations.Load(), output)
				}
				content, err := os.ReadFile(credentialPath)
				if err != nil {
					t.Fatal(err)
				}
				var saved credentialsFile
				if err := json.Unmarshal(content, &saved); err != nil {
					t.Fatal(err)
				}
				if _, alias := saved.Sessions[server.URL+"/"]; alias || saved.Sessions[server.URL].AccessToken != testAccessToken {
					t.Fatal("admitted operation did not preserve canonical migration")
				}
				if runtime.GOOS != "windows" {
					info, err := os.Stat(credentialPath)
					if err != nil || info.Mode().Perm() != 0600 {
						t.Fatal("admitted operation did not secure credential permissions", err)
					}
				}
			} else {
				if err == nil || operations.Load() != 0 {
					t.Fatalf("unexpected admission: %v effects=%d", err, operations.Load())
				}
				if !reflect.DeepEqual(before, admissionSnapshot(t, root)) {
					t.Fatal("refused discovery changed credential bytes, modes, directories or source state")
				}
				if scenario.multiple || scenario.conflict || scenario.command == "status" {
					if metadata.Load() != 0 {
						t.Fatal("ambiguous, conflicting or missing target queried a server")
					}
				} else if metadata.Load() == 0 || !strings.Contains(string(output), "v99.0.0") {
					t.Fatalf("selected floor not checked: %s", output)
				}
			}
		})
	}
}
