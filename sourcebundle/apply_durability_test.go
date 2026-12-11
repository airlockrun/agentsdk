package sourcebundle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func applyDurabilityFixture(t *testing.T, scenario string) *SourceSync {
	t.Helper()
	root, result := t.TempDir(), t.TempDir()
	writeTestFile(t, root, "unchanged", "retained")
	writeTestFile(t, result, "unchanged", "retained")
	kind := strings.TrimPrefix(scenario, "fresh ")
	switch kind {
	case "new parents":
		writeTestFile(t, result, "nested/deep/added", "new data")
	case "installed", "replaced parent":
		writeTestFile(t, root, "nested/unchanged", "original")
		writeTestFile(t, result, "nested/unchanged", "original")
		writeTestFile(t, result, "nested/added", "new data")
	case "replacement", "backup":
		writeTestFile(t, root, "nested/value", "original")
		writeTestFile(t, result, "nested/value", "merged")
	case "deletion":
		writeTestFile(t, root, "nested/value", "original")
	case "directory to file", "removed directories":
		writeTestFile(t, root, "tree/deep/value", "original")
		writeTestFile(t, result, "tree", "merged")
	case "file to directory":
		writeTestFile(t, root, "tree", "original")
		writeTestFile(t, result, "tree/deep/value", "merged")
	default:
		t.Fatal("unknown fixture", scenario)
	}
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := s.Begin("apply-barrier-operation", json.RawMessage(`{"fixture":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveResponse(json.RawMessage(`{"fixture":true}`)); err != nil {
		t.Fatal(err)
	}
	state, err := Digest(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(result, state); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(scenario, "fresh ") {
		return s
	}
	// Controlled process-interruption state: mutation is visible, but none of
	// the data/name barriers following the rename/link are assumed completed.
	s.Journal.State = "applying"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	for _, path := range s.Journal.Paths {
		if path.Old != "" {
			key := sha256.Sum256([]byte(path.Path))
			backup := filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))
			if err := os.MkdirAll(filepath.Dir(backup), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(root, filepath.FromSlash(path.Path)), backup); err != nil {
				t.Fatal(err)
			}
		}
	}
	if scenario == "directory to file" || scenario == "removed directories" {
		for _, path := range []string{"tree/deep", "tree"} {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(path))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if scenario != "new parents" && scenario != "backup" && scenario != "removed directories" {
		for _, path := range s.Journal.Paths {
			if path.New == "" {
				continue
			}
			destination := filepath.Join(root, filepath.FromSlash(path.Path))
			if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(filepath.Join(s.Area, "result", filepath.FromSlash(path.Path)), destination); err != nil {
				t.Fatal(err)
			}
		}
	}
	if scenario == "replaced parent" {
		if err := os.Rename(filepath.Join(root, "nested"), filepath.Join(root, ".airlock/local/replaced-parent")); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, root, "nested/unchanged", "original")
		writeTestFile(t, root, "nested/added", "new data")
	}
	return s
}

func applyBarrierTrace(t *testing.T, s *SourceSync, fail int) (*[]string, func(*os.File) error, error) {
	t.Helper()
	trace := new([]string)
	injected := errors.New("apply durability barrier failure")
	return trace, func(file *os.File) error {
		rel, err := filepath.Rel(s.Root, file.Name())
		if err != nil {
			t.Fatal(err)
		}
		*trace = append(*trace, filepath.ToSlash(rel))
		if fail > 0 && len(*trace) == fail {
			return injected
		}
		return fileBarrier(file)
	}, injected
}

func TestApplyRetryDurability(t *testing.T) {
	for _, scenario := range []string{"new parents", "installed", "replaced parent", "replacement", "backup", "deletion", "directory to file", "removed directories", "file to directory", "fresh replacement", "fresh deletion", "fresh directory to file", "fresh file to directory"} {
		t.Run(scenario, func(t *testing.T) {
			s := applyDurabilityFixture(t, scenario)
			trace, barrier, _ := applyBarrierTrace(t, s, 0)
			if err := s.apply(barrier); err != nil {
				t.Fatal(err)
			}
			if len(*trace) == 0 {
				t.Fatal("apply omitted durability barriers")
			}
			if scenario == "installed" || scenario == "replaced parent" {
				assertBarrierSubsequence(t, *trace, []string{"nested/added", "nested", "."})
			}
			if scenario == "backup" || scenario == "deletion" || scenario == "replacement" {
				key := sha256.Sum256([]byte("nested/value"))
				assertBarrierSubsequence(t, *trace, []string{".airlock/local/source-sync/backup/" + hex.EncodeToString(key[:]), ".airlock/local/source-sync/backup", "nested", "."})
			}
			for index := range *trace {
				t.Run(strconv.Itoa(index+1), func(t *testing.T) {
					s := applyDurabilityFixture(t, scenario)
					actual, barrier, injected := applyBarrierTrace(t, s, index+1)
					if err := s.commitBinding([]byte("verified binding"), barrier); !errors.Is(err, injected) {
						t.Fatalf("barrier failure not returned: %v", err)
					}
					if !reflect.DeepEqual(*actual, (*trace)[:index+1]) {
						t.Fatalf("barrier order %v, want %v", *actual, (*trace)[:index+1])
					}
					var durable SyncJournal
					raw, err := os.ReadFile(filepath.Join(s.Area, "journal.json"))
					if err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal(raw, &durable); err != nil {
						t.Fatal(err)
					}
					if durable.State != "applying" || len(durable.NewBinding) != 0 {
						t.Fatalf("failed barrier advanced receipt: %+v", durable)
					}
					if !s.bindingMatches(s.Journal.Binding) {
						t.Fatal("failed barrier advanced binding")
					}
					if state, err := Digest(filepath.Join(s.Area, "input")); err != nil || state != s.Journal.InputState {
						t.Fatal("failed barrier lost original snapshot", err)
					}
					if err := s.CommitBinding([]byte("verified binding")); err != nil {
						t.Fatal("explicit retry", err)
					}
					if err := s.Cleanup(); err != nil {
						t.Fatal("verified completion cleanup", err)
					}
					if scenario == "replaced parent" {
						if data, err := os.ReadFile(filepath.Join(s.Root, ".airlock/local/replaced-parent/unchanged")); err != nil || string(data) != "original" {
							t.Fatal("unexplained replaced directory lost", err)
						}
					}
				})
			}
		})
	}
}

func assertBarrierSubsequence(t *testing.T, trace, want []string) {
	t.Helper()
	index := 0
	for _, path := range trace {
		if index < len(want) && path == want[index] {
			index++
		}
	}
	if index != len(want) {
		t.Fatalf("barriers %v do not contain ordered %v", trace, want)
	}
}

func TestFinalWorkspaceDurability(t *testing.T) {
	for _, phase := range []string{"files_applied", "complete", "cleaning", "resolution"} {
		t.Run(phase, func(t *testing.T) {
			prepare := func(t *testing.T) *SourceSync {
				s := applyDurabilityFixture(t, "installed")
				if err := s.Apply(); err != nil {
					t.Fatal(err)
				}
				if phase == "complete" || phase == "cleaning" {
					if err := s.CommitBinding([]byte("verified binding")); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "resolution" {
					writeTestFile(t, s.Root, "nested/added", "explicit resolution")
					state, err := Digest(s.Root)
					if err != nil {
						t.Fatal(err)
					}
					s.Journal.ResolutionID = "resolution-operation"
					s.Journal.ResolutionState = state
				}
				if phase == "cleaning" {
					s.Journal.CleanupFiles = make(map[string]string)
					if _, err := s.walkCleanupFiles(func(path string, _ os.DirEntry) error {
						fingerprint, err := s.sourceFingerprint(path)
						s.Journal.CleanupFiles[path] = fingerprint
						return err
					}); err != nil {
						t.Fatal(err)
					}
					s.Journal.State = "cleaning"
				}
				if err := s.save(); err != nil {
					t.Fatal(err)
				}
				return s
			}
			invoke := func(s *SourceSync, barrier func(*os.File) error) error {
				switch phase {
				case "files_applied":
					return s.commitBinding([]byte("verified binding"), barrier)
				case "complete", "cleaning":
					return s.cleanup(barrier)
				case "resolution":
					return s.finishResolution(json.RawMessage(`{"resolved":true}`), s.Journal.ResolutionState, barrier)
				}
				panic("unknown phase")
			}
			s := prepare(t)
			trace, barrier, _ := applyBarrierTrace(t, s, 0)
			if err := invoke(s, barrier); err != nil {
				t.Fatal(err)
			}
			assertBarrierSubsequence(t, *trace, []string{"nested/added", "nested/unchanged", "unchanged", "nested", "."})
			for index := range *trace {
				t.Run(strconv.Itoa(index+1), func(t *testing.T) {
					s := prepare(t)
					_, barrier, injected := applyBarrierTrace(t, s, index+1)
					if err := invoke(s, barrier); !errors.Is(err, injected) {
						t.Fatalf("finalization ignored barrier: %v", err)
					}
					if _, err := os.Stat(filepath.Join(s.Area, "input")); err != nil {
						t.Fatal("finalization discarded originals", err)
					}
					if phase == "files_applied" && len(s.Journal.NewBinding) != 0 {
						t.Fatal("binding advanced before final workspace flush")
					}
					if phase == "resolution" && len(s.Journal.ResolutionResponse) != 0 {
						t.Fatal("resolution advanced before data flush")
					}
					if err := invoke(s, fileBarrier); err != nil {
						t.Fatal("explicit finalization retry", err)
					}
				})
			}
		})
	}
}

func TestApplyBarrierRefusesReplacementIdentity(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(strconv.FormatBool(directory), func(t *testing.T) {
			path := t.TempDir()
			name := filepath.Join(path, "selected")
			if directory {
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(name, []byte("same bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(path)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			original, err := root.Lstat("selected")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(name, name+"-retained"); err != nil {
				t.Fatal(err)
			}
			if directory {
				if err := os.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(name, []byte("same bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			err = syncObjectBarrier(root, "selected", original, func(file *os.File) error { called = true; return fileBarrier(file) })
			if !errors.Is(err, ErrSyncLocalChanged) || called {
				t.Fatalf("barrier redirected to replacement: called=%v error=%v", called, err)
			}
			if _, err := os.Lstat(name + "-retained"); err != nil {
				t.Fatal("original identity lost", err)
			}
		})
	}
}

func TestFinalWorkspaceAuditRetainsLateEdit(t *testing.T) {
	s := applyDurabilityFixture(t, "installed")
	if err := s.CommitBinding([]byte("verified binding")); err != nil {
		t.Fatal(err)
	}
	edited := false
	err := s.cleanup(func(file *os.File) error {
		if err := fileBarrier(file); err != nil {
			return err
		}
		rel, err := filepath.Rel(s.Root, file.Name())
		if err != nil {
			return err
		}
		if filepath.ToSlash(rel) == "unchanged" && !edited {
			edited = true
			return os.WriteFile(filepath.Join(s.Root, "unchanged"), []byte("late user edit"), 0600)
		}
		return nil
	})
	if !edited || !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatalf("late edit not refused: edited=%v error=%v", edited, err)
	}
	if data, err := os.ReadFile(filepath.Join(s.Root, "unchanged")); err != nil || string(data) != "late user edit" {
		t.Fatal("late edit overwritten", err)
	}
	if _, err := os.Stat(filepath.Join(s.Area, "input")); err != nil {
		t.Fatal("late edit discarded originals", err)
	}
}

func TestFinalWorkspaceAuditSourceSelection(t *testing.T) {
	s := applyDurabilityFixture(t, "installed")
	writeTestFile(t, s.Root, ".gitignore", "ignored/\n")
	writeTestFile(t, s.Root, "ignored/user-file", "preserve")
	writeTestFile(t, s.Root, ".git/metadata", "preserve")
	state, err := Digest(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.verifyDurableWorkspace(state, func(file *os.File) error {
		rel, err := filepath.Rel(s.Root, file.Name())
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "ignored") || strings.HasPrefix(rel, ".git/") || strings.HasPrefix(rel, ".airlock/") {
			t.Fatalf("source audit traversed excluded user/metadata path: %s", rel)
		}
		return fileBarrier(file)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestApplyInstalledReplacementRequiresOriginalBackup(t *testing.T) {
	s := applyDurabilityFixture(t, "fresh replacement")
	s.Journal.State = "applying"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.Root, "nested/value")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(s.Area, "result/nested/value"), filepath.Join(s.Root, "nested/value")); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBinding([]byte("verified binding")); !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatalf("installed replacement without backup accepted: %v", err)
	}
	if s.Journal.State != "applying" || len(s.Journal.NewBinding) != 0 {
		t.Fatal("missing backup advanced completion")
	}
	if data, err := os.ReadFile(filepath.Join(s.Area, "input/nested/value")); err != nil || string(data) != "original" {
		t.Fatal("original snapshot lost", err)
	}
}
