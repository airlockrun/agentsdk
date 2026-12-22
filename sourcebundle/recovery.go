package sourcebundle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

const recoveryProtocol = "airlock-source-recovery.v1"

// ErrRecoveryExecutableBusy leaves the completed journal intact for the launcher
// to finish cleanup after the retained process exits on Windows.
var ErrRecoveryExecutableBusy = errors.New("source recovered; airlock recover must finish executable cleanup after this process exits")

type RecoveryExecutable struct {
	Protocol  string `json:"protocol"`
	Workspace string `json:"workspace"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}

func recoveryBinaryName() string {
	if runtime.GOOS == "windows" {
		return "recovery-cli.exe"
	}
	return "recovery-cli"
}

func (s *SourceSync) RecoveryExecutablePath() string {
	return filepath.Join(s.Area, recoveryBinaryName())
}

func executableDigest(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("source recovery executable is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return "", 0, err
	}
	if n != info.Size() {
		return "", 0, errors.New("source recovery executable changed while hashing")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// RetainExecutable prepares exactly one immutable copy before source mutation.
// A mismatched existing copy is retained, never replaced or accumulated.
func (s *SourceSync) RetainExecutable(executable string) error {
	digest, size, err := executableDigest(executable)
	if err != nil {
		return err
	}
	want := RecoveryExecutable{Protocol: recoveryProtocol, Workspace: s.Root, SHA256: digest, Size: size}
	const descriptor = ".airlock/local/source-sync/executable.json"
	if raw, err := s.fsRoot.ReadFile(descriptor); err == nil {
		var current RecoveryExecutable
		if json.Unmarshal(raw, &current) != nil || current != want {
			return errors.New("a different source recovery executable is retained; use airlock recover without replacing it")
		}
		_, err := s.ValidateRecoveryExecutable()
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if s.Journal.ID != "" {
		return errors.New("active source journal has no executable identity; retain all files and inspect without guessing a CLI version")
	}
	target := filepath.Join(".airlock", "local", "source-sync", recoveryBinaryName())
	if existing, _, err := executableDigest(s.RecoveryExecutablePath()); err == nil {
		if existing != digest {
			return errors.New("unrecognized recovery executable is retained; refusing replacement")
		}
		// A crash can leave complete bytes before the executable's data flush
		// or descriptor commit. Reusing an orphan still requires durability.
		retained, err := s.fsRoot.OpenFile(target, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		if err := errors.Join(retained.Sync(), retained.Close()); err != nil {
			return err
		}
		if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		in, err := os.Open(executable)
		if err != nil {
			return err
		}
		out, err := s.fsRoot.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			in.Close()
			return err
		}
		if err := out.Chmod(0700); err != nil {
			out.Close()
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		if err := errors.Join(copyErr, out.Sync(), out.Close(), in.Close()); err != nil {
			return err
		}
		actual, _, err := executableDigest(s.RecoveryExecutablePath())
		if err != nil || actual != digest {
			return errors.New("retained executable copy failed verification; data is retained for inspection")
		}
		if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(want)
	if err != nil {
		return err
	}
	return syncWriteFile(s.fsRoot, descriptor, raw)
}

// ValidateRecoveryExecutable never accepts a path from journal JSON.
func (s *SourceSync) ValidateRecoveryExecutable() (RecoveryExecutable, error) {
	var descriptor RecoveryExecutable
	raw, err := s.fsRoot.ReadFile(".airlock/local/source-sync/executable.json")
	if err != nil {
		return descriptor, err
	}
	if err := json.Unmarshal(raw, &descriptor); err != nil {
		return descriptor, err
	}
	if descriptor.Protocol != recoveryProtocol || descriptor.Workspace != s.Root || len(descriptor.SHA256) != 64 || descriptor.Size <= 0 {
		return descriptor, errors.New("source recovery executable descriptor identity differs")
	}
	digest, size, err := executableDigest(s.RecoveryExecutablePath())
	if err != nil {
		return descriptor, err
	}
	if digest != descriptor.SHA256 || size != descriptor.Size {
		return descriptor, errors.New("source recovery executable integrity mismatch; no files were changed")
	}
	if info, err := os.Lstat(s.RecoveryExecutablePath()); err != nil {
		return descriptor, err
	} else if runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0 {
		return descriptor, errors.New("retained source recovery executable has no execute permission; files were not changed")
	}
	if s.Journal.ID != "" && s.Journal.ExecutableSHA256 != descriptor.SHA256 {
		return descriptor, errors.New("source journal does not bind this exact recovery executable")
	}
	return descriptor, nil
}

// cleanupRecoveryExecutable removes only a checksum-verified retained copy.
// Windows cannot unlink a running executable, so its launcher finalizes after
// child exit while retaining the same operation lock and validation rules.
func (s *SourceSync) finishExecutableCleanup() error {
	if s.Journal.State != "executable_cleanup" {
		return errors.New("source executable cleanup requires its durable completion receipt")
	}
	var state string
	var err error
	switch s.Journal.ProjectionVersion {
	case 0:
		state, err = Digest(s.Root)
	case DeploymentVersion:
		state, err = DeploymentDigest(s.Root)
	default:
		return errors.New("unsupported source recovery projection")
	}
	if err != nil || state != s.Journal.Result || !s.bindingMatches(s.Journal.NewBinding) {
		return ErrSyncLocalChanged
	}
	if err := s.removeRecoveryExecutable(s.Journal.ExecutableSHA256); err != nil {
		return err
	}
	if err := s.fsRoot.Remove(".airlock/local/source-sync/journal.json"); err != nil {
		return err
	}
	s.Journal = SyncJournal{}
	return syncRootDirectory(s.fsRoot, ".airlock/local/source-sync")
}

func (s *SourceSync) removeRecoveryExecutable(expected string) error {
	const descriptorPath = ".airlock/local/source-sync/executable.json"
	if raw, err := s.fsRoot.ReadFile(descriptorPath); err == nil {
		var descriptor RecoveryExecutable
		if json.Unmarshal(raw, &descriptor) != nil || descriptor.Protocol != recoveryProtocol || descriptor.Workspace != s.Root || descriptor.SHA256 != expected {
			return errors.New("source executable cleanup descriptor identity differs; data is retained")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	path := filepath.Join(".airlock", "local", "source-sync", recoveryBinaryName())
	if actual, _, err := executableDigest(s.RecoveryExecutablePath()); err == nil {
		if expected == "" || actual != expected {
			return errors.New("source executable cleanup integrity differs; data is retained")
		}
		if err := s.fsRoot.Remove(path); err != nil {
			if runtime.GOOS == "windows" {
				running, runningErr := os.Executable()
				image, imageErr := os.Stat(running)
				retained, retainedErr := os.Stat(s.RecoveryExecutablePath())
				if runningErr == nil && imageErr == nil && retainedErr == nil && os.SameFile(image, retained) {
					return errors.Join(ErrRecoveryExecutableBusy, err)
				}
			}
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncRootDirectory(s.fsRoot, ".airlock/local/source-sync"); err != nil {
		return err
	}
	if err := s.fsRoot.Remove(descriptorPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncRootDirectory(s.fsRoot, ".airlock/local/source-sync")
}

// CleanupUnstartedExecutable is explicit launcher cleanup for a crash before
// Begin saves the operation. It never removes input, originals or other files.
func (s *SourceSync) CleanupUnstartedExecutable() error {
	if s.Journal.ID != "" {
		return errors.New("an active operation must be recovered before executable cleanup")
	}
	raw, err := s.fsRoot.ReadFile(".airlock/local/source-sync/executable.json")
	if err != nil {
		return err
	}
	var descriptor RecoveryExecutable
	if json.Unmarshal(raw, &descriptor) != nil || descriptor.Protocol != recoveryProtocol || descriptor.Workspace != s.Root || len(descriptor.SHA256) != 64 {
		return errors.New("unstarted executable descriptor identity differs")
	}
	return s.removeRecoveryExecutable(descriptor.SHA256)
}

// VerifyRunningRecovery binds the explicit dispatch to the journal and actual
// process image again after acquiring the ordinary source-operation lock.
func (s *SourceSync) VerifyRunningRecovery(id, digest string) error {
	descriptor, err := s.ValidateRecoveryExecutable()
	if err != nil {
		return err
	}
	if s.Journal.ID != id || digest != descriptor.SHA256 {
		return errors.New("source recovery dispatch identity changed")
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	actual, _, err := executableDigest(path)
	if err != nil || actual != digest {
		return errors.New("running recovery executable does not match the retained identity")
	}
	return nil
}
