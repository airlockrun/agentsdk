package sourcebundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSourceSyncResolutionBindingContinuation(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%v", hosted), func(t *testing.T) {
			session := ""
			if hosted {
				session = "hosted-session"
			}
			t.Setenv("AIRLOCK_DEVELOPMENT_SESSION", session)
			for _, scenario := range []string{"original binding", "final binding", "unrelated binding", "no completed receipt", "wrong result", "changed workspace", "wrong phase", "empty final binding", "initial preparation"} {
				t.Run(scenario, func(t *testing.T) {
					root, proposal := t.TempDir(), t.TempDir()
					writeTestFile(t, root, "value", "original")
					writeTestFile(t, root, ".airlock/local/agent.toml", "original binding")
					writeTestFile(t, proposal, "value", "proposal")
					s, err := OpenSourceSync(root)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { s.Close() }()
					state, err := Digest(proposal)
					if err != nil {
						t.Fatal(err)
					}
					for _, step := range []func() error{
						func() error { return s.Begin("parent", []byte(`{}`)) },
						func() error { return s.SaveResponse([]byte(`{}`)) },
						func() error { return s.StageResult(proposal, state) },
						s.Apply,
					} {
						if err := step(); err != nil {
							t.Fatal(err)
						}
					}
					writeTestFile(t, root, "value", "resolved")
					if err := s.BeginResolution("child", []byte(`{"child":true}`)); err != nil {
						t.Fatal(err)
					}
					response := []byte(`{"completed":true}`)
					if err := s.FinishResolution(response, s.Journal.ResolutionState); err != nil {
						t.Fatal(err)
					}
					if hosted {
						if err := s.RecordNativeAdoption(strings.Repeat("b", 40)); err != nil {
							t.Fatal(err)
						}
					}
					s.Journal.NewBinding = []byte("exact final binding")
					if scenario != "original binding" {
						writeTestFile(t, root, ".airlock/local/agent.toml", string(s.Journal.NewBinding))
					}
					switch scenario {
					case "unrelated binding":
						writeTestFile(t, root, ".airlock/local/agent.toml", "unrelated binding")
					case "no completed receipt":
						s.Journal.ResolutionResponse = nil
					case "wrong result":
						s.Journal.Result = s.Journal.InputState
					case "changed workspace":
						writeTestFile(t, root, "value", "late edit")
					case "wrong phase":
						s.Journal.State = "staged"
					case "empty final binding":
						s.Journal.NewBinding = nil
					case "initial preparation":
						s.Journal.ResolutionID = ""
						s.Journal.ResolutionRequest, s.Journal.ResolutionResponse = nil, nil
						s.Journal.ResolutionState = ""
					}
					if err := s.save(); err != nil {
						t.Fatal(err)
					}
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					s, err = OpenSourceSync(root)
					if err != nil {
						t.Fatal(err)
					}
					before, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
					if err != nil {
						t.Fatal(err)
					}
					allow := scenario == "original binding" || scenario == "final binding"
					for _, step := range []struct {
						name string
						run  func() error
					}{
						{"begin", func() error { return s.BeginResolution("child", []byte(`{"child":true}`)) }},
						{"finish", func() error { return s.FinishResolution(response, s.Journal.ResolutionState) }},
					} {
						err := step.run()
						if (err == nil) != allow {
							t.Fatalf("%s continuation decision: %v", step.name, err)
						}
					}
					if allow {
						for _, retire := range []func() error{s.RetainForRestart, s.RetainResolutionForRestart} {
							if err := retire(); err == nil || !strings.Contains(err.Error(), "completed source resolution") {
								t.Fatal("completed resolution permitted restart", err)
							}
						}
						after, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
						if err != nil || !bytes.Equal(before, after) {
							t.Fatal("rejected restart changed completed receipt", err)
						}
						if err := s.CommitBinding(s.Journal.NewBinding); err != nil {
							t.Fatal(err)
						}
						if err := s.Cleanup(); err != nil {
							t.Fatal(err)
						}
						data, err := os.ReadFile(filepath.Join(root, ".airlock/local/agent.toml"))
						if err != nil || string(data) != "exact final binding" {
							t.Fatal("final binding changed", err)
						}
					} else {
						after, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
						if err != nil || !bytes.Equal(before, after) {
							t.Fatal("rejected continuation changed journal", err)
						}
						if _, err := os.Stat(filepath.Join(s.Area, "input/value")); err != nil {
							t.Fatal("rejected continuation lost originals", err)
						}
					}
				})
			}
		})
	}
}

func TestSourceSyncCleanupRecovery(t *testing.T) {
	for _, modified := range []bool{false, true} {
		t.Run(fmt.Sprint(modified), func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			writeTestFile(t, root, "value", "original")
			writeTestFile(t, remote, "value", "merged")
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Begin("operation", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := s.SaveResponse([]byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			state, err := Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.StageResult(remote, state); err != nil {
				t.Fatal(err)
			}
			if err := s.CommitBinding([]byte("binding")); err != nil {
				t.Fatal(err)
			}
			s.Journal.CleanupFiles = make(map[string]string)
			if _, err := s.walkCleanupFiles(func(path string, _ fs.DirEntry) error {
				fingerprint, err := s.sourceFingerprint(path)
				s.Journal.CleanupFiles[path] = fingerprint
				return err
			}); err != nil {
				t.Fatal(err)
			}
			s.Journal.State = "cleaning"
			if err := s.save(); err != nil {
				t.Fatal(err)
			}
			// Simulate a crash after the first original's verified removal.
			if err := s.fsRoot.Remove(".airlock/local/source-sync/input/value"); err != nil {
				t.Fatal(err)
			}
			if modified {
				writeTestFile(t, s.Area, "backup/unrecognized", "late user data")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			err = s.Cleanup()
			if modified {
				if !errors.Is(err, ErrSyncLocalChanged) {
					t.Fatal("unexpected recovery data discarded", err)
				}
				data, err := os.ReadFile(filepath.Join(s.Area, "backup/unrecognized"))
				if err != nil || string(data) != "late user data" {
					t.Fatal("late data lost", err)
				}
			} else if err != nil {
				t.Fatal("cleanup did not resume", err)
			}
		})
	}
}

func TestSourceSyncCrashBetweenBackupAndInstall(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "go.mod", "module original\n")
	writeTestFile(t, remote, "go.mod", "module reconciled\n")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, state); err != nil {
		t.Fatal(err)
	}
	s.Journal.State = "applying"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("go.mod"))
	backup := filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))
	if err := os.MkdirAll(filepath.Dir(backup), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "go.mod"), backup); err != nil {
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
	if err := s.Apply(); err != nil {
		t.Fatal("resume lost original/install position", err)
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != "module original\n" {
		t.Fatal("original backup lost", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "go.mod")); err != nil || string(data) != "module reconciled\n" {
		t.Fatal("result not resumed", err)
	}
	if err := s.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	// An editor holding the original inode can finish after source installation.
	// Cleanup must preserve that late write instead of discarding the backup.
	if err := os.WriteFile(backup, []byte("late editor bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(); !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatal("late backup write discarded", err)
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != "late editor bytes" {
		t.Fatal("late write lost", err)
	}
}

func TestSourceSyncApplyAndRecovery(t *testing.T) {
	for _, phase := range []string{"fresh", "after backup", "after install", "binding committed", "local edit", "ignored collision", "symlink collision"} {
		t.Run(phase, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			writeTestFile(t, root, "go.mod", "module test\n")
			writeTestFile(t, root, "value.txt", "original\n")
			writeTestFile(t, root, "deleted.txt", "delete me\n")
			writeTestFile(t, root, ".gitignore", "ignored.txt\n")
			writeTestFile(t, root, ".airlock/local/agent.toml", "original binding")
			writeTestFile(t, remote, "go.mod", "module test\n")
			writeTestFile(t, remote, "value.txt", "merged\n")
			writeTestFile(t, remote, "added.txt", "added\n")
			writeTestFile(t, remote, ".gitignore", "ignored.txt\n")
			if phase == "ignored collision" || phase == "symlink collision" {
				writeTestFile(t, remote, ".gitignore", "")
				writeTestFile(t, remote, "ignored.txt", "remote\n")
				if phase == "ignored collision" {
					writeTestFile(t, root, "ignored.txt", "private local\n")
				} else {
					outside := filepath.Join(t.TempDir(), "outside")
					if err := os.WriteFile(outside, []byte("private local\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, filepath.Join(root, "ignored.txt")); err != nil {
						t.Fatal(err)
					}
				}
			}
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Begin("operation", []byte(`{"request":"identity"}`)); err != nil {
				t.Fatal(err)
			}
			if err := s.SaveResponse([]byte(`{"operationId":"operation"}`)); err != nil {
				t.Fatal(err)
			}
			state, err := Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.StageResult(remote, state); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "local edit":
				writeTestFile(t, root, "value.txt", "late edit\n")
			case "after backup", "after install":
				s.Journal.State = "applying"
				if err := s.save(); err != nil {
					t.Fatal(err)
				}
				if phase == "after install" {
					for _, path := range s.Journal.Paths {
						if err := s.applyPath(path, fileBarrier); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					// Simulate an interrupted first deletion with its original
					// already durable in backup, before any result is installed.
					if err := s.applyPath(s.Journal.Paths[0], fileBarrier); err != nil {
						t.Fatal(err)
					}
				}
			case "binding committed":
				if err := s.CommitBinding([]byte("merged binding")); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			err = s.Apply()
			if phase == "local edit" || phase == "ignored collision" || phase == "symlink collision" {
				if err == nil {
					t.Fatal("unexpected local content overwritten")
				}
				path, want := "value.txt", "late edit\n"
				if phase != "local edit" {
					path, want = "ignored.txt", "private local\n"
				}
				data, readErr := os.ReadFile(filepath.Join(root, path))
				if readErr != nil || string(data) != want {
					t.Fatal("lost local bytes", readErr)
				}
				if err := s.Cleanup(); err == nil {
					t.Fatal("cleaned unresolved recovery data")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CommitBinding([]byte("merged binding")); err != nil {
				t.Fatal(err)
			}
			actual, err := Digest(root)
			if err != nil || actual != state {
				t.Fatal("result does not match complete remote snapshot", err)
			}
			if err := s.Cleanup(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(s.Area, "journal.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("journal not cleaned", err)
			}
		})
	}
}

func TestStageSourceReadPublication(t *testing.T) {
	dir := t.TempDir()
	published := false
	err := StageSourceRead(dir, func() error {
		writer, err := OpenSourceSync(dir)
		if err != nil {
			t.Fatal(err)
		}
		return writer.Close()
	}, func() error {
		published = true
		return nil
	})
	if err == nil || published {
		t.Fatalf("first writer did not invalidate staged output: %v", err)
	}
	denied := func() error { t.Fatal("competing command admitted"); return nil }
	check := func() error { return nil }
	err = WithSourceBuild(dir, check, func() error {
		if WithSourceBuild(dir, check, denied) == nil || WithSourceRead(dir, denied) == nil {
			t.Fatal("build did not exclude other generators and reviews")
		}
		return StageSourceRead(dir, func() error { return nil }, func() error {
			if writer, err := OpenSourceSync(dir); err == nil {
				writer.Close()
				t.Fatal("writer entered during publication")
			}
			published = true
			return nil
		})
	})
	if err != nil || !published {
		t.Fatalf("nested stage: %v", err)
	}
}

func TestSourceReadCaptureIdentity(t *testing.T) {
	for _, scenario := range []string{"absent", "first writer", "replace root", "replace lock", "symlink lock", "symlink parent"} {
		t.Run(scenario, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "workspace")
			writeTestFile(t, dir, "go.mod", "module fixture\n")
			lock := filepath.Join(dir, ".airlock/local/source-sync/lock")
			switch scenario {
			case "replace lock", "symlink lock":
				writeTestFile(t, dir, ".airlock/local/source-sync/lock", "")
				if scenario == "symlink lock" {
					if err := os.Remove(lock); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(filepath.Join(dir, "go.mod"), lock); err != nil {
						t.Skip(err)
					}
				}
			case "symlink parent":
				if err := os.Symlink(t.TempDir(), filepath.Join(dir, ".airlock")); err != nil {
					t.Skip(err)
				}
			}
			private := errors.New("private capture error")
			called := false
			err := WithSourceRead(dir, func() error {
				called = true
				switch scenario {
				case "first writer":
					writer, err := OpenSourceSync(dir)
					if err != nil {
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				case "replace root":
					if err := os.Rename(dir, dir+"-old"); err != nil {
						t.Skip(err)
					}
					writeTestFile(t, dir, "go.mod", "module fixture\n")
				case "replace lock":
					if err := os.Rename(lock, lock+"-old"); err != nil {
						t.Skip(err)
					}
					writeTestFile(t, dir, ".airlock/local/source-sync/lock", "")
				}
				return private
			})
			if scenario == "absent" {
				if _, statErr := os.Lstat(filepath.Join(dir, ".airlock")); !os.IsNotExist(statErr) || err != private {
					t.Fatalf("read changed workspace or suppressed stable error: %v %v", statErr, err)
				}
				return
			}
			if err == nil || errors.Is(err, private) || strings.Contains(err.Error(), private.Error()) || called == strings.HasPrefix(scenario, "symlink") {
				t.Fatalf("invalid capture: called=%v err=%v", called, err)
			}
		})
	}
}

func TestSourceSyncExactIdentityAndLock(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "value", "source")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := OpenSourceSync(root); err == nil {
		t.Fatal("second CLI writer acquired operation")
	}
	request := []byte(`{"base":"retained"}`)
	if err := s.Begin("same-operation", request); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin("same-operation", request); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin("same-operation", []byte(`{"base":"other"}`)); err == nil {
		t.Fatal("changed request accepted")
	}
	if err := s.Begin("new-operation", request); err == nil {
		t.Fatal("unresolved operation replaced")
	}
}

func TestSourceSyncCaseCollisionPreflight(t *testing.T) {
	// Manifest validation must exercise both spellings even on a filesystem
	// that cannot represent the adversarial pair as distinct directory entries.
	for _, test := range []struct {
		name  string
		paths map[string]string
		valid bool
	}{
		{"distinct", map[string]string{"upper/a": "a", "upper/b": "b"}, true},
		{"ancestor collision", map[string]string{"Upper/a": "a", "upper/b": "b"}, false},
		{"file collision", map[string]string{"value": "a", "VALUE": "b"}, false},
		{"Git alias", map[string]string{".GIT/config": "a"}, false},
		{"local metadata alias", map[string]string{".AIRLOCK/local/value": "a"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateSyncResultPaths(test.paths); (err == nil) != test.valid {
				t.Fatalf("manifest validation: %v", err)
			}
		})
	}
}

func TestSourceSyncRejectsMetadataAliases(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "retained", "original")
	writeTestFile(t, root, ".git/config", "private Git metadata")
	writeTestFile(t, remote, ".GIT/new-file", "not source")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, state); err == nil {
		t.Fatal("metadata alias entered apply plan")
	}
	if body, err := os.ReadFile(filepath.Join(root, ".git/config")); err != nil || string(body) != "private Git metadata" {
		t.Fatal("metadata changed", err)
	}
}

func TestSourceSyncFileDirectoryTransitions(t *testing.T) {
	for _, name := range []string{"file to directory", "directory to file", "untracked collision", "late ignored collision", "resume"} {
		t.Run(name, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			if name == "file to directory" {
				writeTestFile(t, root, "entry", "original")
				writeTestFile(t, remote, "entry/nested", "merged")
			} else {
				writeTestFile(t, root, "entry/nested", "original")
				writeTestFile(t, remote, "entry", "merged")
			}
			writeTestFile(t, root, ".gitignore", "*.ignored\n")
			writeTestFile(t, remote, ".gitignore", "*.ignored\n")
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Begin("operation", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			if err := s.SaveResponse([]byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			state, err := Digest(remote)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.StageResult(remote, state); err != nil {
				t.Fatal(err)
			}
			if name == "untracked collision" {
				writeTestFile(t, root, "entry/private.ignored", "private")
			}
			if name == "resume" || name == "late ignored collision" {
				s.Journal.State = "applying"
				if err := s.save(); err != nil {
					t.Fatal(err)
				}
				if err := s.applyPath(s.Journal.Paths[0], fileBarrier); err != nil {
					t.Fatal(err)
				}
				if name == "late ignored collision" {
					writeTestFile(t, root, "entry/private.ignored", "private")
				}
			}
			err = s.Apply()
			if strings.Contains(name, "collision") {
				if err == nil {
					t.Fatal("untracked directory contents overwritten")
				}
				if data, err := os.ReadFile(filepath.Join(root, "entry/private.ignored")); err != nil || string(data) != "private" {
					t.Fatal("private bytes lost", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(); err != nil {
				t.Fatal("completed transition replay", err)
			}
			if err := s.CommitBinding([]byte("binding")); err != nil {
				t.Fatal(err)
			}
			if err := s.Cleanup(); err != nil {
				t.Fatal(err)
			}
			got, err := Digest(root)
			if err != nil || got != state {
				t.Fatal("transition differs", err)
			}
		})
	}
}

func TestSourceSyncRetainedRestart(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "source", "original")
	writeTestFile(t, remote, "source", "merged")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, state); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "source", "new local edit")
	if err := s.Apply(); !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatal(err)
	}
	if err := s.RetainForRestart(); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("operation"))
	retained := filepath.Join(s.Area, "retained", hex.EncodeToString(key[:]))
	if data, err := os.ReadFile(filepath.Join(retained, "input/source")); err != nil || string(data) != "original" {
		t.Fatal("original restart data lost", err)
	}
	if err := s.Begin("new-operation", []byte(`{"fresh":true}`)); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(s.Area, "input/source")); err != nil || string(data) != "new local edit" {
		t.Fatal("restart discarded current source", err)
	}
	s.Journal.State = "applying"
	if err := s.RetainForRestart(); err == nil {
		t.Fatal("partial apply reset")
	}
}

func TestSourceSyncFullyAppliedUnboundRestartPreservesEdits(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "source", "original")
	writeTestFile(t, remote, "source", "conflict proposal")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, state); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "source", "explicitly resolved after expiry")
	if err := s.RetainForRestart(); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin("fresh-operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(s.Area, "input/source")); err != nil || string(got) != "explicitly resolved after expiry" {
		t.Fatal("fresh input discarded resolved edits", err)
	}
	key := sha256.Sum256([]byte("operation"))
	if got, err := os.ReadFile(filepath.Join(s.Area, "retained", hex.EncodeToString(key[:]), "input/source")); err != nil || string(got) != "original" {
		t.Fatal("retirement discarded originals", err)
	}
}

func TestSourceSyncInterruptedStaging(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "a", "original a")
	writeTestFile(t, root, "b", "original b")
	writeTestFile(t, remote, "a", "merged a")
	writeTestFile(t, remote, "b", "merged b")
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	// An interrupted staging copy has a complete subset, not an apply receipt.
	writeTestFile(t, s.Area, "result/a", "merged a")
	state, err := Digest(remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, state); err != nil {
		t.Fatal("staging subset did not resume", err)
	}
	writeTestFile(t, s.Area, "input/unexpected.ignored", "user data")
	if err := s.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(); err == nil {
		t.Fatal("unknown staged input cleaned")
	}
}

func TestSourceSyncPreparingRecovery(t *testing.T) {
	for _, torn := range []bool{false, true} {
		t.Run(fmt.Sprint(torn), func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, root, "a", "original a")
			writeTestFile(t, root, "b", "original b")
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Begin("operation", []byte(`{}`)); err != nil {
				t.Fatal(err)
			}
			s.Journal.State = "preparing"
			if err := s.save(); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(s.Area, "input/b")); err != nil {
				t.Fatal(err)
			}
			if torn {
				writeTestFile(t, s.Area, "input/a", "partial or user-edited bytes")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			err = s.Begin("operation", []byte(`{}`))
			if torn {
				if !errors.Is(err, ErrSyncLocalChanged) {
					t.Fatal("torn staging overwritten", err)
				}
				if err := s.RetainForRestart(); err != nil {
					t.Fatal(err)
				}
				key := sha256.Sum256([]byte("operation"))
				data, err := os.ReadFile(filepath.Join(s.Area, "retained", hex.EncodeToString(key[:]), "input/a"))
				if err != nil || string(data) != "partial or user-edited bytes" {
					t.Fatal("torn/user-edited stage lost", err)
				}
			} else if err != nil || s.Journal.State != "prepared" {
				t.Fatal("preparation did not resume", err)
			}
		})
	}
}
