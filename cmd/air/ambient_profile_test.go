package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run the test binary as if a developer had configured a real local profile.
// The probe resolves paths only; even a regression cannot write to that profile.
func TestCLIWorkerDoesNotUseAmbientProfile(t *testing.T) {
	const marker = "AIR_CLI_TEST_AMBIENT_PROFILE"
	if root := os.Getenv(marker); root != "" {
		for _, resolve := range []func() (string, error){credentialsPath, toolchainCacheDir} {
			path, err := resolve()
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(path, root+string(filepath.Separator)) {
				t.Errorf("test uses the ambient profile: %s", path)
			}
		}
		return
	}
	root := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCLIWorkerDoesNotUseAmbientProfile$")
	cmd.Env = append(os.Environ(), marker+"="+root,
		"XDG_CONFIG_HOME="+root, "XDG_CACHE_HOME="+root,
		"AppData="+root, "LocalAppData="+root, "HOME="+root, "home="+root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("profile probe: %v\n%s", err, out)
	}
}
