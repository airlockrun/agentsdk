package sourcebundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestHistoricalArchiveLiteralBackslash(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("backslash separates paths")
	}
	root, dst := t.TempDir(), t.TempDir()
	const name = `literal\name`
	writeTestFile(t, root, name, "exact bytes")
	var archive bytes.Buffer
	state, err := WriteArchive(&archive, root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ExtractArchiveState(&archive, dst)
	if err != nil || got != state {
		t.Fatal(got, state, err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, name)); err != nil || string(data) != "exact bytes" {
		t.Fatal(string(data), err)
	}
	if _, err := FreezeDeployment(dst); err == nil {
		t.Fatal("deployment accepted a nonportable path")
	}
}

func TestPullDeploymentProtection(t *testing.T) {
	for _, tc := range []struct {
		name, old, next, incoming string
		reject                    bool
	}{
		{"private remains private", "private/\n", "private/\n", "", false},
		{"new exclusion", "", "private/\n", "", false},
		{"policy removed", "private/\n", "", "", true},
		{"file collision", "private/\n", "", "private/token", true},
		{"directory collision", "private/\n", "", "private", true},
		{"newly visible child", "private/token\n", "private/other\n", "", true},
		{"ignored child blocks replacement", "private/token\n", "private/token\n", "private", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			writeTestFile(t, root, "private/token", "local secret")
			writeTestFile(t, root, "a", "original")
			writeTestFile(t, remote, "a", "incoming")
			if tc.old != "" {
				writeTestFile(t, root, ".airlockignore", tc.old)
			}
			if tc.next != "" {
				writeTestFile(t, remote, ".airlockignore", tc.next)
			}
			if tc.incoming != "" {
				writeTestFile(t, remote, tc.incoming, "replace")
			}
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			before, next := freezeTestDeployment(t, root), freezeTestDeployment(t, remote)
			err = s.StagePull(remote, SyncState{before.Digest(), DeploymentVersion}, SyncState{next.Digest(), DeploymentVersion}, []byte("binding"))
			if err == nil {
				err = s.FinishPull()
			}
			if (err != nil) != tc.reject {
				t.Fatalf("rejection=%t err=%v", tc.reject, err)
			}
			if data, err := os.ReadFile(filepath.Join(root, "private/token")); err != nil || string(data) != "local secret" {
				t.Fatal("lost private file", err)
			}
			want := next.Digest()
			if tc.reject {
				want = before.Digest()
			}
			if got := freezeTestDeployment(t, root).Digest(); got != want {
				t.Fatal(got, want)
			}
		})
	}
}

func TestNestedPolicyDoesNotExcludeOwnDirectory(t *testing.T) {
	root, incoming := t.TempDir(), t.TempDir()
	for _, dir := range []string{root, incoming} {
		writeTestFile(t, dir, "sub/.gitignore", "*\n!key\n")
	}
	writeTestFile(t, root, ".airlockignore", "sub/key\n")
	writeTestFile(t, root, "sub/key", "secret")
	writeTestFile(t, incoming, "sub/key", "incoming")
	old, next := freezeTestDeployment(t, root), freezeTestDeployment(t, incoming)
	changes, err := next.Compare(old.Archive(), true)
	if err != nil || len(changes) != 2 || changes[1].Kind != "added" || changes[1].Path != "sub/key" {
		t.Fatal(changes, err)
	}
	if err := os.Remove(filepath.Join(incoming, "sub/key")); err != nil {
		t.Fatal(err)
	}
	without := freezeTestDeployment(t, incoming)
	changes, err = without.Compare(next.Archive(), true)
	if err != nil || len(changes) != 1 || changes[0].Excluded || changes[0].Kind != "deleted" {
		t.Fatal(changes, err)
	}
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.StagePull(incoming, SyncState{old.Digest(), DeploymentVersion}, SyncState{without.Digest(), DeploymentVersion}, []byte("binding"))
	if err == nil || s.Journal.ID != "" {
		t.Fatal("policy removal was not refused before staging")
	}
	if digest := freezeTestDeployment(t, root).Digest(); digest != old.Digest() {
		t.Fatal("private file exposed before pull failed")
	}
}

func TestHistoricalPullToDeployment(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(map[bool]string{false: "refuse exposure", true: "preserve private file"}[keep], func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			writeTestFile(t, root, ".airlockignore", "private/\n")
			writeTestFile(t, root, "private/key", "local bytes")
			writeTestFile(t, remote, "application", "incoming")
			if keep {
				writeTestFile(t, remote, ".airlockignore", "private/\n")
			}
			state, err := Digest(root)
			if err != nil {
				t.Fatal(err)
			}
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			err = s.StagePull(remote, SyncState{state, 0}, SyncState{freezeTestDeployment(t, remote).Digest(), DeploymentVersion}, []byte("binding"))
			if keep {
				if err != nil {
					t.Fatal(err)
				}
				if err := s.FinishPull(); err != nil {
					t.Fatal(err)
				}
			} else if err == nil || s.Journal.ID != "" {
				t.Fatal("format transition admitted private file removal")
			}
			if data, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(data) != "local bytes" {
				t.Fatal("private bytes lost", err)
			}
		})
	}
}

func TestPullRejectsCrossFormatPolicyGap(t *testing.T) {
	root, incoming := t.TempDir(), t.TempDir()
	writeTestFile(t, root, ".airlockignore", "private/\n")
	writeTestFile(t, root, "private/key", "secret")
	writeTestFile(t, root, "obsolete", "unchanged")
	writeTestFile(t, incoming, ".gitignore", "private/\n")
	before := freezeTestDeployment(t, root)
	result, err := Digest(incoming)
	if err != nil {
		t.Fatal(err)
	}
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.StagePull(incoming, SyncState{before.Digest(), 1}, SyncState{result, 0}, []byte("binding"))
	if err == nil || s.Journal.ID != "" || freezeTestDeployment(t, root).Digest() != before.Digest() {
		t.Fatal("unsafe policy handoff was not rejected before staging", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(data) != "secret" {
		t.Fatal("private file changed", err)
	}
}

func TestPullAtomicPolicyEditorRace(t *testing.T) {
	testPolicyEditorRace(t, platformFileOps())
}

func testPolicyEditorRace(t *testing.T, ops sourceFileOps) {
	root, incoming := t.TempDir(), t.TempDir()
	const policy = ".airlockignore"
	const edited = "private/\neditor/\n"
	writeTestFile(t, root, policy, "private/\n")
	writeTestFile(t, root, "private/key", "secret")
	writeTestFile(t, incoming, policy, "private/\nnew/\n")
	old, next := freezeTestDeployment(t, root), freezeTestDeployment(t, incoming)
	s, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceFileOps = ops
	err = s.StagePull(incoming, SyncState{old.Digest(), 1}, SyncState{next.Digest(), 1}, []byte("binding"))
	if s.exchange == nil && s.renameOriginal == nil {
		defer s.Close()
		if !errors.Is(err, errors.ErrUnsupported) || s.Journal.ID != "" {
			t.Fatal("unsupported policy exchange admitted", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(policy))
	trigger := filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))
	pending := filepath.Join(root, policy)
	if s.exchange != nil {
		trigger += ".next"
		pending = trigger
	}
	raced := false
	err = s.apply(func(f *os.File) error {
		// The pending directory barrier follows the last identity check.
		if _, err := os.Stat(trigger); err == nil && !raced {
			raced = true
			writeTestFile(t, root, "editor.tmp", edited)
			if err := os.Rename(filepath.Join(root, "editor.tmp"), filepath.Join(root, policy)); err != nil {
				t.Fatal(err)
			}
		}
		return fileBarrier(f)
	})
	if !raced || !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatal("exchange did not detect the displaced edit", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := OpenSourceSync(root)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	recovered.sourceFileOps = ops
	if err := recovered.FinishPull(); !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatal("recovery accepted a displaced edit", err)
	}
	if data, err := os.ReadFile(pending); err != nil || string(data) != edited {
		t.Fatal("lost displaced editor bytes", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".airlock/local/agent.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("binding published despite displaced edit")
	}
	if err := os.Rename(pending, filepath.Join(root, ".airlock/local/saved-edit")); err != nil {
		t.Fatal(err)
	}
	if err := recovered.FinishPull(); err != nil {
		t.Fatal(err)
	}
}

func TestJournaledPullPolicyRecovery(t *testing.T) {
	testPolicyRecovery(t, platformFileOps())
}

func testPolicyRecovery(t *testing.T, ops sourceFileOps) {
	for _, phase := range []string{"before publication", "after exchange", "after publication", "late edit"} {
		t.Run(phase, func(t *testing.T) {
			root, remote := t.TempDir(), t.TempDir()
			writeTestFile(t, root, ".airlockignore", "private/\n")
			writeTestFile(t, root, "private/key", "private bytes")
			writeTestFile(t, root, "file", "old")
			writeTestFile(t, remote, ".airlockignore", "private/\nother/\n")
			writeTestFile(t, remote, "file", "new")
			old, next := freezeTestDeployment(t, root), freezeTestDeployment(t, remote)
			s, err := OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			s.sourceFileOps = ops
			err = s.StagePull(remote, SyncState{old.Digest(), 1}, SyncState{next.Digest(), 1}, []byte("new binding"))
			if s.exchange == nil && s.renameOriginal == nil {
				defer s.Close()
				if !errors.Is(err, errors.ErrUnsupported) || s.Journal.ID != "" || freezeTestDeployment(t, root).Digest() != old.Digest() {
					t.Fatal("unsupported exchange did not stop before staging", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			stop := errors.New("interrupted")
			err = s.apply(func(f *os.File) error {
				info, err := f.Stat()
				if err != nil {
					return err
				}
				policy, err := os.Stat(filepath.Join(root, ".airlockignore"))
				if errors.Is(err, os.ErrNotExist) && s.renameOriginal != nil {
					original, err := os.Stat(filepath.Join(root, syncBackupPath(".airlockignore")))
					if err != nil {
						t.Fatal("missing both policy and backup", err)
					}
					if phase == "after exchange" && info.IsDir() || phase != "after exchange" && phase != "after publication" && os.SameFile(info, original) {
						return stop
					}
					return fileBarrier(f)
				}
				if err != nil {
					t.Fatal("policy absent during application", err)
				}
				if phase == "after exchange" {
					key := sha256.Sum256([]byte(".airlockignore"))
					backup := filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))
					original, err := os.Stat(backup)
					displaced, pendingErr := os.Stat(backup + ".next")
					if err == nil && pendingErr == nil && os.SameFile(original, displaced) {
						return stop
					}
				} else if !info.IsDir() && os.SameFile(info, policy) {
					data, err := os.ReadFile(filepath.Join(root, ".airlockignore"))
					if err != nil {
						return err
					}
					if (phase == "after publication") == (string(data) == "private/\nother/\n") {
						return stop
					}
				}
				return fileBarrier(f)
			})
			if !errors.Is(err, stop) || s.Journal.State != "applying" {
				t.Fatal(s.Journal.State, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if phase == "late edit" {
				writeTestFile(t, root, ".airlockignore", "private/\nlocal/\n")
			}
			s, err = OpenSourceSync(root)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.sourceFileOps = ops
			if _, err := os.Stat(filepath.Join(root, ".airlock/local/agent.toml")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("binding advanced before recovery")
			}
			if !s.Journal.Pull || s.Journal.State != "applying" {
				t.Fatal("opening a journal replayed the pull")
			}
			err = s.FinishPull()
			if phase == "late edit" {
				if err == nil {
					t.Fatal("late policy edit overwritten")
				}
				if body, err := os.ReadFile(filepath.Join(root, ".airlockignore")); err != nil || string(body) != "private/\nlocal/\n" {
					t.Fatal("late policy edit lost")
				}
			} else if err != nil || freezeTestDeployment(t, root).Digest() != next.Digest() {
				t.Fatal("pull did not recover", err)
			}
			if body, err := os.ReadFile(filepath.Join(root, "private/key")); err != nil || string(body) != "private bytes" {
				t.Fatal("private file lost", err)
			}
		})
	}
}

func TestSyncDeploymentConflictRecovery(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()
	for _, dir := range []string{root, remote} {
		writeTestFile(t, dir, ".gitignore", "*.env\n!é.env\n")
		writeTestFile(t, dir, "é.env", "included by deployment")
	}
	writeTestFile(t, root, ".airlockignore", "private/\n")
	writeTestFile(t, root, "private/key", "secret")
	writeTestFile(t, root, "notes", "development notes")
	writeTestFile(t, root, "value", "original")
	writeTestFile(t, remote, ".airlockignore", "private/\nnotes\n")
	writeTestFile(t, remote, "value", "conflict")
	open := func() *SourceSync {
		s, err := OpenSourceSync(root)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	if err := s.Begin("operation", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Area, "input/private/key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private bytes frozen for upload", err)
	}
	if err := s.SaveResponse([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.StageResult(remote, freezeTestDeployment(t, remote).Digest()); err != nil {
		t.Fatal(err)
	}
	s.Journal.State = "applying"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if err := s.applyPath(s.Journal.Paths[0], fileBarrier); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Close()
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "value", "resolved")
	writeTestFile(t, root, ".airlockignore", "private/\n")
	if err := s.BeginResolution("child", []byte(`{}`)); err == nil || s.Journal.ResolutionID != "" {
		t.Fatal("resolution exposed development notes")
	}
	writeTestFile(t, root, ".airlockignore", "private/\nnotes\n")
	if err := s.BeginResolution("child", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"private/key", "notes"} {
		if _, err := os.Stat(filepath.Join(s.Area, "resolution-input", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("private resolution bytes frozen", err)
		}
	}
	if err := s.FinishResolution([]byte(`{}`), s.Journal.ResolutionState); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBinding([]byte("binding")); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"private/key": "secret", "notes": "development notes", "value": "resolved", "é.env": "included by deployment"} {
		if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(data) != want {
			t.Fatal(name, err)
		}
	}
}

func TestSyncRecoveryPolicyInBackup(t *testing.T) {
	root, result := t.TempDir(), t.TempDir()
	writeTestFile(t, root, ".airlockignore", "private/\n")
	writeTestFile(t, root, "private/.gitignore", "[z-a]\n")
	writeTestFile(t, result, ".airlockignore", "private/\nother/\n")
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
	if err := s.StageResult(result, freezeTestDeployment(t, result).Digest()); err != nil {
		t.Fatal(err)
	}
	s.Journal.State = "applying"
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.Area, "backup"), 0o700); err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte(".airlockignore"))
	if err := os.Rename(filepath.Join(root, ".airlockignore"), filepath.Join(s.Area, "backup", hex.EncodeToString(key[:]))); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "private/.gitignore")); err != nil || string(data) != "[z-a]\n" {
		t.Fatal("lost excluded policy", err)
	}
}
