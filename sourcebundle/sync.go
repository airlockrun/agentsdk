package sourcebundle

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gofrs/flock"
)

var ErrSyncLocalChanged = errors.New("source synchronization stopped: local files or binding changed; retained recovery data must be inspected")

// SyncJournal is the durable identity and file-application receipt for one local
// operation. Request and Response contain coordinates, never credentials.
type SyncJournal struct {
	ExecutableSHA256      string            `json:"executableSha256,omitempty"`
	ID                    string            `json:"id"`
	Request               json.RawMessage   `json:"request"`
	Response              json.RawMessage   `json:"response,omitempty"`
	InputState            string            `json:"inputState"`
	State                 string            `json:"state"`
	Result                string            `json:"resultState,omitempty"`
	Binding               []byte            `json:"binding,omitempty"`
	NewBinding            []byte            `json:"newBinding,omitempty"`
	Paths                 []SyncPath        `json:"paths,omitempty"`
	ResolutionID          string            `json:"resolutionId,omitempty"`
	ResolutionRequest     json.RawMessage   `json:"resolutionRequest,omitempty"`
	ResolutionState       string            `json:"resolutionState,omitempty"`
	ResolutionResponse    json.RawMessage   `json:"resolutionResponse,omitempty"`
	ResolutionRetiring    bool              `json:"resolutionRetiring,omitempty"`
	NativeAdopted         string            `json:"nativeAdopted,omitempty"`
	ConflictArtifactState string            `json:"conflictArtifactState,omitempty"`
	CleanupFiles          map[string]string `json:"cleanupFiles"`
}

type SyncPath struct {
	Path string `json:"path"`
	Old  string `json:"old,omitempty"`
	New  string `json:"new,omitempty"`
}

// SourceSync requires a quiescent workspace. Its advisory lock coordinates CLI
// writers, not arbitrary editors. Backups and no-replace installation preserve
// late writes; an interruption never triggers an automatic destructive rollback.
type SourceSync struct {
	Root    string
	Area    string
	Journal SyncJournal
	lock    *flock.Flock
	fsRoot  *os.Root
}

// OpenSourceSync takes the cooperating CLI lock without creating a new request.
// The same hidden area survives process interruption and lost server responses.
func OpenSourceSync(root string) (*SourceSync, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &SourceSync{Root: absolute, Area: filepath.Join(absolute, ".airlock", "local", "source-sync")}
	s.fsRoot, err = os.OpenRoot(absolute)
	if err != nil {
		return nil, err
	}
	if err := syncSafeRootParents(s.fsRoot, ".airlock/local/source-sync/lock", true); err != nil {
		s.fsRoot.Close()
		return nil, err
	}
	s.lock = flock.New(filepath.Join(s.Area, "lock"))
	locked, err := s.lock.TryLock()
	if err != nil {
		s.fsRoot.Close()
		return nil, err
	}
	if !locked {
		s.fsRoot.Close()
		return nil, errors.New("another source synchronization command owns this directory")
	}
	data, err := s.fsRoot.ReadFile(filepath.Join(".airlock", "local", "source-sync", "journal.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(data, &s.Journal)
	}
	if err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("read source synchronization journal: %w", err)
	}
	return s, nil
}

func (s *SourceSync) Close() error { return errors.Join(s.lock.Unlock(), s.fsRoot.Close()) }

func (s *SourceSync) SupportsExecutableBits() (bool, error) {
	path := filepath.Join(".airlock", "local", "source-sync", ".mode-probe-"+rand.Text())
	f, err := s.fsRoot.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return false, err
	}
	defer s.fsRoot.Remove(path)
	info, statErr := f.Stat()
	closeErr := f.Close()
	if err := errors.Join(statErr, closeErr); err != nil {
		return false, err
	}
	return info.Mode()&0111 != 0, nil
}

// RetainForRestart retires a pre-apply or fully applied unbound receipt without deleting its data or
// changing source/binding provenance. Archived operations remain inspectable in
// the same hidden area and have no automatic expiry. It cannot reset a partial
// apply, whose mixed source requires its existing recovery plan.
func (s *SourceSync) RetainForRestart() error {
	if len(s.Journal.ResolutionResponse) != 0 {
		return errors.New("a completed source resolution cannot be retired for restart")
	}
	if s.Journal.ID == "" {
		return errors.New("there is no source operation to restart")
	}
	switch s.Journal.State {
	case "preparing", "prepared", "staged", "restarting":
	case "files_applied":
		if len(s.Journal.NewBinding) != 0 || s.Journal.NativeAdopted != "" || s.Journal.ResolutionID != "" || !s.bindingMatches(s.Journal.Binding) {
			return errors.New("applied source retirement requires unchanged original binding and no active child or native adoption")
		}
	default:
		return errors.New("source restart requires pre-apply or fully applied unbound source; partial file application must resume its existing plan without discarding recovery data")
	}
	s.Journal.State = "restarting"
	if err := s.save(); err != nil {
		return err
	}
	key := sha256.Sum256([]byte(s.Journal.ID))
	archive := filepath.Join(".airlock", "local", "source-sync", "retained", hex.EncodeToString(key[:]))
	if err := syncSafeRootParents(s.fsRoot, archive+"/entry", true); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, filepath.Dir(archive)); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
		return err
	}
	for _, name := range []string{"input", "result", "backup", "resolution-input", "conflicts"} {
		from := filepath.Join(".airlock", "local", "source-sync", name)
		if _, err := s.fsRoot.Lstat(from); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		to := filepath.Join(archive, name)
		if _, err := s.fsRoot.Lstat(to); err == nil {
			return errors.New("retired source receipt has a colliding recovery path; all data is retained")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := s.fsRoot.Rename(from, to); err != nil {
			return err
		}
		if err := syncRootDirectory(s.fsRoot, archive); err != nil {
			return err
		}
		if err := syncRootDirectory(s.fsRoot, filepath.Dir(from)); err != nil {
			return err
		}
	}
	if err := s.fsRoot.Rename(".airlock/local/source-sync/journal.json", filepath.Join(archive, "journal.json")); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, archive); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
		return err
	}
	s.Journal = SyncJournal{}
	return nil
}

// RetainResolutionForRestart keeps the parent conflict receipt and every user
// file intact while retiring only the failed/absent child resolution snapshot.
func (s *SourceSync) RetainResolutionForRestart() error {
	if len(s.Journal.ResolutionResponse) != 0 {
		return errors.New("a completed source resolution cannot be retired for restart")
	}
	if s.Journal.State != "files_applied" || s.Journal.ResolutionID == "" {
		return errors.New("resolution restart requires an applied conflict and an existing child receipt")
	}
	if !s.bindingMatches(s.Journal.Binding) {
		return ErrSyncLocalChanged
	}
	s.Journal.ResolutionRetiring = true
	if err := s.save(); err != nil {
		return err
	}
	key := sha256.Sum256([]byte(s.Journal.ResolutionID))
	archive := filepath.Join(".airlock", "local", "source-sync", "retained", hex.EncodeToString(key[:]))
	if err := syncSafeRootParents(s.fsRoot, archive+"/entry", true); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, filepath.Dir(archive)); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
		return err
	}
	from := ".airlock/local/source-sync/resolution-input"
	to := filepath.Join(archive, "resolution-input")
	if _, err := s.fsRoot.Lstat(from); err == nil {
		if _, err := s.fsRoot.Lstat(to); err == nil {
			return errors.New("retired resolution input collides; all data is retained")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := s.fsRoot.Rename(from, to); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, archive); err != nil {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
		return err
	}
	record, err := json.Marshal(s.Journal)
	if err != nil {
		return err
	}
	path := filepath.Join(archive, "journal.json")
	if previous, err := s.fsRoot.ReadFile(path); err == nil && !bytes.Equal(previous, record) {
		return ErrSyncLocalChanged
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncWriteFile(s.fsRoot, path, record); err != nil {
		return err
	}
	s.Journal.ResolutionID, s.Journal.ResolutionState = "", ""
	s.Journal.ResolutionRequest, s.Journal.ResolutionResponse = nil, nil
	s.Journal.ResolutionRetiring = false
	return s.save()
}

// Begin durably freezes the operation and its exact local input before network
// admission. An unresolved operation cannot be replaced by a new operation ID.
func (s *SourceSync) Begin(id string, request json.RawMessage) error {
	if id == "" || !json.Valid(request) {
		return errors.New("source synchronization requires an operation identity and request")
	}
	if s.Journal.ID != "" {
		if s.Journal.ID != id || !bytes.Equal(s.Journal.Request, request) {
			return errors.New("an existing source synchronization operation requires inspection or completion")
		}
		if s.Journal.State != "preparing" {
			return nil
		}
		return s.finishInputPreparation()
	}
	state, err := Digest(s.Root)
	if err != nil {
		return err
	}
	if info, err := s.fsRoot.Lstat(filepath.Join(".airlock", "local", "agent.toml")); err == nil && !info.Mode().IsRegular() {
		return errors.New("source synchronization binding is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	binding, err := s.fsRoot.ReadFile(filepath.Join(".airlock", "local", "agent.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var executableSHA256 string
	if _, err := s.fsRoot.Lstat(".airlock/local/source-sync/executable.json"); err == nil {
		descriptor, err := s.ValidateRecoveryExecutable()
		if err != nil {
			return err
		}
		executableSHA256 = descriptor.SHA256
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.Journal = SyncJournal{ID: id, Request: append([]byte(nil), request...), InputState: state, State: "preparing", Binding: binding, ExecutableSHA256: executableSHA256}
	if err := s.save(); err != nil {
		return err
	}
	return s.finishInputPreparation()
}

func (s *SourceSync) finishInputPreparation() error {
	current, err := Digest(s.Root)
	if err != nil {
		return err
	}
	if current != s.Journal.InputState || !s.bindingMatches(s.Journal.Binding) {
		return ErrSyncLocalChanged
	}
	if err := syncCopyTree(s.Root, filepath.Join(s.Area, "input")); err != nil {
		return err
	}
	frozen, err := Digest(filepath.Join(s.Area, "input"))
	if err != nil {
		return err
	}
	current, err = Digest(s.Root)
	if err != nil || frozen != s.Journal.InputState || current != frozen || !s.bindingMatches(s.Journal.Binding) {
		return ErrSyncLocalChanged
	}
	s.Journal.State = "prepared"
	return s.save()
}

func (s *SourceSync) BeginResolution(id string, request json.RawMessage) error {
	if s.Journal.State != "files_applied" || id == "" || !json.Valid(request) {
		return errors.New("resolution requires a retained applied conflict operation")
	}
	if s.Journal.ResolutionID != "" {
		if s.Journal.ResolutionID != id || !bytes.Equal(request, s.Journal.ResolutionRequest) {
			return errors.New("a source resolution already binds another input")
		}
		return s.finishResolutionPreparation()
	}
	if !s.bindingMatches(s.Journal.Binding) {
		return ErrSyncLocalChanged
	}
	state, err := Digest(s.Root)
	if err != nil {
		return err
	}
	s.Journal.ResolutionID, s.Journal.ResolutionRequest, s.Journal.ResolutionState = id, append([]byte(nil), request...), state
	if err := s.save(); err != nil {
		return err
	}
	return s.finishResolutionPreparation()
}

func (s *SourceSync) finishResolutionPreparation() error {
	current, err := Digest(s.Root)
	if err != nil || current != s.Journal.ResolutionState || !s.resolutionBindingMatches() {
		return ErrSyncLocalChanged
	}
	if err := syncCopyTree(s.Root, filepath.Join(s.Area, "resolution-input")); err != nil {
		return err
	}
	frozen, err := Digest(filepath.Join(s.Area, "resolution-input"))
	if err != nil {
		return err
	}
	current, err = Digest(s.Root)
	if err != nil || current != frozen || frozen != s.Journal.ResolutionState {
		return ErrSyncLocalChanged
	}
	return nil
}

func (s *SourceSync) FinishResolution(response json.RawMessage, expectedState string) error {
	return s.finishResolution(response, expectedState, fileBarrier)
}

func (s *SourceSync) finishResolution(response json.RawMessage, expectedState string, barrier func(*os.File) error) error {
	if s.Journal.ResolutionID == "" || !json.Valid(response) || expectedState != s.Journal.ResolutionState {
		return errors.New("source resolution response does not match the retained input")
	}
	if len(s.Journal.ResolutionResponse) != 0 && !bytes.Equal(response, s.Journal.ResolutionResponse) {
		return errors.New("source resolution response changed")
	}
	current, err := Digest(s.Root)
	if err != nil || current != expectedState || !s.resolutionBindingMatches() {
		return ErrSyncLocalChanged
	}
	if err := s.verifyDurableWorkspace(expectedState, barrier); err != nil {
		return err
	}
	s.Journal.ResolutionResponse = append([]byte(nil), response...)
	s.Journal.Result = expectedState
	return s.save()
}

func (s *SourceSync) resolutionBindingMatches() bool {
	return s.bindingMatches(s.Journal.Binding) ||
		(s.Journal.State == "files_applied" &&
			len(s.Journal.ResolutionResponse) != 0 &&
			s.Journal.Result == s.Journal.ResolutionState &&
			len(s.Journal.NewBinding) != 0 &&
			s.bindingMatches(s.Journal.NewBinding))
}

func (s *SourceSync) RecordNativeAdoption(oid string) error {
	if s.Journal.State != "files_applied" || oid == "" {
		return errors.New("native adoption requires applied verified source")
	}
	if err := s.verifyDurableWorkspace(s.Journal.Result, fileBarrier); err != nil {
		return err
	}
	s.Journal.NativeAdopted = oid
	return s.save()
}

func (s *SourceSync) RecordConflictArtifacts(state string) error {
	return s.recordConflictArtifacts(state, fileBarrier)
}

// PublishConflictArtifacts commits a verified staging tree before publishing its
// name and artifact receipt. Interrupted staging and unexplained data are kept.
func (s *SourceSync) PublishConflictArtifacts(stage, state string) error {
	return s.publishConflictArtifacts(stage, state, fileBarrier)
}

func (s *SourceSync) publishConflictArtifacts(stage, state string, barrier func(*os.File) error) error {
	name, err := filepath.Rel(s.Area, stage)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(name) || filepath.Base(name) != name || !strings.HasPrefix(name, ".conflict-staging-") {
		return errors.New("conflict staging is not in this operation's recovery area")
	}
	if s.Journal.ID == "" || state == "" {
		return errors.New("conflict publication requires an active exact operation")
	}
	if s.Journal.ConflictArtifactState != "" && s.Journal.ConflictArtifactState != state {
		return errors.New("conflict artifact identity changed")
	}
	actual, err := Digest(stage)
	if err != nil {
		return err
	}
	if actual != state {
		return ErrSyncLocalChanged
	}
	if err := flushTreePath(stage, barrier); err != nil {
		return err
	}
	destination := ".airlock/local/source-sync/conflicts"
	if _, err := s.fsRoot.Lstat(destination); err == nil {
		return errors.New("conflict publication destination already exists; inspect retained data without replacing it")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.fsRoot.Rename(filepath.Join(".airlock/local/source-sync", name), destination); err != nil {
		return err
	}
	if err := syncRootDirectoryBarrier(s.fsRoot, ".airlock/local/source-sync", barrier); err != nil {
		return err
	}
	s.Journal.ConflictArtifactState = state
	return s.save()
}

func (s *SourceSync) recordConflictArtifacts(state string, barrier func(*os.File) error) error {
	if state == "" || s.Journal.ID == "" {
		return errors.New("conflict artifacts require an exact operation identity")
	}
	if s.Journal.ConflictArtifactState != "" && s.Journal.ConflictArtifactState != state {
		return errors.New("conflict artifact identity changed")
	}
	path := filepath.Join(s.Area, "conflicts")
	actual, err := Digest(path)
	if err != nil {
		return err
	}
	if actual != state {
		return ErrSyncLocalChanged
	}
	if err := flushTreePath(path, barrier); err != nil {
		return err
	}
	if err := syncRootDirectoryBarrier(s.fsRoot, ".airlock/local/source-sync", barrier); err != nil {
		return err
	}
	s.Journal.ConflictArtifactState = state
	return s.save()
}

// Cleanup removes only this operation's disposable data after source and binding
// completion. Conflict originals and partial-apply backups cannot be cleaned.
func (s *SourceSync) Cleanup() error {
	return s.cleanup(fileBarrier)
}

func (s *SourceSync) cleanup(barrier func(*os.File) error) error {
	if s.Journal.State == "executable_cleanup" {
		return s.finishExecutableCleanup()
	}
	if s.Journal.ExecutableSHA256 != "" {
		if _, err := s.ValidateRecoveryExecutable(); err != nil {
			return err
		}
	}
	if s.Journal.State == "cleaning" {
		return s.finishCleanup(barrier)
	}
	if s.Journal.State != "complete" {
		return errors.New("source synchronization recovery data is still needed")
	}
	if err := s.apply(barrier); err != nil {
		return err
	}
	if !s.bindingMatches(s.Journal.NewBinding) {
		return ErrSyncLocalChanged
	}
	input, err := s.verifyFrozenTree("input", s.Journal.InputState)
	if err != nil {
		return err
	}
	if s.Journal.ResolutionID != "" {
		if _, err := s.verifyFrozenTree("resolution-input", s.Journal.ResolutionState); err != nil {
			return err
		}
	}
	expected := make(map[string]string, len(input))
	for path, fingerprint := range input {
		expected[path] = fingerprint
	}
	for _, path := range s.Journal.Paths {
		if path.New == "" {
			delete(expected, path.Path)
		} else {
			expected[path.Path] = path.New
		}
	}
	if err := s.verifyResultCleanup(expected); err != nil {
		return err
	}
	backups := make(map[string]bool)
	for _, path := range s.Journal.Paths {
		if path.Old == "" {
			continue
		}
		key := sha256.Sum256([]byte(path.Path))
		backups[hex.EncodeToString(key[:])] = true
		actual, err := s.sourceFingerprint(filepath.Join(".airlock", "local", "source-sync", "backup", hex.EncodeToString(key[:])))
		if err != nil || actual != path.Old {
			return ErrSyncLocalChanged
		}
	}
	backupPrefix := ".airlock/local/source-sync/backup"
	if err := fs.WalkDir(s.fsRoot.FS(), backupPrefix, func(path string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) && path == backupPrefix && len(backups) == 0 {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if !backups[strings.TrimPrefix(path, backupPrefix+"/")] {
			return ErrSyncLocalChanged
		}
		return nil
	}); err != nil {
		return err
	}
	if s.Journal.ConflictArtifactState != "" {
		if _, err := s.verifyFrozenTree("conflicts", s.Journal.ConflictArtifactState); err != nil {
			return err
		}
	}
	s.Journal.CleanupFiles = make(map[string]string)
	if _, err := s.walkCleanupFiles(func(path string, entry fs.DirEntry) error {
		fingerprint, err := s.sourceFingerprint(path)
		if err != nil {
			return err
		}
		s.Journal.CleanupFiles[path] = fingerprint
		return nil
	}); err != nil {
		return err
	}
	s.Journal.State = "cleaning"
	if err := s.save(); err != nil {
		return err
	}
	return s.finishCleanup(barrier)
}

func (s *SourceSync) walkCleanupFiles(visit func(string, fs.DirEntry) error) ([]string, error) {
	var directories []string
	for _, name := range []string{"input", "result", "backup", "resolution-input", "conflicts"} {
		prefix := ".airlock/local/source-sync/" + name
		err := fs.WalkDir(s.fsRoot.FS(), prefix, func(path string, entry fs.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) && path == prefix {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				directories = append(directories, path)
				return nil
			}
			return visit(path, entry)
		})
		if err != nil {
			return nil, err
		}
	}
	return directories, nil
}

func (s *SourceSync) finishCleanup(barrier func(*os.File) error) error {
	if s.Journal.State != "cleaning" || s.Journal.CleanupFiles == nil {
		return errors.New("source cleanup requires its durable verified file receipt")
	}
	actual, err := Digest(s.Root)
	if err != nil || actual != s.Journal.Result || !s.bindingMatches(s.Journal.NewBinding) {
		return ErrSyncLocalChanged
	}
	if err := s.verifyDurableWorkspace(s.Journal.Result, barrier); err != nil {
		return err
	}
	directories, err := s.walkCleanupFiles(func(path string, entry fs.DirEntry) error {
		want, exists := s.Journal.CleanupFiles[path]
		actual, err := s.sourceFingerprint(path)
		if err != nil || !exists || actual != want {
			return ErrSyncLocalChanged
		}
		return nil
	})
	if err != nil {
		return err
	}
	for path, want := range s.Journal.CleanupFiles {
		actual, err := s.sourceFingerprint(path)
		if err != nil {
			return err
		}
		if actual == "" {
			continue
		}
		if actual != want {
			return ErrSyncLocalChanged
		}
		if err := s.fsRoot.Remove(path); err != nil {
			return err
		}
		if err := syncRootDirectory(s.fsRoot, filepath.Dir(path)); err != nil {
			return err
		}
	}
	slices.SortFunc(directories, func(a, b string) int { return len(b) - len(a) })
	for _, path := range directories {
		if err := s.fsRoot.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := syncRootDirectory(s.fsRoot, filepath.Dir(path)); err != nil {
			return err
		}
	}
	s.Journal.State = "executable_cleanup"
	if err := s.save(); err != nil {
		return err
	}
	return s.finishExecutableCleanup()
}

func (s *SourceSync) verifyFrozenTree(name, state string) (map[string]string, error) {
	root := filepath.Join(s.Area, name)
	actual, err := Digest(root)
	if err != nil || actual != state {
		return nil, ErrSyncLocalChanged
	}
	expected, err := syncFingerprints(root)
	if err != nil {
		return nil, err
	}
	prefix := filepath.ToSlash(filepath.Join(".airlock", "local", "source-sync", name))
	err = fs.WalkDir(s.fsRoot.FS(), prefix, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, prefix+"/")
		if _, known := expected[rel]; !known {
			return ErrSyncLocalChanged
		}
		return nil
	})
	return expected, err
}

func (s *SourceSync) verifyResultCleanup(expected map[string]string) error {
	prefix := ".airlock/local/source-sync/result"
	return fs.WalkDir(s.fsRoot.FS(), prefix, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, prefix+"/")
		actual, err := s.sourceFingerprint(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		if actual == expected[rel] && actual != "" {
			return nil
		}
		// Result files installed by hard link can also contain legitimate user
		// resolution edits. Delete their staging link only while identical bytes
		// remain in the verified final workspace, never an edited sole copy.
		current, err := s.sourceFingerprint(filepath.FromSlash(rel))
		if err != nil || current == "" || current != actual {
			return ErrSyncLocalChanged
		}
		return nil
	})
}

func (s *SourceSync) SaveResponse(response json.RawMessage) error {
	if s.Journal.ID == "" || !json.Valid(response) {
		return errors.New("source synchronization response requires an existing operation")
	}
	if len(s.Journal.Response) != 0 && !bytes.Equal(s.Journal.Response, response) {
		return errors.New("source synchronization response identity changed")
	}
	s.Journal.Response = append([]byte(nil), response...)
	return s.save()
}

// StageResult verifies and stores the complete source result before any user
// file changes. The response identity must be persisted first.
func (s *SourceSync) StageResult(source, expectedState string) error {
	if s.Journal.ID == "" || len(s.Journal.Response) == 0 || s.Journal.State != "prepared" {
		return errors.New("source result staging requires a prepared operation and retained response")
	}
	state, err := Digest(source)
	if err != nil {
		return err
	}
	if state != expectedState {
		return errors.New("source synchronization result digest differs")
	}
	if err := syncCopyTree(source, filepath.Join(s.Area, "result")); err != nil {
		return err
	}
	if actual, err := Digest(filepath.Join(s.Area, "result")); err != nil || actual != state {
		return errors.New("staged source synchronization result differs")
	}
	input, err := syncFingerprints(filepath.Join(s.Area, "input"))
	if err != nil {
		return err
	}
	output, err := syncFingerprints(filepath.Join(s.Area, "result"))
	if err != nil {
		return err
	}
	if err := validateSyncResultPaths(output); err != nil {
		return err
	}
	paths := make(map[string]bool)
	for path := range input {
		paths[path] = true
	}
	for path := range output {
		paths[path] = true
	}
	for path := range paths {
		if input[path] != output[path] {
			s.Journal.Paths = append(s.Journal.Paths, SyncPath{Path: path, Old: input[path], New: output[path]})
		}
	}
	// Remove old files before additions so file/directory and rename transitions
	// have a deterministic application plan. Every original remains in backup.
	slices.SortFunc(s.Journal.Paths, func(a, b SyncPath) int {
		if (a.New == "") != (b.New == "") {
			if a.New == "" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	s.Journal.Result, s.Journal.State = state, "staged"
	return s.save()
}

// A portable result cannot rely on distinguishing ancestor names only by case.
// Validate the manifest before entering the user-file application state.
func validateSyncResultPaths(output map[string]string) error {
	spellings := make(map[string]string)
	for path := range output {
		parts := strings.Split(path, "/")
		for _, part := range parts {
			if strings.EqualFold(part, ".git") || strings.EqualFold(part, ".airlock") {
				return errors.New("source reconciliation result aliases protected workspace metadata")
			}
		}
		for i := 1; i <= len(parts); i++ {
			prefix := strings.Join(parts[:i], "/")
			folded := strings.ToLower(prefix)
			if previous, exists := spellings[folded]; exists && previous != prefix {
				return errors.New("source reconciliation result contains case-colliding paths; originals and result are retained")
			}
			spellings[folded] = prefix
		}
	}
	return nil
}

// Apply installs regular source files without clobbering unexpected paths.
// Resume follows the same persisted plan and recognizes already-installed data.
func (s *SourceSync) Apply() error {
	return s.apply(fileBarrier)
}

func (s *SourceSync) apply(barrier func(*os.File) error) error {
	if s.Journal.ExecutableSHA256 != "" {
		if _, err := s.ValidateRecoveryExecutable(); err != nil {
			return err
		}
	}
	if s.Journal.State == "files_applied" || s.Journal.State == "complete" {
		return s.verifyDurableWorkspace(s.Journal.Result, barrier)
	}
	if s.Journal.State != "staged" && s.Journal.State != "applying" {
		return errors.New("source synchronization has no staged apply plan")
	}
	if s.Journal.State == "staged" {
		state, err := Digest(s.Root)
		if err != nil || state != s.Journal.InputState || !s.bindingMatches(s.Journal.Binding) {
			return ErrSyncLocalChanged
		}
		// Preflight every destination, including ignored files and symlinks.
		for _, path := range s.Journal.Paths {
			if err := s.preflightPath(path); err != nil {
				return err
			}
		}
		s.Journal.State = "applying"
		if err := s.save(); err != nil {
			return err
		}
	}
	for _, path := range s.Journal.Paths {
		if err := s.applyPath(path, barrier); err != nil {
			return err
		}
	}
	if err := s.verifyDurableWorkspace(s.Journal.Result, barrier); err != nil {
		return err
	}
	s.Journal.State = "files_applied"
	return s.save()
}

func (s *SourceSync) applyPath(path SyncPath, barrier func(*os.File) error) error {
	key := sha256.Sum256([]byte(path.Path))
	backup := filepath.Join(".airlock", "local", "source-sync", "backup", hex.EncodeToString(key[:]))
	// A completed deletion can be hidden behind its replacement file/directory
	// after a crash. Its exact original must still exist in the backup receipt.
	if path.New == "" {
		if old, err := s.sourceFingerprint(backup); err != nil {
			return err
		} else if old != "" {
			if old != path.Old {
				return ErrSyncLocalChanged
			}
			if err := s.flushApplyBackup(backup, path.Old, barrier); err != nil {
				return err
			}
			return s.flushApplyParents(path.Path, barrier)
		}
	}
	if err := syncSafeRootParentsBarrier(s.fsRoot, path.Path, true, barrier); err != nil {
		return err
	}
	destination := filepath.FromSlash(path.Path)
	if info, err := s.fsRoot.Lstat(destination); err == nil && info.IsDir() && path.Old == "" && path.New != "" {
		if err := s.removeEmptyTransitionDirectories(destination, barrier); err != nil {
			return err
		}
	}
	actual, err := s.sourceFingerprint(destination)
	if err != nil {
		return err
	}
	if actual == path.New {
		if path.Old != "" {
			if err := s.flushApplyBackup(backup, path.Old, barrier); err != nil {
				return err
			}
		}
		if path.New != "" {
			if err := s.flushApplyFile(destination, barrier); err != nil {
				return err
			}
		}
		return s.flushApplyParents(path.Path, barrier)
	}
	if actual != "" && actual != path.Old {
		return ErrSyncLocalChanged
	}
	if path.Old != "" {
		old, err := s.sourceFingerprint(backup)
		if err != nil {
			return err
		}
		if old == "" {
			if actual != path.Old {
				return ErrSyncLocalChanged
			}
			if err := syncSafeRootParentsBarrier(s.fsRoot, backup, true, barrier); err != nil {
				return err
			}
			if err := s.fsRoot.Rename(destination, backup); err != nil {
				return err
			}
			old, err = s.sourceFingerprint(backup)
			if err != nil || old != path.Old {
				// Retain a racing editor's bytes in backup. Never overwrite a new
				// destination while attempting rollback.
				return ErrSyncLocalChanged
			}
		} else if old != path.Old {
			return ErrSyncLocalChanged
		}
		if err := s.flushApplyBackup(backup, path.Old, barrier); err != nil {
			return err
		}
		if err := s.flushApplyParents(path.Path, barrier); err != nil {
			return err
		}
	}
	if path.New == "" {
		return nil
	}
	staged := filepath.Join(".airlock", "local", "source-sync", "result", filepath.FromSlash(path.Path))
	if actual, err := s.sourceFingerprint(staged); err != nil || actual != path.New {
		return errors.New("staged reconciliation source changed")
	}
	// Link is an atomic no-replace installation on this same filesystem. A late
	// newly-created destination causes failure rather than being overwritten.
	if err := s.fsRoot.Link(staged, destination); err != nil {
		return fmt.Errorf("install source without replacement: %w", err)
	}
	if err := s.flushApplyFile(destination, barrier); err != nil {
		return err
	}
	return s.flushApplyParents(path.Path, barrier)
}

func (s *SourceSync) plannedDeletion(path string) (string, bool) {
	for _, entry := range s.Journal.Paths {
		if entry.Path == path && entry.New == "" && entry.Old != "" {
			return entry.Old, true
		}
	}
	return "", false
}

func (s *SourceSync) preflightPath(path SyncPath) error {
	parts := strings.Split(path.Path, "/")
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		info, err := s.fsRoot.Lstat(filepath.FromSlash(parent))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			continue
		}
		want, deleted := s.plannedDeletion(parent)
		actual, err := s.sourceFingerprint(filepath.FromSlash(parent))
		if !deleted || path.Old != "" || err != nil || actual != want {
			return ErrSyncLocalChanged
		}
		return nil
	}
	info, err := s.fsRoot.Lstat(filepath.FromSlash(path.Path))
	if err == nil && info.IsDir() && path.Old == "" && path.New != "" {
		return fs.WalkDir(s.fsRoot.FS(), path.Path, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			want, deleted := s.plannedDeletion(name)
			actual, err := s.sourceFingerprint(filepath.FromSlash(name))
			if !deleted || err != nil || actual != want {
				return ErrSyncLocalChanged
			}
			return nil
		})
	}
	actual, err := s.sourceFingerprint(filepath.FromSlash(path.Path))
	if err != nil || actual != path.Old {
		return ErrSyncLocalChanged
	}
	return nil
}

func (s *SourceSync) removeEmptyTransitionDirectories(path string, barrier func(*os.File) error) error {
	var directories []string
	if err := fs.WalkDir(s.fsRoot.FS(), filepath.ToSlash(path), func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return ErrSyncLocalChanged
		}
		directories = append(directories, name)
		return nil
	}); err != nil {
		return err
	}
	slices.SortFunc(directories, func(a, b string) int { return len(b) - len(a) })
	for _, directory := range directories {
		// Remove only empty directories: a late untracked/ignored file makes the
		// operation stop, never a recursive removal of newly arrived contents.
		if err := s.fsRoot.Remove(filepath.FromSlash(directory)); err != nil {
			return err
		}
		if err := s.flushApplyParents(directory, barrier); err != nil {
			return err
		}
	}
	return nil
}

// CommitBinding is separate from applying source, but journaled so a crash after
// the binding rename can be recognized without inventing source provenance.
func (s *SourceSync) CommitBinding(binding []byte) error {
	return s.commitBinding(binding, fileBarrier)
}

func (s *SourceSync) commitBinding(binding []byte, barrier func(*os.File) error) error {
	if err := s.apply(barrier); err != nil {
		return err
	}
	if len(s.Journal.NewBinding) != 0 && !bytes.Equal(s.Journal.NewBinding, binding) {
		return errors.New("source synchronization final binding changed")
	}
	if !s.bindingMatches(s.Journal.Binding) && !s.bindingMatches(binding) {
		return ErrSyncLocalChanged
	}
	s.Journal.NewBinding = append([]byte(nil), binding...)
	if err := s.save(); err != nil {
		return err
	}
	if err := syncWriteFile(s.fsRoot, filepath.Join(".airlock", "local", "agent.toml"), binding); err != nil {
		return err
	}
	s.Journal.State = "complete"
	return s.save()
}

func (s *SourceSync) bindingMatches(want []byte) bool {
	data, err := s.fsRoot.ReadFile(filepath.Join(".airlock", "local", "agent.toml"))
	return (err == nil || errors.Is(err, os.ErrNotExist)) && bytes.Equal(data, want)
}

func (s *SourceSync) save() error {
	data, err := json.Marshal(s.Journal)
	if err != nil {
		return err
	}
	return syncWriteFile(s.fsRoot, filepath.Join(".airlock", "local", "source-sync", "journal.json"), data)
}

func syncWriteFile(root *os.Root, path string, data []byte) error {
	temporary := filepath.Join(filepath.Dir(path), ".source-sync-"+rand.Text())
	f, err := root.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temporary)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := root.Rename(temporary, path); err != nil {
		return err
	}
	return syncRootDirectory(root, filepath.Dir(path))
}

func syncRootDirectory(root *os.Root, path string) error {
	return syncRootDirectoryBarrier(root, path, fileBarrier)
}

func syncRootDirectoryBarrier(root *os.Root, path string, barrier func(*os.File) error) error {
	f, err := root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(barrier(f), f.Close())
}

func syncSafeParents(root, rel string, create bool) error {
	fsRoot, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer fsRoot.Close()
	return syncSafeRootParents(fsRoot, rel, create)
}

func syncSafeRootParents(root *os.Root, rel string, create bool) error {
	return syncSafeRootParentsBarrier(root, rel, create, fileBarrier)
}

func syncSafeRootParentsBarrier(root *os.Root, rel string, create bool, barrier func(*os.File) error) error {
	rel = filepath.ToSlash(rel)
	if !filepath.IsLocal(filepath.FromSlash(rel)) || strings.Contains(rel, "\\") {
		return errors.New("unsafe source synchronization path")
	}
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		path := filepath.FromSlash(strings.Join(parts[:i], "/"))
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if create {
				if err := root.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
					return err
				}
				info, err = root.Lstat(path)
			} else {
				continue
			}
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("source synchronization ancestor is not a directory: %s", strings.Join(parts[:i], "/"))
		}
		// Reflush existing ancestors too: an interrupted mkdir can leave its
		// name visible without having committed that name in its parent.
		if create {
			if err := syncRootDirectoryBarrier(root, filepath.Dir(path), barrier); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncFingerprint(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("source synchronization refuses a symlink, directory or special-file collision")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	return syncFileFingerprint(f, info)
}

func (s *SourceSync) sourceFingerprint(path string) (string, error) {
	info, err := s.fsRoot.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("source synchronization refuses a symlink, directory or special-file collision")
	}
	f, err := s.fsRoot.Open(path)
	if err != nil {
		return "", err
	}
	return syncFileFingerprint(f, info)
}

func syncFileFingerprint(f *os.File, info os.FileInfo) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%t\x00", info.Mode()&0111 != 0)
	_, copyErr := io.Copy(h, f)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func syncFingerprints(root string) (map[string]string, error) {
	files, err := Files(root)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(files))
	for _, file := range files {
		fingerprint, err := syncFingerprint(filepath.Join(root, filepath.FromSlash(file.Path)))
		if err != nil {
			return nil, err
		}
		result[file.Path] = fingerprint
	}
	return result, nil
}

func syncCopyTree(src, dst string) error {
	return syncCopyTreeBarrier(src, dst, fileBarrier)
}

func syncCopyTreeBarrier(src, dst string, barrier func(*os.File) error) error {
	files, err := Files(src)
	if err != nil {
		return err
	}
	parent, err := os.OpenRoot(filepath.Dir(dst))
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := syncSafeRootParentsBarrier(parent, filepath.Base(dst)+"/entry", true, barrier); err != nil {
		return err
	}
	expected := make(map[string]bool, len(files))
	for _, file := range files {
		expected[file.Path] = true
	}
	if err := filepath.WalkDir(dst, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dst, path)
		if err != nil {
			return err
		}
		if !expected[filepath.ToSlash(rel)] {
			return ErrSyncLocalChanged
		}
		return nil
	}); err != nil {
		return err
	}
	for _, file := range files {
		path := filepath.Join(dst, filepath.FromSlash(file.Path))
		if err := syncSafeRootParentsBarrier(parent, filepath.ToSlash(filepath.Join(filepath.Base(dst), file.Path)), true, barrier); err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(file.Path)))
		if err != nil {
			return err
		}
		if actual, err := syncFingerprint(path); err != nil {
			return err
		} else if actual != "" {
			want, err := syncFingerprint(filepath.Join(src, filepath.FromSlash(file.Path)))
			if err != nil {
				return err
			}
			if actual != want {
				return ErrSyncLocalChanged
			}
			retained, err := os.Open(path)
			if err != nil {
				return err
			}
			if err := errors.Join(barrier(retained), retained.Close()); err != nil {
				return err
			}
			if err := syncRootDirectoryBarrier(parent, filepath.Dir(filepath.Join(filepath.Base(dst), file.Path)), barrier); err != nil {
				return err
			}
			continue
		}
		out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, file.Mode.Perm())
		if err != nil {
			return err
		}
		_, writeErr := out.Write(data)
		if err := errors.Join(writeErr, barrier(out), out.Close()); err != nil {
			return err
		}
		if err := syncRootDirectoryBarrier(parent, filepath.Dir(filepath.Join(filepath.Base(dst), file.Path)), barrier); err != nil {
			return err
		}
	}
	return syncRootDirectoryBarrier(parent, filepath.Base(dst), barrier)
}
