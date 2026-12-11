package sourcebundle

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// This suite must execute on native Windows. Cross-compilation is not evidence
// that the writable directory handles and FlushFileBuffers contract work.
func TestWindowsNativeDirectoryDurability(t *testing.T) {
	root := t.TempDir()
	file, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := os.Mkdir(filepath.Join(root, "committed-entry"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := fileBarrier(file); err != nil {
		t.Fatalf("native Windows directory flush: %v", err)
	}
}

func TestWindowsNativeReusedFileDurability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retained")
	if err := os.WriteFile(path, []byte("retained bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := fileBarrier(file); err != nil {
		t.Fatalf("native Windows reused file flush: %v", err)
	}
}

func TestWindowsNativeBarrierRefusesReplacedName(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "directory")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(handle), path)
	defer file.Close()
	if err := os.Rename(path, path+"-retained"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := fileBarrier(file); err == nil {
		t.Fatal("a replacement name redirected the flush")
	}
}
