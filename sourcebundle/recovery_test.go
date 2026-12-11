package sourcebundle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestRecoveryExecutableBoundedLifecycle(t *testing.T) {
	root, source, merged := t.TempDir(), filepath.Join(t.TempDir(), "cli"), t.TempDir()
	if err := os.WriteFile(source, []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "value", "original")
	writeTestFile(t, merged, "value", "merged")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 3; i++ {
		if err := s.RetainExecutable(source); err != nil {
			t.Fatal(err)
		}
		if err := s.RetainExecutable(source); err != nil {
			t.Fatal("exact copy not reused", err)
		}
		if err := s.Begin(uuid.NewString(), json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ValidateRecoveryExecutable(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := s.RetainForRestart(); err != nil {
				t.Fatal(err)
			}
			if err := s.RetainExecutable(source); err != nil {
				t.Fatal("restart could not reuse exact executable", err)
			}
			if err := s.Begin(uuid.NewString(), json.RawMessage(`{}`)); err != nil {
				t.Fatal(err)
			}
		}
		copies := 0
		if err := filepath.WalkDir(s.Area, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && entry.Name() == recoveryBinaryName() {
				copies++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if copies != 1 {
			t.Fatalf("retained %d executable copies", copies)
		}
		if err := s.SaveResponse(json.RawMessage(`{}`)); err != nil {
			t.Fatal(err)
		}
		state, err := Digest(merged)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StageResult(merged, state); err != nil {
			t.Fatal(err)
		}
		if err := s.CommitBinding([]byte("binding")); err != nil {
			t.Fatal(err)
		}
		if err := s.Cleanup(); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{recoveryBinaryName(), "executable.json", "journal.json"} {
			if _, err := os.Stat(filepath.Join(s.Area, name)); !os.IsNotExist(err) {
				t.Fatal("completed operation retained executable or journal", name, err)
			}
		}
	}
}

func TestRecoveryExecutableMismatchPreservesData(t *testing.T) {
	root, source := t.TempDir(), filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(source, []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "value", "original")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RetainExecutable(source); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(uuid.NewString(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.RecoveryExecutablePath(), []byte("changed user bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ValidateRecoveryExecutable(); err == nil {
		t.Fatal("changed executable accepted")
	}
	if err := s.RetainExecutable(source); err == nil {
		t.Fatal("mismatched executable replaced")
	}
	if body, err := os.ReadFile(s.RecoveryExecutablePath()); err != nil || string(body) != "changed user bytes" {
		t.Fatal("mismatched bytes discarded", err)
	}
	if err := os.WriteFile(s.RecoveryExecutablePath(), []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse(json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	merged := t.TempDir()
	writeTestFile(t, merged, "value", "merged")
	state, err := Digest(merged)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(merged, state); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.RecoveryExecutablePath(), []byte("late executable edit"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(); err == nil {
		t.Fatal("integrity mismatch permitted destructive cleanup")
	}
	if body, err := os.ReadFile(filepath.Join(s.Area, "input/value")); err != nil || string(body) != "original" {
		t.Fatal("integrity mismatch discarded originals", err)
	}
}

func TestRecoveryExecutableCleanupInterruption(t *testing.T) {
	root, image, merged := t.TempDir(), filepath.Join(t.TempDir(), "cli"), t.TempDir()
	if err := os.WriteFile(image, []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "value", "original")
	writeTestFile(t, merged, "value", "merged")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RetainExecutable(image); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(uuid.NewString(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse(json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(merged)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(merged, state); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	// Simulate completed, verified data removal and a crash after unlinking
	// the executable but before removing its descriptor and completion journal.
	for _, name := range []string{"input", "result", "backup"} {
		if err := s.fsRoot.RemoveAll(filepath.Join(".airlock/local/source-sync", name)); err != nil {
			t.Fatal(err)
		}
	}
	s.Journal.State = "executable_cleanup"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.RecoveryExecutablePath()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Cleanup(); err != nil {
		t.Fatal("completion cleanup did not resume", err)
	}
}

func TestRecoveryExecutableOrphanPreparation(t *testing.T) {
	root, image := t.TempDir(), filepath.Join(t.TempDir(), "cli")
	if err := os.WriteFile(image, []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Complete copy with no descriptor: the preparation commit did not happen.
	if err := os.WriteFile(s.RecoveryExecutablePath(), []byte("exact executable bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.RetainExecutable(image); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ValidateRecoveryExecutable(); err != nil {
		t.Fatal(err)
	}
	if err := s.CleanupUnstartedExecutable(); err != nil {
		t.Fatal(err)
	}
}
