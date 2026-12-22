package sourcebundle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

type sourceFileOps struct {
	exchange       func(int, string, int, string) error
	renameOriginal func(*os.File, string, *os.File, string, os.FileInfo) error
}

// Probe the mount that will contain a new directory, without creating any
// planned source directories or following a link during recovery.
func (s *SourceSync) probeParent(dir string) (string, error) {
	parent := "."
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		next := filepath.Join(parent, part)
		info, err := s.fsRoot.Lstat(next)
		if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular() {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", ErrSyncLocalChanged
		}
		parent = next
	}
	return parent, nil
}

// Probe each directory pair, not just each device: separate mounts of the
// same device can reject exchange. Recovery cannot rely on a previous probe.
func (s *SourceSync) probeReplacements(plan []SyncPath) error {
	checked := make(map[string]bool)
	for _, change := range plan {
		policy := change.Old != "" && change.New != "" && deploymentPolicy(change.Path)
		if !policy && s.renameOriginal == nil {
			continue
		}
		if s.exchange == nil && s.renameOriginal == nil {
			return fmt.Errorf("policy replacement requires atomic file exchange: %w", errors.ErrUnsupported)
		}
		dir := filepath.Dir(filepath.FromSlash(change.Path))
		if policy {
			if err := syncSafeRootParents(s.fsRoot, change.Path, false); err != nil {
				return err
			}
			if s.renameOriginal != nil {
				if err := s.checkPolicyReceipt(change, false); err != nil {
					return err
				}
			}
		}
		if checked[dir] {
			continue
		}
		if err := s.probeReplacement(dir); err != nil {
			return fmt.Errorf("source replacement preflight in %s: %w", dir, err)
		}
		checked[dir] = true
	}
	return nil
}

func (s *SourceSync) probeReplacement(dir string) (err error) {
	const backup = ".airlock/local/source-sync/backup"
	if err := syncSafeRootParents(s.fsRoot, backup+"/probe", false); err != nil {
		return err
	}
	// A backup directory created during apply inherits its parent's mount.
	backupDir, err := s.probeParent(backup)
	if err != nil {
		return err
	}
	if s.renameOriginal != nil {
		return s.probeRenameLink(dir, backupDir)
	}
	from, err := s.fsRoot.OpenRoot(backupDir)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := s.fsRoot.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer to.Close()

	var originals [2]os.FileInfo
	var names [2]string
	var dirs [2]*os.File
	for i, root := range []*os.Root{from, to} {
		dirs[i], err = root.Open(".")
		if err != nil {
			return err
		}
		defer dirs[i].Close()
		name := ".airlock-exchange-" + uuid.NewString()
		names[i] = name
		var file *os.File
		file, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		defer func() {
			// A concurrent replacement is not ours to delete.
			if originals[i] == nil {
				originals[i], _ = file.Stat()
			}
			info, statErr := root.Lstat(name)
			if statErr != nil || !os.SameFile(info, originals[0]) && !os.SameFile(info, originals[1]) {
				err = errors.Join(err, ErrSyncLocalChanged, statErr)
				return
			}
			err = errors.Join(err, root.Remove(name))
		}()
		originals[i], err = file.Stat()
		if err != nil {
			return err
		}
	}
	if err := s.exchange(int(dirs[0].Fd()), names[0], int(dirs[1].Fd()), names[1]); err != nil {
		return err
	}
	for i, root := range []*os.Root{from, to} {
		info, err := root.Lstat(names[i])
		if err != nil || !os.SameFile(info, originals[1-i]) {
			return errors.Join(errors.ErrUnsupported, err)
		}
	}
	return nil
}
