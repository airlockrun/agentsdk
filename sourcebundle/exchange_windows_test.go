package sourcebundle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsRenameLinkLifecycle(t *testing.T) {
	testRenameLinkLifecycle(t, platformFileOps())
}

func TestWindowsHandleRelativeRename(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "source/policy", "original")
	writeTestFile(t, root, "backup/occupied", "other")
	from, err := os.Open(filepath.Join(root, "source"))
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := os.Open(filepath.Join(root, "backup"))
	if err != nil {
		t.Fatal(err)
	}
	defer to.Close()
	original, err := os.Open(filepath.Join(root, "source/policy"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := original.Stat()
	if err := errors.Join(err, original.Close()); err != nil {
		t.Fatal(err)
	}
	if err := renameOriginalAt(from, "policy", to, "occupied", info); !errors.Is(err, os.ErrExist) {
		t.Fatal("rename did not report occupied backup", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "backup/occupied")); err != nil || string(data) != "other" {
		t.Fatal("occupied backup changed", err)
	}
	if err := renameOriginalAt(from, "policy", to, `..\escape`, info); !errors.Is(err, os.ErrInvalid) {
		t.Fatal("non-component backup accepted", err)
	}
	if err := os.Rename(filepath.Join(root, "source/policy"), filepath.Join(root, "source/retained")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "source/policy", "original")
	if err := renameOriginalAt(from, "policy", to, "saved", info); !errors.Is(err, ErrSyncLocalChanged) {
		t.Fatal("same-content replacement accepted", err)
	}
	if err := renameOriginalAt(from, "retained", to, "saved", info); err != nil {
		t.Fatal(err)
	}
	saved, err := os.Stat(filepath.Join(root, "backup/saved"))
	if err != nil || !os.SameFile(info, saved) {
		t.Fatal("wrong file preserved", err)
	}
}
