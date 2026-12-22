package sourcebundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// SyncState binds a source digest to the file selection used by its revision.
// Version zero denotes an unversioned historical source archive.
type SyncState struct {
	State             string `json:"state"`
	ProjectionVersion int    `json:"projectionVersion"`
}

// The binding bytes include the exact origin, remote, runtime, ETag and
// revision. Bind both versions without duplicating their contents in Request.
func (s *SourceSync) pullRequest(j SyncJournal) ([]byte, error) {
	return json.Marshal(struct {
		ID, Workspace       string
		Input, Result       SyncState
		Binding, NewBinding [sha256.Size]byte
	}{
		ID: j.ID, Workspace: s.Root,
		Input:   SyncState{j.InputState, j.InputProjectionVersion},
		Result:  SyncState{j.Result, j.ProjectionVersion},
		Binding: sha256.Sum256(j.Binding), NewBinding: sha256.Sum256(j.NewBinding),
	})
}

func (s *SourceSync) verifyPullRequest() error {
	j := s.Journal
	want, err := s.pullRequest(j)
	if err != nil || !j.Pull || j.ID == "" || j.InputState == "" || j.Result == "" ||
		len(j.NewBinding) == 0 || !bytes.Equal(want, j.Request) {
		return errors.New("retained pull identity differs; preserve the workspace and recovery data")
	}
	return nil
}

func syncSnapshot(root string, version int) (*Deployment, error) {
	switch version {
	case 0:
		return scanDeployment(root, sourceGrammar, nil)
	case DeploymentVersion:
		return snapshotDeployment(root)
	default:
		return nil, errors.New("unsupported synchronization projection")
	}
}

// SyncDigest evaluates a workspace using the specified revision's projection.
func SyncDigest(root string, version int) (string, error) {
	d, err := syncSnapshot(root, version)
	if err != nil {
		return "", err
	}
	return d.Digest(), nil
}

func deploymentFingerprint(file File, data []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "%t\x00", file.Mode&0o111 != 0)
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func (d *Deployment) fingerprints() map[string]string {
	out := make(map[string]string, len(d.files))
	for _, file := range d.files {
		out[file.Path] = deploymentFingerprint(file, d.content[file.Path])
	}
	return out
}

// A policy edit must not bring a private subtree into the deployment, even
// when no incoming file has its name. Inspect names only, pruning at the
// first exclusion under either policy.
func (s *SourceSync) protectLocal(old, next *Deployment) error {
	return fs.WalkDir(s.fsRoot.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if !fixedExcluded(name) && !next.excluded(name) {
			if !old.excluded(name) {
				if s.Journal.State == "applying" && deploymentPolicy(name) {
					// A policy can be between backup and installation. Never
					// traverse the workspace under that incomplete policy.
					info, err := entry.Info()
					if err != nil || !info.Mode().IsRegular() || info.Size() > deploymentMaxPolicyBytes {
						return ErrSyncLocalChanged
					}
					actual, err := s.sourceFingerprint(filepath.FromSlash(name))
					if err != nil || !old.matchesFile(name, actual) && !next.matchesFile(name, actual) {
						return ErrSyncLocalChanged
					}
				}
				return nil
			}
			// A resumed application can already have installed an incoming
			// file in a previously absent, excluded location.
			if s.Journal.State == "applying" {
				if entry.IsDir() {
					return nil
				}
				staged, err := s.fsRoot.Lstat(filepath.Join(".airlock/local/source-sync/result", filepath.FromSlash(name)))
				current, statErr := entry.Info()
				if err == nil && statErr == nil && staged.Mode().IsRegular() && os.SameFile(staged, current) {
					return nil
				}
			}
			return errors.New("source policy change would expose or replace excluded local data; preserve it outside this workspace before retrying")
		}
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if _, replacing := next.content[parent]; replacing {
				return errors.New("incoming file would replace a directory containing excluded local data")
			}
		}
		if !fixedExcluded(name) && old.excluded(name) && !stableExclusion(old, next, name) {
			return errors.New("changing multiple ignore policies could temporarily expose excluded local data; separate the policy changes before pulling")
		}
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
}

// Check every complete policy combination between replacements. During
// a backup-only interval the writer lock and pending journal fence Airlock
// readers; external readers can observe a missing policy on Windows.
func stableExclusion(old, next *Deployment, name string) bool {
	oldAir := Deployment{grammar: old.grammar, airlock: old.airlock}
	newAir := Deployment{grammar: next.grammar, airlock: next.airlock}
	if oldAir.excluded(name) && newAir.excluded(name) {
		return true
	}
	changed := 0
	for dir := path.Dir(name); ; dir = path.Dir(dir) {
		policy := path.Join(dir, ".gitignore")
		if !bytes.Equal(old.content[policy], next.content[policy]) {
			changed++
		}
		if dir == "." {
			break
		}
	}
	oldGit := Deployment{grammar: old.grammar, git: old.git}
	newGit := Deployment{grammar: next.grammar, git: next.git}
	return (changed == 0 || changed == 1 && old.grammar == next.grammar) &&
		oldGit.excluded(name) && newGit.excluded(name)
}

func (d *Deployment) matchesFile(name, fingerprint string) bool {
	i, found := slices.BinarySearchFunc(d.files, name, func(f File, name string) int {
		return strings.Compare(f.Path, name)
	})
	return found && deploymentFingerprint(d.files[i], d.content[name]) == fingerprint
}

func (s *SourceSync) checkApplyProjection() error {
	if !s.Journal.Pull && s.Journal.ProjectionVersion != DeploymentVersion {
		return errors.New("source synchronization requires its recorded deployment projection")
	}
	inputRoot := s.Root
	if s.Journal.State == "applying" {
		inputRoot = filepath.Join(s.Area, "input")
	}
	input, err := syncSnapshot(inputRoot, s.Journal.InputProjectionVersion)
	if err != nil {
		return err
	}
	if input.Digest() != s.Journal.InputState {
		return ErrSyncLocalChanged
	}
	result, err := syncSnapshot(filepath.Join(s.Area, "result"), s.Journal.ProjectionVersion)
	if err != nil {
		return err
	}
	if result.Digest() != s.Journal.Result {
		return ErrSyncLocalChanged
	}
	if s.Journal.Pull {
		if !s.bindingMatches(s.Journal.Binding) || !slices.Equal(syncPlan(input.fingerprints(), result.fingerprints(), result), s.Journal.Paths) {
			return ErrSyncLocalChanged
		}
	}
	if s.Journal.InputProjectionVersion == 0 && s.Journal.ProjectionVersion == DeploymentVersion {
		projected, err := snapshotDeployment(inputRoot)
		if err != nil {
			return err
		}
		if err := s.protectLocal(projected, result); err != nil {
			return err
		}
	}
	return s.protectLocal(input, result)
}

// resolutionDigest checks edited policies against the applied result before
// any resolution input can be frozen or sent. Staging links may share an inode
// with edited files, so only the durable receipt supplies the applied policy.
func (s *SourceSync) resolutionDigest() (string, error) {
	if s.Journal.ProjectionVersion != DeploymentVersion {
		return "", errors.New("source resolution requires its recorded deployment projection")
	}
	old := &Deployment{grammar: deploymentGrammar, content: s.Journal.ResultPolicies}
	var names []string
	for name := range old.content {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int {
		return strings.Count(a, "/") - strings.Count(b, "/")
	})
	for _, name := range names {
		base := path.Dir(name)
		if base == "." {
			base = ""
		}
		rules := &old.git
		if name == ".airlockignore" {
			rules = &old.airlock
		}
		if err := old.compilePolicy(base, name, rules); err != nil {
			return "", err
		}
	}
	next, err := snapshotDeployment(s.Root)
	if err != nil {
		return "", err
	}
	if err := s.protectLocal(old, next); err != nil {
		return "", err
	}
	return next.Digest(), nil
}

// StagePull freezes an already downloaded revision, the local input and the
// final binding. No workspace path changes before the durable staged receipt.
func (s *SourceSync) StagePull(source string, localState, incoming SyncState, binding []byte) error {
	if s.Journal.ID != "" {
		return errors.New("pending source reconciliation prevents pull")
	}
	if len(binding) == 0 {
		return errors.New("pull requires a final source binding")
	}
	original, err := s.readBinding()
	if err != nil {
		return err
	}
	local, err := syncSnapshot(s.Root, localState.ProjectionVersion)
	if err != nil {
		return err
	}
	next, err := syncSnapshot(source, incoming.ProjectionVersion)
	if err != nil {
		return err
	}
	if local.Digest() != localState.State || next.Digest() != incoming.State {
		return ErrSyncLocalChanged
	}
	output := next.fingerprints()
	if err := validateSyncResultPaths(output); err != nil {
		return err
	}
	if err := s.protectLocal(local, next); err != nil {
		return err
	}
	if localState.ProjectionVersion == 0 && incoming.ProjectionVersion == DeploymentVersion {
		projected, err := snapshotDeployment(s.Root)
		if err != nil {
			return err
		}
		if err := s.protectLocal(projected, next); err != nil {
			return err
		}
	}
	plan := syncPlan(local.fingerprints(), output, next)
	preflight := SourceSync{fsRoot: s.fsRoot, Journal: SyncJournal{Paths: plan}}
	for _, change := range plan {
		if err := preflight.preflightPath(change); err != nil {
			return err
		}
	}
	if err := s.probeReplacements(plan); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if err := s.RetainExecutable(executable); err != nil {
		return err
	}
	if err := s.startJournal(SyncJournal{
		ID: uuid.NewString(), Pull: true, State: "preparing", Result: incoming.State,
		InputState: localState.State, InputProjectionVersion: localState.ProjectionVersion,
		ProjectionVersion: incoming.ProjectionVersion, Binding: original, NewBinding: slices.Clone(binding),
	}); err != nil {
		return err
	}
	input := filepath.Join(s.Area, "input")
	if err := syncCopySnapshot(local, input, fileBarrier); err != nil {
		return err
	}
	if state, err := SyncDigest(input, localState.ProjectionVersion); err != nil || state != localState.State {
		return ErrSyncLocalChanged
	}
	return s.stageSnapshots(local, next)
}

// FinishPull applies the exact durable plan and commits its bound provenance.
// Recovery calls this only under explicit user dispatch, without a new download.
func (s *SourceSync) FinishPull() error {
	if err := s.verifyPullRequest(); err != nil {
		return err
	}
	switch s.Journal.State {
	case "preparing", "restarting":
		return errors.New("pull staging is incomplete; run airlock recover --restart to retain the partial snapshot before a separate pull")
	case "complete", "cleaning", "executable_cleanup":
		return s.Cleanup()
	case "staged", "applying", "files_applied":
	default:
		return errors.New("unknown pull recovery phase")
	}
	if err := s.CommitBinding(s.Journal.NewBinding); err != nil {
		return err
	}
	return s.Cleanup()
}

// RetirePull preserves an incomplete or unapplied snapshot for inspection.
// It never starts another operation or retires a partially applied workspace.
func (s *SourceSync) RetirePull() error {
	if err := s.verifyPullRequest(); err != nil {
		return err
	}
	switch s.Journal.State {
	case "preparing", "staged", "restarting":
	default:
		return errors.New("pull application has started; resume the exact operation without --restart")
	}
	if err := s.RetainForRestart(); err != nil {
		return err
	}
	return s.CleanupUnstartedExecutable()
}
