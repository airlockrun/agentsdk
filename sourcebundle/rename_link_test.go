package sourcebundle

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testRenameLinkLifecycle(t *testing.T, ops sourceFileOps) {
	t.Run("interruption", func(t *testing.T) { testPolicyRecovery(t, ops) })
	t.Run("editor", func(t *testing.T) { testPolicyEditorRace(t, ops) })
	t.Run("merge backup barriers", func(t *testing.T) { testMergeBackupBarriers(t, ops) })
	for _, scenario := range []string{"occupied backup", "unsupported mount", "missing journal", "same bytes occupant", "changed backup", "unexpected exchange evidence"} {
		t.Run(scenario, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			const policy = "nested/.gitignore"
			writeTestFile(t, root, policy, "private\n")
			writeTestFile(t, root, "nested/private", "secret")
			writeTestFile(t, root, "delete-first", "original")
			writeTestFile(t, remote, policy, "private\nother\n")
			old, next := freezeTestDeployment(t, root), freezeTestDeployment(t, remote)
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.sourceFileOps = ops
			backup := filepath.Join(root, syncBackupPath(policy))
			if err := s.StagePull(remote, SyncState{old.Digest(), 1}, SyncState{next.Digest(), 1}, []byte("binding")); err != nil {
				t.Fatal(err)
			}
			if scenario == "missing journal" {
				s.Journal.State = "applying"
				if err := os.Remove(filepath.Join(s.Area, "journal.json")); err != nil {
					t.Fatal(err)
				}
				if err := s.FinishPull(); !errors.Is(err, ErrSyncLocalChanged) || freezeTestDeployment(t, root).Digest() != old.Digest() {
					t.Fatal("unfenced application admitted", err)
				}
				return
			}
			s.renameOriginal = func(from *os.File, name string, to *os.File, target string, expected os.FileInfo) error {
				if scenario == "unsupported mount" && strings.HasPrefix(name, ".airlock-exchange-") && filepath.Base(from.Name()) == "nested" {
					return errors.ErrUnsupported
				}
				if name == ".gitignore" && scenario == "occupied backup" {
					writeTestFile(t, root, syncBackupPath(policy), "racing edit")
				}
				if err := ops.renameOriginal(from, name, to, target, expected); err != nil {
					return err
				}
				if name == ".gitignore" {
					switch scenario {
					case "same bytes occupant":
						writeTestFile(t, root, policy, "private\nother\n")
					case "changed backup":
						writeTestFile(t, root, syncBackupPath(policy), "racing edit")
					case "unexpected exchange evidence":
						writeTestFile(t, root, syncBackupPath(policy)+".next", "racing edit")
					}
				}
				return nil
			}
			if err := s.FinishPull(); err == nil {
				t.Fatal("ambiguous receipt accepted")
			}
			if scenario == "unsupported mount" {
				if s.Journal.State != "staged" || freezeTestDeployment(t, root).Digest() != old.Digest() {
					t.Fatal("source changed before all probes passed")
				}
				return
			}
			s.sourceFileOps = ops
			if err := s.FinishPull(); err == nil || s.Journal.State != "applying" {
				t.Fatal("recovery advanced with ambiguous evidence", err)
			}
			if _, err := os.Stat(filepath.Join(root, ".airlock/local/agent.toml")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("binding advanced", err)
			}
			want := "racing edit"
			switch scenario {
			case "same bytes occupant":
				backup, want = filepath.Join(root, policy), "private\nother\n"
			case "unexpected exchange evidence":
				backup += ".next"
			}
			if data, err := os.ReadFile(backup); err != nil || string(data) != want {
				t.Fatal("racing evidence lost", err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "nested/private")); err != nil || string(data) != "secret" {
				t.Fatal("lost private file", err)
			}
		})
	}
}

func testMergeBackupBarriers(t *testing.T, ops sourceFileOps) {
	root, remote := t.TempDir(), t.TempDir()
	const policy = "nested/.gitignore"
	writeTestFile(t, root, policy, "private/\n")
	writeTestFile(t, root, "nested/private/.gitignore", "[z-a]\n")
	writeTestFile(t, remote, policy, "private/\nother/\n")
	target := freezeTestDeployment(t, remote).Digest()
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceFileOps = ops
	if err := s.Begin("merge", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, target); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(root, syncBackupPath(policy))
	destination := filepath.Join(root, policy)
	stop := errors.New("stop after both parent barriers")
	flushed := make(map[string]bool)
	err = s.apply(func(f *os.File) error {
		if err := fileBarrier(f); err != nil {
			return err
		}
		if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
			return nil
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		for _, name := range []string{backup, filepath.Dir(backup), filepath.Dir(destination)} {
			want, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(info, want) {
				flushed[name] = true
			}
		}
		if len(flushed) == 3 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || s.Journal.State != "applying" {
		t.Fatal("publication preceded durable backup", flushed, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	recovery, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer recovery.Close()
	recovery.sourceFileOps = ops
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opening the operation replayed a backup-only interruption")
	}
	if err := recovery.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	if err := recovery.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if freezeTestDeployment(t, root).Digest() != target {
		t.Fatal("incorrect recovered merge")
	}
	if data, err := os.ReadFile(filepath.Join(root, "nested/private/.gitignore")); err != nil || string(data) != "[z-a]\n" {
		t.Fatal("private policy changed", err)
	}
}
