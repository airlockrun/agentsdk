package sourcebundle

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// The lock fences live readers and the durable applying receipt fences
// readers after a crash, including while a policy is only in backup.
func (s *SourceSync) checkApplyingFence() error {
	const area = ".airlock/local/source-sync/"
	if s.Journal.State != "applying" || !s.lock.Locked() {
		return ErrSyncLocalChanged
	}
	held, err := s.lock.Stat()
	if err != nil {
		return err
	}
	current, err := s.fsRoot.Lstat(area + "lock")
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(held, current) {
		return ErrSyncLocalChanged
	}
	if info, err := s.fsRoot.Lstat(area + "journal.json"); err != nil || !info.Mode().IsRegular() {
		return ErrSyncLocalChanged
	}
	want, err := json.Marshal(s.Journal)
	if err != nil {
		return err
	}
	raw, err := s.fsRoot.ReadFile(area + "journal.json")
	if err != nil || !bytes.Equal(raw, want) {
		return ErrSyncLocalChanged
	}
	return nil
}

// Probe the two no-replace operations using only private, exclusive names.
// The stage and backup directories can reside on different mounts.
func (s *SourceSync) probeRenameLink(dir, backupDir string) (err error) {
	parent, err := s.probeParent(dir)
	if err != nil {
		return err
	}
	stage, err := s.probeParent(filepath.Join(".airlock/local/source-sync/result", dir))
	if err != nil {
		return err
	}
	var owned []os.FileInfo
	var paths []string
	defer func() {
		for _, name := range paths {
			info, statErr := s.fsRoot.Lstat(name)
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			if statErr != nil {
				err = errors.Join(err, statErr)
				continue
			}
			ours := false
			for _, original := range owned {
				if os.SameFile(info, original) {
					ours = true
					break
				}
			}
			if !ours {
				err = errors.Join(err, ErrSyncLocalChanged)
				continue
			}
			err = errors.Join(err, s.fsRoot.Remove(name))
		}
	}()
	for _, directory := range []string{parent, stage} {
		name := filepath.Join(directory, ".airlock-exchange-"+rand.Text())
		f, err := s.fsRoot.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		info, statErr := f.Stat()
		if statErr == nil {
			owned = append(owned, info)
			paths = append(paths, name)
		}
		if err := errors.Join(statErr, f.Close()); err != nil {
			return err
		}
	}
	destination, staged := paths[0], paths[1]
	backup := filepath.Join(backupDir, ".airlock-exchange-"+rand.Text())
	if err := s.fsRoot.Link(staged, backup); err != nil {
		return err
	}
	paths = append(paths, backup)
	if err := s.renameVerified(destination, backup, owned[0]); !errors.Is(err, os.ErrExist) {
		return errors.Join(errors.ErrUnsupported, err)
	}
	if err := s.fsRoot.Link(staged, destination); !errors.Is(err, os.ErrExist) {
		return errors.Join(errors.ErrUnsupported, err)
	}
	if !s.sameSourceFile(staged, backup) {
		return ErrSyncLocalChanged
	}
	if err := s.fsRoot.Remove(backup); err != nil {
		return err
	}
	if err := s.renameVerified(destination, backup, owned[0]); err != nil {
		return err
	}
	if err := s.fsRoot.Link(staged, destination); err != nil {
		return err
	}
	if !s.sameSourceFile(staged, destination) {
		return errors.ErrUnsupported
	}
	return nil
}

func (s *SourceSync) sameSourceFile(a, b string) bool {
	first, err := s.fsRoot.Lstat(a)
	if err != nil || !first.Mode().IsRegular() {
		return false
	}
	second, err := s.fsRoot.Lstat(b)
	return err == nil && second.Mode().IsRegular() && os.SameFile(first, second)
}

func (s *SourceSync) preserveOriginal(name, backup, want string) error {
	f, err := s.fsRoot.OpenFile(name, os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.Join(ErrSyncLocalChanged, err, f.Close())
	}
	actual, err := syncFileFingerprint(f, info)
	if err != nil || actual != want {
		return errors.Join(ErrSyncLocalChanged, err)
	}
	return s.renameVerified(name, backup, info)
}

func (s *SourceSync) renameVerified(source, backup string, expected os.FileInfo) error {
	from, err := s.fsRoot.OpenFile(filepath.Dir(source), os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := s.fsRoot.OpenFile(filepath.Dir(backup), os.O_RDONLY|deploymentOpenFlags, 0)
	if err != nil {
		return err
	}
	defer to.Close()
	if err := s.renameOriginal(from, filepath.Base(source), to, filepath.Base(backup), expected); err != nil {
		return err
	}
	saved, err := s.fsRoot.Lstat(backup)
	if err != nil || !saved.Mode().IsRegular() || !os.SameFile(saved, expected) {
		return errors.Join(ErrSyncLocalChanged, err)
	}
	return nil
}

func (s *SourceSync) verifyInstalledPolicies() error {
	if s.renameOriginal == nil || s.Journal.ResolutionID != "" {
		return nil
	}
	for _, change := range s.Journal.Paths {
		if deploymentPolicy(change.Path) && change.Old != "" && change.New != "" {
			if err := s.checkPolicyReceipt(change, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only an untouched original, a verified backup-only interruption, or a
// staged hardlink plus its backup can belong to a rename/link operation.
func (s *SourceSync) checkPolicyReceipt(change SyncPath, installed bool) error {
	backup := syncBackupPath(change.Path)
	if err := syncSafeRootParents(s.fsRoot, backup, false); err != nil {
		return err
	}
	if _, err := s.fsRoot.Lstat(backup + ".next"); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: unexpected policy exchange evidence", ErrSyncLocalChanged)
	}
	old, err := s.sourceFingerprint(backup)
	if err != nil {
		return err
	}
	name := filepath.FromSlash(change.Path)
	actual, err := s.sourceFingerprint(name)
	if err != nil {
		return err
	}
	if !installed && old == "" && actual == change.Old {
		return nil
	}
	if old != change.Old || !installed && s.Journal.State != "applying" {
		return ErrSyncLocalChanged
	}
	if !installed && actual == "" {
		return nil
	}
	if actual != change.New || !s.sameSourceFile(name, filepath.Join(".airlock/local/source-sync/result", name)) {
		return ErrSyncLocalChanged
	}
	return nil
}
