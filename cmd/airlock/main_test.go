package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk"
	"github.com/airlockrun/agentsdk/internal/launcher"

	airlockv1 "github.com/airlockrun/agentsdk/internal/airlockv1"
	"github.com/airlockrun/agentsdk/sourcebundle"
)

type commandCall struct {
	dir  string
	name string
	args []string
}

func TestLauncherInfoLocalExactProtocol(t *testing.T) {
	var calls []commandCall
	stubLauncher(t, &calls)
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	if err := os.WriteFile("go.mod", []byte("not a module"), 0600); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = writer
	err = run([]string{launcher.Command})
	os.Stdout = previous
	writer.Close()
	out, readErr := io.ReadAll(reader)
	reader.Close()
	if err != nil || readErr != nil {
		t.Fatal(err, readErr)
	}
	want := "{\"protocol\":\"airlock-launcher.v1\",\"version\":\"v" + agentsdk.Version + "\",\"recoveryProtocol\":\"airlock-source-recovery.v1\"}\n"
	if string(out) != want {
		t.Fatalf("probe output %q", out)
	}
	for _, args := range [][]string{{launcher.Command, "deploy"}, {launcher.Command, "--json"}} {
		if err := run(args); err == nil {
			t.Fatal("probe accepted ordinary args")
		}
	}
	if len(calls) != 0 {
		t.Fatal("probe delegated", calls)
	}
}

func TestBootstrapLauncherRefusalBeforeEffects(t *testing.T) {
	for _, minimum := range []string{"v0.16.0", "", "bad"} {
		t.Run(minimum, func(t *testing.T) {
			var calls []commandCall
			stubLauncher(t, &calls)
			loadInfo = func(context.Context, string) (*airlockv1.GetAgentSDKInfoResponse, error) {
				return &airlockv1.GetAgentSDKInfoResponse{Version: "0.15.0", MinimumLauncherVersion: &minimum}, nil
			}
			root := filepath.Join(t.TempDir(), "new")
			if err := prepareTool(root, "https://example.com"); err == nil {
				t.Fatal("bootstrap admitted incompatible minimum")
			}
			if len(calls) != 0 {
				t.Fatal("bootstrap ran go get")
			}
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("bootstrap mutated destination: %v", err)
			}
		})
	}
}

func TestBootstrapToolSelectionUsesSourceWriterLock(t *testing.T) {
	dir := t.TempDir()
	writer, err := sourcebundle.OpenSourceSync(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var calls []commandCall
	stubLauncher(t, &calls)
	if err := prepareTool(dir, "https://airlock.example.com"); err == nil || !strings.Contains(err.Error(), "owns this directory") {
		t.Fatalf("bootstrap bypassed source writer: %v", err)
	}
	if len(calls) != 0 {
		t.Fatal("bootstrap executed go get while another writer held the lock", calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); !os.IsNotExist(err) {
		t.Fatal("bootstrap changed module before acquiring lock", err)
	}
}

func TestInitBootstrapsSelectedTool(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	var calls []commandCall
	stubLauncher(t, &calls)

	if err := run([]string{"init", dir, "--url", "https://airlock.example.com/"}); err != nil {
		t.Fatal(err)
	}
	want := []commandCall{
		{dir: dir, name: "go", args: []string{"get", "-tool", "github.com/airlockrun/agentsdk/cmd/air@v0.4.0-rc.32"}},
		{dir: dir, name: "go", args: []string{"tool", "air", "init", ".", "--url", "https://airlock.example.com"}},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
}

func TestRewriteInitOutputUsesLauncherDirectory(t *testing.T) {
	input := "Initialized agent agent-id in .\n  agentsdk: v0.4.0-rc.32\n\nNext steps:\n  cd .\n  go tool air build\n"
	want := "Initialized agent agent-id in spotify-control\n  agentsdk: v0.4.0-rc.32\n\nNext steps:\n  cd spotify-control\n  go tool air build\n"
	if got := rewriteInitOutput(input, "spotify-control"); got != want {
		t.Fatalf("rewriteInitOutput() = %q, want %q", got, want)
	}
}

func TestCloneBootstrapsLogsInAndClones(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	var calls []commandCall
	stubLauncher(t, &calls)

	if err := run([]string{"clone", "todo", dir, "--target", "production", "--remote", "prod", "--url", "https://airlock.example.com"}); err != nil {
		t.Fatal(err)
	}
	want := []commandCall{
		{dir: dir, name: "go", args: []string{"get", "-tool", "github.com/airlockrun/agentsdk/cmd/air@v0.4.0-rc.32"}},
		{dir: dir, name: "go", args: []string{"tool", "air", "login", "https://airlock.example.com", "--wait"}},
		{dir: dir, name: "go", args: []string{"tool", "air", "clone", "todo", ".", "--url", "https://airlock.example.com", "--target", "production", "--remote", "prod"}},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
}

func TestDelegateUsesRepositoryTool(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module agent\n\ntool github.com/airlockrun/agentsdk/cmd/air\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	var calls []commandCall
	oldExecute := execute
	execute = func(dir, name string, args ...string) error {
		calls = append(calls, commandCall{dir: dir, name: name, args: append([]string(nil), args...)})
		return nil
	}
	t.Cleanup(func() { execute = oldExecute })

	if err := run([]string{"build"}); err != nil {
		t.Fatal(err)
	}
	want := []commandCall{{dir: dir, name: "go", args: []string{"tool", "air", "build"}}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
}

func TestDelegateStopsAtRecoveryAndRepositoryBoundary(t *testing.T) {
	for _, state := range []string{"pending", "missing", "malformed"} {
		t.Run(state, func(t *testing.T) {
			parent := t.TempDir()
			if err := os.WriteFile(filepath.Join(parent, "go.mod"), []byte("module enclosing\n\ntool github.com/airlockrun/agentsdk/cmd/air\n"), 0600); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(parent, "workspace")
			if err := os.MkdirAll(filepath.Join(root, ".airlock/local/source-sync"), 0700); err != nil {
				t.Fatal(err)
			}
			if state == "pending" {
				if err := os.WriteFile(filepath.Join(root, ".airlock/local/source-sync/journal.json"), []byte(`{"broken":"receipt"}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if state == "malformed" {
				if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("invalid module {"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(root)
			var calls []commandCall
			stubLauncher(t, &calls)
			err := run([]string{"status"})
			want := "go.mod"
			if state == "pending" {
				want = "recover"
			}
			if err == nil || !strings.Contains(err.Error(), want) || len(calls) != 0 {
				t.Fatalf("boundary %s: %v calls=%v", state, err, calls)
			}
			if state == "pending" {
				if err := run([]string{"recover"}); err == nil || len(calls) != 0 {
					t.Fatal("invalid journal dispatched executable", err)
				}
			}
		})
	}
}

func TestRejectsUnsafeBootstrapDestination(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls []commandCall
	stubLauncher(t, &calls)
	err := run([]string{"init", dir, "--url", "https://airlock.example.com"})
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("run error = %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("commands ran for unsafe destination: %#v", calls)
	}
}

func TestFetchSDKInfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sdkInfoPath {
			t.Fatalf("path = %q, want %q", r.URL.Path, sdkInfoPath)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"0.4.0-rc.32","commandImport":"github.com/airlockrun/agentsdk/cmd/air","futureField":"ignored"}`))
	}))
	defer srv.Close()

	info, err := fetchSDKInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if info.GetVersion() != "0.4.0-rc.32" || info.GetCommandImport() != "github.com/airlockrun/agentsdk/cmd/air" {
		t.Fatalf("info = %#v", info)
	}
}

func stubLauncher(t *testing.T, calls *[]commandCall) {
	t.Helper()
	oldExecute, oldExecuteOutput, oldLoadInfo := execute, executeOutput, loadInfo
	loadInfo = func(context.Context, string) (*airlockv1.GetAgentSDKInfoResponse, error) {
		return &airlockv1.GetAgentSDKInfoResponse{
			Version:       "0.4.0-rc.32",
			CommandImport: "github.com/airlockrun/agentsdk/cmd/air",
		}, nil
	}
	execute = func(dir, name string, args ...string) error {
		*calls = append(*calls, commandCall{dir: dir, name: name, args: append([]string(nil), args...)})
		return nil
	}
	executeOutput = func(dir, name string, args ...string) (string, error) {
		*calls = append(*calls, commandCall{dir: dir, name: name, args: append([]string(nil), args...)})
		return "", nil
	}
	t.Cleanup(func() {
		execute = oldExecute
		executeOutput = oldExecuteOutput
		loadInfo = oldLoadInfo
	})
}
