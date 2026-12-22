package sourcebundle

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// syncObjectBarrier commits the object verified by the caller, not a replacement
// that happens to occupy its name while the barrier is running.
func syncObjectBarrier(root *os.Root, path string, expected os.FileInfo, barrier func(*os.File) error) error {
	file, err := root.Open(filepath.FromSlash(path))
	if err != nil {
		return err
	}
	actual, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if !os.SameFile(expected, actual) || expected.Mode().Type() != actual.Mode().Type() {
		return errors.Join(ErrSyncLocalChanged, file.Close())
	}
	if err := barrier(file); err != nil {
		return errors.Join(err, file.Close())
	}
	current, err := root.Lstat(filepath.FromSlash(path))
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if !os.SameFile(expected, current) || expected.Mode().Type() != current.Mode().Type() {
		return errors.Join(ErrSyncLocalChanged, file.Close())
	}
	return file.Close()
}

func (s *SourceSync) flushApplyFile(path string, barrier func(*os.File) error) error {
	info, err := s.fsRoot.Lstat(filepath.FromSlash(path))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrSyncLocalChanged
	}
	return syncObjectBarrier(s.fsRoot, path, info, barrier)
}

// A deletion can be hidden behind its planned file/directory replacement on
// resume. Commit the surviving ancestor names without recreating removed paths.
func (s *SourceSync) flushApplyParents(path string, barrier func(*os.File) error) error {
	parts := strings.Split(filepath.ToSlash(path), "/")
	directories := []string{"."}
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		info, err := s.fsRoot.Lstat(filepath.FromSlash(parent))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			directories = append(directories, parent)
			continue
		}
		if !info.Mode().IsRegular() {
			return ErrSyncLocalChanged
		}
		planned := false
		for _, entry := range s.Journal.Paths {
			if entry.Path == parent && entry.New != "" {
				actual, err := s.sourceFingerprint(filepath.FromSlash(parent))
				if err != nil {
					return err
				}
				if actual != entry.New {
					return ErrSyncLocalChanged
				}
				planned = true
				break
			}
		}
		if !planned {
			return ErrSyncLocalChanged
		}
		if err := syncObjectBarrier(s.fsRoot, parent, info, barrier); err != nil {
			return err
		}
		break
	}
	for _, directory := range slices.Backward(directories) {
		info, err := s.fsRoot.Lstat(filepath.FromSlash(directory))
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return ErrSyncLocalChanged
		}
		if err := syncObjectBarrier(s.fsRoot, directory, info, barrier); err != nil {
			return err
		}
	}
	return nil
}

func (s *SourceSync) flushApplyBackup(backup, expected string, barrier func(*os.File) error) error {
	actual, err := s.sourceFingerprint(backup)
	if err != nil {
		return err
	}
	if actual != expected || actual == "" {
		return ErrSyncLocalChanged
	}
	if err := s.flushApplyFile(backup, barrier); err != nil {
		return err
	}
	return s.flushApplyParents(backup, barrier)
}

// Digest equality selects the bytes to retain; it is not a durability receipt.
// Flush every selected file, including unchanged files and explicit resolution
// edits, followed by its directory chain and surviving deletion parents. Object
// identity and the final digest are rechecked before callers advance or clean.
func (s *SourceSync) verifyDurableWorkspace(expected string, barrier func(*os.File) error) error {
	d, err := syncSnapshot(s.Root, s.Journal.ProjectionVersion)
	if err != nil {
		return err
	}
	if d.Digest() != expected {
		return ErrSyncLocalChanged
	}
	files := d.files
	identities := make(map[string]os.FileInfo)
	directories := make(map[string]bool)
	record := func(path string, directory bool) error {
		info, err := s.fsRoot.Lstat(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
			return ErrSyncLocalChanged
		}
		if before, exists := identities[path]; exists && !os.SameFile(before, info) {
			return ErrSyncLocalChanged
		}
		identities[path] = info
		if directory {
			directories[path] = true
		}
		return nil
	}
	if err := record(".", true); err != nil {
		return err
	}
	for _, file := range files {
		if err := record(file.Path, false); err != nil {
			return err
		}
		for parent := filepath.ToSlash(filepath.Dir(file.Path)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
			if err := record(parent, true); err != nil {
				return err
			}
		}
	}
	for _, path := range s.Journal.Paths {
		parts := strings.Split(path.Path, "/")
		for i := 1; i < len(parts); i++ {
			parent := strings.Join(parts[:i], "/")
			info, err := s.fsRoot.Lstat(filepath.FromSlash(parent))
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				break
			}
			if err := record(parent, true); err != nil {
				return err
			}
		}
	}
	for _, file := range files {
		if err := syncObjectBarrier(s.fsRoot, file.Path, identities[file.Path], barrier); err != nil {
			return err
		}
	}
	ordered := make([]string, 0, len(directories))
	for path := range directories {
		ordered = append(ordered, path)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	for _, path := range ordered {
		if err := syncObjectBarrier(s.fsRoot, path, identities[path], barrier); err != nil {
			return err
		}
	}
	actual, err := SyncDigest(s.Root, s.Journal.ProjectionVersion)
	if err != nil {
		return err
	}
	if actual != expected {
		return ErrSyncLocalChanged
	}
	for path, before := range identities {
		current, err := s.fsRoot.Lstat(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		if !os.SameFile(before, current) || before.Mode().Type() != current.Mode().Type() {
			return ErrSyncLocalChanged
		}
	}
	return nil
}
