package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

var cliTestProfile string

// A helper re-executes this test binary and must operate on the same store as
// its parent. Top-level tests always discard ambient XDG paths on every OS.
func TestMain(m *testing.M) {
	if os.Getenv("AIR_AUTH_HELPER") == "1" {
		cliTestProfile = os.Getenv("AIR_AUTH_HELPER_PROFILE")
		if !filepath.IsAbs(cliTestProfile) {
			panic("auth test helper requires its parent's temporary profile")
		}
	} else {
		root, err := os.MkdirTemp("", "air-cli-test-profile-*")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(root)
		cliTestProfile = root
		for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
			if err := os.Unsetenv(key); err != nil {
				panic(err)
			}
		}
	}
	userConfigDir = testProfileDir("XDG_CONFIG_HOME", "config")
	userCacheDir = testProfileDir("XDG_CACHE_HOME", "cache")
	m.Run()
}

// Each fixture can select its own directory with t.Setenv, including on
// Darwin and Windows where os.UserConfigDir and os.UserCacheDir ignore XDG.
func testProfileDir(key, subdir string) func() (string, error) {
	return func() (string, error) {
		path := os.Getenv(key)
		if path == "" {
			return filepath.Join(cliTestProfile, subdir), nil
		}
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("test %s must be absolute", key)
		}
		return path, nil
	}
}

func TestCLIProfileDirectories(t *testing.T) {
	config, cache := t.TempDir(), t.TempDir()
	for _, tc := range []struct{ name, config, cache, wantConfig, wantCache string }{
		{"fixture", config, cache, config, cache},
		{"fallback", "", "", filepath.Join(cliTestProfile, "config"), filepath.Join(cliTestProfile, "cache")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", tc.config)
			t.Setenv("XDG_CACHE_HOME", tc.cache)
			path, err := credentialsPath()
			if err != nil || path != filepath.Join(tc.wantConfig, "airlock", "credentials.json") {
				t.Fatalf("credential path = %q, err = %v", path, err)
			}
			path, err = toolchainCacheDir()
			if err != nil || path != filepath.Join(tc.wantCache, "airlock", "toolchain") {
				t.Fatalf("toolchain path = %q, err = %v", path, err)
			}
		})
	}
}

// A frozen CLI uses the operating system's directory lookup. Point it and
// the in-process fixture at the same temporary config and cache.
func setCaptureProfile(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	switch runtime.GOOS {
	case "darwin", "ios":
		t.Setenv("HOME", root)
	case "plan9":
		t.Setenv("home", root)
	case "windows":
		t.Setenv("AppData", filepath.Join(root, "config"))
		t.Setenv("LocalAppData", filepath.Join(root, "cache"))
	default:
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
		return
	}
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("XDG_CACHE_HOME", cache)
}
