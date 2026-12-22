package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airlockrun/agentsdk/sourcebundle"
	"github.com/airlockrun/agentsdk/wire"
)

func TestStageRuntimeFilesAdmission(t *testing.T) {
	for _, mode := range []string{"absent", "idle", "active", "journal.json", "executable.json", "occupied", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			root, output := t.TempDir(), t.TempDir()
			dst := filepath.Join(output, "runtime")
			mustWrite(t, filepath.Join(root, "airlock.toml"), "[build]\nruntime_files = [\"assets\"]\n")
			mustWrite(t, filepath.Join(root, "assets/public"), "verified")
			mustWrite(t, filepath.Join(root, "assets/private"), "private")
			mustWrite(t, filepath.Join(root, ".gitignore"), "assets/private\n")
			switch mode {
			case "active", "idle":
				writer, err := sourcebundle.OpenSourceSync(root)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "active" {
					defer writer.Close()
				} else if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			case "journal.json", "executable.json":
				mustWrite(t, filepath.Join(root, ".airlock/local/source-sync", mode), "{}")
			case "occupied":
				mustWrite(t, filepath.Join(dst, "existing"), "unchanged")
			case "invalid":
				mustWrite(t, filepath.Join(root, "airlock.toml"), "[build]\nruntime_files = [\"missing\"]\n")
			}
			err := run([]string{"stage-runtime-files", root, dst})
			if mode == "absent" || mode == "idle" {
				if data, readErr := os.ReadFile(filepath.Join(dst, "assets/public")); err != nil || readErr != nil || string(data) != "verified" {
					t.Fatalf("stage: %v, output: %q %v", err, data, readErr)
				}
				if _, err := os.Lstat(filepath.Join(dst, "assets/private")); !os.IsNotExist(err) {
					t.Fatal("staged ignored file")
				}
				if mode == "absent" {
					if _, err := os.Lstat(filepath.Join(root, ".airlock")); !os.IsNotExist(err) {
						t.Fatal("staging created source metadata")
					}
				}
			} else if err == nil {
				t.Fatal("unsafe staging succeeded")
			} else if mode == "occupied" {
				if data, err := os.ReadFile(filepath.Join(dst, "existing")); err != nil || string(data) != "unchanged" {
					t.Fatal("replaced existing destination")
				}
			} else if entries, err := os.ReadDir(output); err != nil || len(entries) != 0 {
				t.Fatalf("failed staging exposed output: %v %v", entries, err)
			}
		})
	}
}

func TestStageRuntimeFilesResolvedDestination(t *testing.T) {
	for _, mode := range []string{"same", "ancestor", "inside", "missing parents", "alias", "alias below source", "source parent alias", "external alias", "sibling"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "source")
			mustWrite(t, filepath.Join(root, "airlock.toml"), "[build]\nruntime_files = [\"assets\"]\n")
			mustWrite(t, filepath.Join(root, "assets/payload"), "runtime")
			for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(key, filepath.Join(root, "assets"))
			}
			alias := func(target string) string {
				path := filepath.Join(base, "alias")
				if err := os.Symlink(target, path); err != nil {
					t.Skip(err)
				}
				return path
			}
			src, dst := root, filepath.Join(base, "source-output")
			switch mode {
			case "same":
				dst = root
			case "ancestor":
				dst = base
			case "inside":
				dst = filepath.Join(root, "runtime")
			case "missing parents":
				dst = filepath.Join(root, "new", "nested", "runtime")
			case "alias":
				dst = filepath.Join(alias(root), "runtime")
			case "alias below source":
				dst = filepath.Join(alias(filepath.Join(root, "assets")), "missing", "runtime")
			case "source parent alias":
				src = filepath.Join(alias(base), "source")
				dst = filepath.Join(root, "assets", "runtime")
			case "external alias":
				dst = filepath.Join(alias(base), "new", "runtime")
			}
			before := admissionSnapshot(t, root)
			err := run([]string{"stage-runtime-files", src, dst})
			if !reflect.DeepEqual(before, admissionSnapshot(t, root)) {
				t.Fatal("staging changed the source tree")
			}
			if mode == "external alias" || mode == "sibling" {
				data, readErr := os.ReadFile(filepath.Join(dst, "assets/payload"))
				if err != nil || readErr != nil || string(data) != "runtime" {
					t.Fatalf("external staging: %v, output: %q %v", err, data, readErr)
				}
			} else if err == nil || (!strings.Contains(err.Error(), "outside the source") && !strings.Contains(err.Error(), "already exists")) {
				t.Fatalf("overlap was not rejected before staging: %v", err)
			}
		})
	}
}

func TestBuildNestedRuntimeStage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a shell toolchain executable")
	}
	image := buildAdmissionTestCLI(t)
	root, dst := t.TempDir(), filepath.Join(t.TempDir(), "runtime")
	sdk, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "go.work")
	mustWrite(t, work, fmt.Sprintf("go 1.26.12\nuse (\n%q\n%q\n)\n", sdk, root))
	mustWrite(t, filepath.Join(root, "go.mod"), "module fixture.test/app\n\ngo 1.26.12\n\ntool fixture.test/app/templ\n")
	mustWrite(t, filepath.Join(root, "main.go"), fmt.Sprintf("package main\nimport \"fmt\"\nfunc main(){fmt.Print(`{\"runtimeProtocol\":%q,\"version\":\"1\",\"description\":\"fixture\"}`)}\n", wire.AppRuntimeProtocol))
	mustWrite(t, filepath.Join(root, "templ/main.go"), `package main
import ("os"; "os/exec")
func main() {
	cmd := exec.Command(os.Getenv("FIXTURE_AIR"), "stage-runtime-files", ".", os.Getenv("FIXTURE_DST"))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil { panic(err) }
}`)
	mustWrite(t, filepath.Join(root, "airlock.toml"), "[build]\nruntime_files = [\"payload\"]\n")
	mustWrite(t, filepath.Join(root, "payload"), "nested")
	prefix := filepath.Join(root, localToolchainPrefix)
	for _, path := range []string{sqlcBinaryPath(prefix), tailwindBinaryPath(prefix), filepath.Join(prefix, "lib/tailwind/daisyui.mjs"), filepath.Join(prefix, "lib/tailwind/daisyui-theme.mjs")} {
		mustWrite(t, path, "#!/bin/sh\nexit 0\n")
	}
	if err := os.Chmod(tailwindBinaryPath(prefix), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"daisyui/SKILL.md", "templ/SKILL.md", "htmx/SKILL.md", "lucide/SKILL.md", "lucide/reference/icons.md"} {
		mustWrite(t, filepath.Join(prefix, "skills", path), "fixture")
	}
	if err := writeToolchainMarker(prefix); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, image, "build", root)
	cmd.Env = append(os.Environ(), "GOWORK="+work, "GOPROXY=off", "GOSUMDB=off", "FIXTURE_AIR="+image, "FIXTURE_DST="+dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nested build: %v: %s", err, out)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "payload")); err != nil || string(data) != "nested" {
		t.Fatalf("nested output: %q %v", data, err)
	}
}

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
	for _, args := range [][]string{{"pull", root, "--merge"}, {"build", root}, {"status", "--dir", root}, {"deploy", "status", root}, {"deploy", root, "--dry-run", "--diff"}} {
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
	for _, args := range [][]string{{"pull", root, "--force"}, {"build", root}, {"status", "--dir", root}, {"deploy", root, "--dry-run"}} {
		if err := run(args); err == nil || !strings.Contains(err.Error(), "airlock recover") {
			t.Fatalf("internal CLI journal gate %v: %v", args, err)
		}
	}
}

func TestInitializerWriterExclusion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", "")
	root, remote := t.TempDir(), t.TempDir()
	if err := run([]string{"build", root}); err == nil || !strings.Contains(err.Error(), "go.mod") {
		t.Fatalf("build on empty workspace: %v", err)
	}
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
