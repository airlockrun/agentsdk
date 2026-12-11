package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReadCredentialsForSelection(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		sessions  map[string]credentialSession
		wantCount int
		conflict  bool
	}{
		{"alias", map[string]credentialSession{"https://example.com/": {AccessToken: "synthetic"}}, 1, false},
		{"equivalent aliases", map[string]credentialSession{"https://example.com/": {AccessToken: "synthetic"}, "HTTPS://EXAMPLE.COM:443": {AccessToken: "synthetic"}}, 1, false},
		{"multiple sessions", map[string]credentialSession{"https://one.example/": {AccessToken: "one synthetic"}, "https://two.example/": {AccessToken: "two synthetic"}}, 2, false},
		{"conflicting aliases", map[string]credentialSession{"https://example.com/": {AccessToken: "one synthetic"}, "https://example.com": {AccessToken: "two synthetic"}}, 0, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path, err := credentialsPath()
			if err != nil {
				t.Fatal(err)
			}
			writeAdmissionCredentials(t, path, scenario.sessions, 0644)
			before := admissionSnapshot(t, filepath.Dir(path))
			credentials, err := readCredentialsForSelection()
			if scenario.conflict {
				if err == nil || !strings.Contains(err.Error(), "conflict") {
					t.Fatal("canonical conflict not preserved", err)
				}
			} else if err != nil || len(credentials.Sessions) != scenario.wantCount {
				t.Fatalf("read-only selection: count=%d err=%v", len(credentials.Sessions), err)
			}
			if !reflect.DeepEqual(before, admissionSnapshot(t, filepath.Dir(path))) {
				t.Fatal("selection changed persisted credential bytes, permissions or lock layout")
			}
		})
	}
	t.Run("missing store creates nothing", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "missing"))
		credentials, err := readCredentialsForSelection()
		if err != nil || len(credentials.Sessions) != 0 {
			t.Fatal("missing store", err)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatal("read-only discovery created credential storage", err)
		}
	})
}
