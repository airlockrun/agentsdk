package sourcebundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// FlushTree commits regular-file bytes and the complete directory tree before
// its caller publishes a verified staging directory. Symlinks and special files
// are refused. The containing directory must also be flushed after publication.
func FlushTree(path string) error {
	return flushTreePath(path, fileBarrier)
}

func flushTreePath(path string, barrier func(*os.File) error) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("durable source staging root is not a directory")
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return flushTree(root, barrier)
}

func flushTree(root *os.Root, barrier func(*os.File) error) error {
	var directories []string
	err := fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			directories = append(directories, path)
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("durable source staging contains a symlink or special file")
		}
		file, err := root.Open(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		return errors.Join(barrier(file), file.Close())
	})
	if err != nil {
		return err
	}
	slices.Reverse(directories)
	for _, path := range directories {
		directory, err := root.Open(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		if err := errors.Join(barrier(directory), directory.Close()); err != nil {
			return err
		}
	}
	return nil
}
