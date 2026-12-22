package sourcebundle

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyExchangePreflight(t *testing.T) {
	for _, phase := range []string{"pull", "prepared", "staged", "applying", "no-op exchange"} {
		t.Run(phase, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			for _, name := range []string{"a/.gitignore", "z/.gitignore"} {
				writeTestFile(t, root, name, "private\n")
				writeTestFile(t, remote, name, "private\nother\n")
			}
			writeTestFile(t, root, "delete-first", "original")
			writeTestFile(t, root, "a/private", "secret")
			writeTestFile(t, root, ".airlock/local/agent.toml", "original binding")
			old, next := freezeTestDeployment(t, root), freezeTestDeployment(t, remote)
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			stage := func() error {
				return s.StagePull(remote, SyncState{old.Digest(), 1}, SyncState{next.Digest(), 1}, []byte("new binding"))
			}
			action := stage
			probeSource := s.Area
			switch phase {
			case "prepared":
				if err := s.Begin("merge", []byte(`{}`)); err != nil {
					t.Fatal(err)
				}
				if err := s.SaveResponse([]byte(`{}`)); err != nil {
					t.Fatal(err)
				}
				action = func() error { return s.StageResult(remote, next.Digest()) }
			case "staged", "applying":
				if s.exchange != nil || s.renameOriginal != nil {
					if err := stage(); err != nil {
						t.Fatal(err)
					}
					if phase == "applying" {
						s.Journal.State = "applying"
						if err := s.save(); err != nil {
							t.Fatal(err)
						}
						probeSource = filepath.Join(s.Area, "backup")
						if err := os.Mkdir(probeSource, 0700); err != nil {
							t.Fatal(err)
						}
					}
					action = s.FinishPull
				}
			}
			journal := filepath.Join(s.Area, "journal.json")
			before, readErr := os.ReadFile(journal)
			state := s.Journal.State
			calls := 0
			check := func(pending, destination string) error {
				calls++
				dir := "a"
				if calls == 2 {
					dir = "z"
				}
				for _, path := range []string{filepath.Join(probeSource, pending), filepath.Join(root, dir, destination)} {
					if !strings.HasPrefix(filepath.Base(path), ".airlock-exchange-") {
						t.Fatal("probe touched a real file", path)
					}
					if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
						t.Fatal("missing probe on expected route", path, err)
					}
				}
				if calls == 2 {
					if phase == "no-op exchange" {
						return nil
					}
					return errors.ErrUnsupported
				}
				return nil
			}
			if exchange := s.exchange; exchange != nil {
				s.exchange = func(from int, pending string, to int, destination string) error {
					if err := check(pending, destination); err != nil || calls == 2 {
						return err
					}
					return exchange(from, pending, to, destination)
				}
			} else if rename := s.renameOriginal; rename != nil {
				s.renameOriginal = func(from *os.File, name string, to *os.File, backup string, info os.FileInfo) error {
					if _, err := os.Stat(filepath.Join(probeSource, backup)); err == nil {
						for _, dir := range []string{"a", "z"} {
							if _, err := os.Stat(filepath.Join(root, dir, name)); err == nil {
								if err := check(backup, name); err != nil || calls == 2 {
									return err
								}
							}
						}
					}
					return rename(from, name, to, backup, info)
				}
			}
			if err := action(); !errors.Is(err, errors.ErrUnsupported) {
				t.Fatal("unsupported exchange admitted", err)
			}
			if (s.exchange != nil || s.renameOriginal != nil) && calls != 2 {
				t.Fatal("did not probe both policy directories", calls)
			}
			after, err := os.ReadFile(journal)
			if s.Journal.State != state || !bytes.Equal(before, after) || errors.Is(readErr, os.ErrNotExist) != errors.Is(err, os.ErrNotExist) {
				t.Fatal("journal changed during failed probe")
			}
			if freezeTestDeployment(t, root).Digest() != old.Digest() {
				t.Fatal("source mutated before all probes succeeded")
			}
			for name, want := range map[string]string{"a/private": "secret", ".airlock/local/agent.toml": "original binding"} {
				if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != want {
					t.Fatal("unexpected mutation", name, err)
				}
			}
			if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err == nil && strings.HasPrefix(d.Name(), ".airlock-exchange-") {
					t.Fatal("probe leaked", path)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if state == "" {
				if entries, err := os.ReadDir(s.Area); err != nil || len(entries) != 1 || entries[0].Name() != "lock" {
					t.Fatal("pull retained data before probe admission", entries, err)
				}
			}
		})
	}
}
