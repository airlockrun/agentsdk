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
	Pull                   bool              `json:"pull,omitempty"`
	InputProjectionVersion int               `json:"inputProjectionVersion"`
	ProjectionVersion      int               `json:"projectionVersion"`
	ResultPolicies         map[string][]byte `json:"resultPolicies,omitempty"`
	ExecutableSHA256       string            `json:"executableSha256,omitempty"`
	ID                     string            `json:"id"`
	Request                json.RawMessage   `json:"request"`
	Response               json.RawMessage   `json:"response,omitempty"`
	InputState             string            `json:"inputState"`
	State                  string            `json:"state"`
	Result                 string            `json:"resultState,omitempty"`
	Binding                []byte            `json:"binding,omitempty"`
	NewBinding             []byte            `json:"newBinding,omitempty"`
	Paths                  []SyncPath        `json:"paths,omitempty"`
	ResolutionID           string            `json:"resolutionId,omitempty"`
	ResolutionRequest      json.RawMessage   `json:"resolutionRequest,omitempty"`
	ResolutionState        string            `json:"resolutionState,omitempty"`
	ResolutionResponse     json.RawMessage   `json:"resolutionResponse,omitempty"`
	ResolutionRetiring     bool              `json:"resolutionRetiring,omitempty"`
	NativeAdopted          string            `json:"nativeAdopted,omitempty"`
	ConflictArtifactState  string            `json:"conflictArtifactState,omitempty"`
	CleanupFiles           map[string]string `json:"cleanupFiles"`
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
	sourceFileOps
}

// OpenSourceSync takes the cooperating CLI lock without creating a new request.
// The same hidden area survives process interruption and lost server responses.
func OpenSourceSync(root string) (*SourceSync, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &SourceSync{Root: absolute, Area: filepath.Join(absolute, ".airlock", "local", "source-sync"), sourceFileOps: platformFileOps()}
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

// WithSourceRead guards a private capture against cooperating source writers.
// The first writer creates a permanent lock before changing source. If no lock
// exists, even capture errors are speculative until absence is confirmed again.
// Callers must publish nothing from capture until WithSourceRead succeeds.
func WithSourceRead(dir string, capture func() error) error {
	return withSourceLock(dir, "lock", false, func() error {
		return withSourceLock(dir, "build-lock", false, capture, nil)
	}, nil)
}

// WithSourceBuild checks the workspace under the shared source lock before
// installing a permanent build lock. The latter excludes other generators and
// reviews while allowing build subprocesses to stage runtime files.
func WithSourceBuild(dir string, check, build func() error) error {
	return withSourceLock(dir, "lock", true, func() error {
		if err := check(); err != nil {
			return err
		}
		return withSourceLock(dir, "build-lock", true, build, nil)
	}, nil)
}

// StageSourceRead publishes only a verified private capture. Existing source
// locks remain held through publication, including inside a local build.
func StageSourceRead(dir string, capture, publish func() error) error {
	return withSourceLock(dir, "lock", false, capture, publish)
}

func withSourceLock(dir, name string, build bool, capture, publish func() error) error {
	dir = filepath.Clean(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	identity, err := root.Stat(".")
	if err != nil {
		return err
	}
	lockPath := ".airlock/local/source-sync/" + name
	changed := errors.New("source synchronization changed during capture; retry when the workspace is idle")
	inspect := func() (os.FileInfo, error) {
		current, err := os.Lstat(dir)
		if err != nil || !current.IsDir() || !os.SameFile(identity, current) {
			return nil, changed
		}
		if err := syncSafeRootParents(root, lockPath, false); err != nil {
			return nil, err
		}
		info, err := root.Lstat(lockPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("source synchronization lock is not a regular file")
		}
		return info, nil
	}
	initial, err := inspect()
	if err != nil {
		return err
	}
	if build && initial == nil {
		if err := syncSafeRootParents(root, lockPath, true); err != nil {
			return err
		}
		file, err := root.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0600)
		if err == nil {
			if err := file.Close(); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		initial, err = inspect()
		if err != nil || initial == nil {
			return changed
		}
	}
	if initial != nil {
		exclusive := build && name == "build-lock"
		flags := os.O_RDONLY
		if exclusive {
			flags = os.O_RDWR
		}
		lock := flock.New(filepath.Join(dir, lockPath), flock.SetFlag(flags))
		try := lock.TryRLock
		if exclusive {
			try = lock.TryLock
		}
		locked, err := try()
		if err != nil {
			return err
		}
		if !locked {
			return errors.New("another source synchronization command owns this directory")
		}
		defer lock.Unlock()
		held, err := lock.Stat()
		if err != nil || !os.SameFile(initial, held) {
			return changed
		}
		current, err := inspect()
		if err != nil || !os.SameFile(held, current) {
			return changed
		}
	}
	captureErr := capture()
	final, err := inspect()
	if err != nil || (initial == nil) != (final == nil) || initial != nil && !os.SameFile(initial, final) {
		return changed
	}
	if captureErr != nil || publish == nil {
		return captureErr
	}
	return publish()
}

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
	state, err := DeploymentDigest(s.Root)
	if err != nil {
		return err
	}
	if err := s.startJournal(SyncJournal{ProjectionVersion: DeploymentVersion, InputProjectionVersion: DeploymentVersion, ID: id, Request: append([]byte(nil), request...), InputState: state, State: "preparing"}); err != nil {
		return err
	}
	return s.finishInputPreparation()
}

func (s *SourceSync) startJournal(journal SyncJournal) error {
	binding, err := s.readBinding()
	if err != nil {
		return err
	}
	if journal.Pull && !bytes.Equal(journal.Binding, binding) {
		return ErrSyncLocalChanged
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
	journal.Binding, journal.ExecutableSHA256 = binding, executableSHA256
	if journal.Pull {
		journal.Request, err = s.pullRequest(journal)
		if err != nil {
			return err
		}
	}
	s.Journal = journal
	return s.save()
}

func (s *SourceSync) finishInputPreparation() error {
	current, err := DeploymentDigest(s.Root)
	if err != nil {
		return err
	}
	if current != s.Journal.InputState || !s.bindingMatches(s.Journal.Binding) {
		return ErrSyncLocalChanged
	}
	if err := syncCopyTree(s.Root, filepath.Join(s.Area, "input")); err != nil {
		return err
	}
	frozen, err := DeploymentDigest(filepath.Join(s.Area, "input"))
	if err != nil {
		return err
	}
	current, err = DeploymentDigest(s.Root)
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
	state, err := s.resolutionDigest()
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
	current, err := s.resolutionDigest()
	if err != nil || current != s.Journal.ResolutionState || !s.resolutionBindingMatches() {
		return ErrSyncLocalChanged
	}
	if err := syncCopyTree(s.Root, filepath.Join(s.Area, "resolution-input")); err != nil {
		return err
	}
	frozen, err := DeploymentDigest(filepath.Join(s.Area, "resolution-input"))
	if err != nil {
		return err
	}
	current, err = s.resolutionDigest()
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
	current, err := s.resolutionDigest()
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
	actual, err := SyncDigest(s.Root, s.Journal.ProjectionVersion)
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
	var expected map[string]string
	var err error
	if name == "conflicts" {
		if actual, err := Digest(root); err != nil || actual != state {
			return nil, ErrSyncLocalChanged
		}
		expected, err = conflictFingerprints(root)
	} else {
		d, snapshotErr := syncSnapshot(root, s.Journal.InputProjectionVersion)
		if snapshotErr != nil || d.Digest() != state {
			return nil, ErrSyncLocalChanged
		}
		expected = d.fingerprints()
	}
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
	result, err := snapshotDeployment(source)
	if err != nil {
		return err
	}
	state := result.Digest()
	if state != expectedState {
		return errors.New("source synchronization result digest differs")
	}
	input, err := snapshotDeployment(filepath.Join(s.Area, "input"))
	if err != nil || input.Digest() != s.Journal.InputState {
		return ErrSyncLocalChanged
	}
	return s.stageSnapshots(input, result)
}

func (s *SourceSync) stageSnapshots(input, result *Deployment) error {
	output := result.fingerprints()
	if err := validateSyncResultPaths(output); err != nil {
		return err
	}
	plan := syncPlan(input.fingerprints(), output, result)
	if !s.Journal.Pull {
		if err := s.probeReplacements(plan); err != nil {
			return err
		}
	}
	if err := syncCopySnapshot(result, filepath.Join(s.Area, "result"), fileBarrier); err != nil {
		return err
	}
	if actual, err := SyncDigest(filepath.Join(s.Area, "result"), s.Journal.ProjectionVersion); err != nil || actual != result.Digest() {
		return errors.New("staged source synchronization result differs")
	}
	if !s.Journal.Pull {
		s.Journal.ResultPolicies = make(map[string][]byte)
		for name, data := range result.content {
			if deploymentPolicy(name) {
				s.Journal.ResultPolicies[name] = data
			}
		}
	}
	s.Journal.Paths = plan
	s.Journal.Result, s.Journal.State = result.Digest(), "staged"
	return s.save()
}

func syncPlan(input, output map[string]string, result *Deployment) []SyncPath {
	var changes []SyncPath
	paths := make(map[string]bool)
	for path := range input {
		if !result.excluded(path) {
			paths[path] = true
		}
	}
	for path := range output {
		paths[path] = true
	}
	for path := range paths {
		if input[path] != output[path] {
			changes = append(changes, SyncPath{Path: path, Old: input[path], New: output[path]})
		}
	}
	// Remove old files before additions so file/directory and rename transitions
	// have a deterministic application plan. Every original remains in backup.
	slices.SortFunc(changes, func(a, b SyncPath) int {
		if (a.New == "") != (b.New == "") {
			if a.New == "" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	return changes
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
		if err := s.verifyInstalledPolicies(); err != nil {
			return err
		}
		if err := s.verifyDurableWorkspace(s.Journal.Result, barrier); err != nil {
			return err
		}
		return s.verifyInstalledPolicies()
	}
	if s.Journal.State != "staged" && s.Journal.State != "applying" {
		return errors.New("source synchronization has no staged apply plan")
	}
	if err := s.checkApplyProjection(); err != nil {
		return err
	}
	if err := s.probeReplacements(s.Journal.Paths); err != nil {
		return err
	}
	if s.Journal.State == "staged" {
		if !s.bindingMatches(s.Journal.Binding) {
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
	if s.renameOriginal != nil {
		if err := s.checkApplyingFence(); err != nil {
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
	if err := s.verifyInstalledPolicies(); err != nil {
		return err
	}
	s.Journal.State = "files_applied"
	return s.save()
}

func syncBackupPath(name string) string {
	key := sha256.Sum256([]byte(name))
	return filepath.Join(".airlock", "local", "source-sync", "backup", hex.EncodeToString(key[:]))
}

func (s *SourceSync) applyPath(path SyncPath, barrier func(*os.File) error) error {
	backup := syncBackupPath(path.Path)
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
	policy := deploymentPolicy(path.Path) && path.Old != "" && path.New != ""
	if policy && s.renameOriginal != nil {
		if err := s.checkPolicyReceipt(path, false); err != nil {
			return err
		}
	}
	actual, err := s.sourceFingerprint(destination)
	if err != nil {
		return err
	}
	if actual == path.New {
		if path.Old != "" {
			if policy && s.exchange != nil {
				if err := s.finishPolicyExchange(backup, barrier); err != nil {
					return err
				}
			}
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
	replacePolicy := policy && s.exchange != nil
	if replacePolicy && actual == "" {
		// A backup-only receipt can resume with a no-replace link. An
		// outstanding exchange also owns a displaced entry; never skip it.
		if _, err := s.fsRoot.Lstat(backup + ".next"); !errors.Is(err, os.ErrNotExist) {
			return ErrSyncLocalChanged
		}
		replacePolicy = false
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
			switch {
			case replacePolicy:
				err = s.fsRoot.Link(destination, backup)
			case s.renameOriginal != nil:
				err = s.preserveOriginal(destination, backup, path.Old)
			case policy:
				return errors.ErrUnsupported
			default:
				err = s.fsRoot.Rename(destination, backup)
			}
			if err != nil {
				return err
			}
			old, err = s.sourceFingerprint(backup)
			if err != nil || old != path.Old {
				// Retain a racing editor's bytes in backup. Never overwrite a new
				// destination while attempting rollback.
				if s.renameOriginal != nil && err == nil && old != "" {
					return errors.Join(ErrSyncLocalChanged, s.flushApplyBackup(backup, old, barrier), s.flushApplyParents(path.Path, barrier))
				}
				return ErrSyncLocalChanged
			}
		} else if old != path.Old || s.renameOriginal != nil && actual != "" {
			return ErrSyncLocalChanged
		}
		if err := s.flushApplyBackup(backup, path.Old, barrier); err != nil {
			return err
		}
		if err := s.flushApplyParents(path.Path, barrier); err != nil {
			return err
		}
		if s.renameOriginal != nil {
			if saved, err := s.sourceFingerprint(backup); err != nil || saved != path.Old {
				return ErrSyncLocalChanged
			}
		}
	}
	if path.New == "" {
		return nil
	}
	staged := filepath.Join(".airlock", "local", "source-sync", "result", filepath.FromSlash(path.Path))
	if actual, err := s.sourceFingerprint(staged); err != nil || actual != path.New {
		return errors.New("staged reconciliation source changed")
	}
	if replacePolicy {
		if err := s.replacePolicy(path, staged, backup, destination, barrier); err != nil {
			return err
		}
	} else if err := s.fsRoot.Link(staged, destination); err != nil {
		return fmt.Errorf("install source without replacement: %w", errors.Join(ErrSyncLocalChanged, err))
	}
	if err := s.flushApplyFile(destination, barrier); err != nil {
		return err
	}
	if policy && s.renameOriginal != nil {
		if err := s.checkPolicyReceipt(path, true); err != nil {
			return err
		}
	}
	return s.flushApplyParents(path.Path, barrier)
}

func (s *SourceSync) replacePolicy(change SyncPath, staged, backup, destination string, barrier func(*os.File) error) error {
	pending := backup + ".next"
	if err := s.fsRoot.Link(staged, pending); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	for _, pair := range []struct{ a, b, want string }{
		{pending, staged, change.New},
		{destination, backup, change.Old},
	} {
		a, err := s.fsRoot.Lstat(pair.a)
		if err != nil {
			return err
		}
		b, err := s.fsRoot.Lstat(pair.b)
		if err != nil || !os.SameFile(a, b) {
			return ErrSyncLocalChanged
		}
		if actual, err := s.sourceFingerprint(pair.a); err != nil || actual != pair.want {
			return ErrSyncLocalChanged
		}
	}
	// Persist the pending link before swapping. An editor can still replace
	// destination after the checks above; exchange retains that exact inode.
	if err := s.flushApplyParents(pending, barrier); err != nil {
		return err
	}
	from, err := s.fsRoot.OpenFile(filepath.Dir(pending), os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := s.fsRoot.OpenFile(filepath.Dir(destination), os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	defer to.Close()
	if err := s.exchange(int(from.Fd()), filepath.Base(pending), int(to.Fd()), filepath.Base(destination)); err != nil {
		return fmt.Errorf("policy replacement requires atomic file exchange: %w", err)
	}
	return s.finishPolicyExchange(backup, barrier)
}

// Only the original backup inode may be unlinked after publication. A
// different displaced entry belongs to a racing writer, even for equal bytes.
func (s *SourceSync) finishPolicyExchange(backup string, barrier func(*os.File) error) error {
	pending := backup + ".next"
	displaced, err := s.fsRoot.Lstat(pending)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.flushApplyParents(pending, barrier); err != nil {
		return err
	}
	original, err := s.fsRoot.Lstat(backup)
	if err != nil || !os.SameFile(original, displaced) {
		return fmt.Errorf("%w: displaced policy retained at %s; preserve it outside the workspace before resuming", ErrSyncLocalChanged, pending)
	}
	if err := s.fsRoot.Remove(pending); err != nil {
		return err
	}
	return s.flushApplyParents(backup, barrier)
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
			if !deleted {
				return ErrSyncLocalChanged
			}
			actual, err := s.sourceFingerprint(filepath.FromSlash(name))
			if err != nil || actual != want {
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
	data, err := s.readBinding()
	return err == nil && bytes.Equal(data, want)
}

func (s *SourceSync) readBinding() ([]byte, error) {
	const name = ".airlock/local/agent.toml"
	if err := syncSafeRootParents(s.fsRoot, name, false); err != nil {
		return nil, err
	}
	info, err := s.fsRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("source synchronization binding is not a regular file")
	}
	f, err := s.fsRoot.OpenFile(name, os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(ErrSyncLocalChanged, err, f.Close())
	}
	data, err := io.ReadAll(f)
	return data, errors.Join(err, f.Close())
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

func conflictFingerprints(root string) (map[string]string, error) {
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
	d, err := snapshotDeployment(src)
	if err != nil {
		return err
	}
	return syncCopySnapshot(d, dst, barrier)
}

func syncCopySnapshot(d *Deployment, dst string, barrier func(*os.File) error) error {
	files := d.files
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
		data := d.content[file.Path]
		if actual, err := syncFingerprint(path); err != nil {
			return err
		} else if actual != "" {
			want := deploymentFingerprint(file, data)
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
