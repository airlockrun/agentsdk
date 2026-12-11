//go:build !windows

package main

import "os"

func replaceCredentialFile(source, target string) error {
	return os.Rename(source, target)
}

func syncCredentialDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func secureCredentialDirectory(path string) error { return os.Chmod(path, 0700) }
func secureCredentialFile(file *os.File) error    { return file.Chmod(0600) }

func credentialFileSecure(path string) (bool, error) {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().Perm() == 0600, nil
}

func credentialPathPrivate(path string, directory bool) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	want := os.FileMode(0600)
	if directory {
		want = 0700
	}
	return info.IsDir() == directory && info.Mode().Perm() == want, nil
}
