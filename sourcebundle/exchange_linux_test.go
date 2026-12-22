package sourcebundle

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// Exercise the rename/link protocol with an actual kernel no-replace
// operation. Windows additionally pins the source handle during rename.
func TestRenameLinkLifecycle(t *testing.T) {
	ops := sourceFileOps{renameOriginal: func(from *os.File, name string, to *os.File, backup string, expected os.FileInfo) error {
		fd, err := unix.Openat(int(from.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), name)
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !os.SameFile(info, expected) {
			return ErrSyncLocalChanged
		}
		return unix.Renameat2(int(from.Fd()), name, int(to.Fd()), backup, unix.RENAME_NOREPLACE)
	}}
	testRenameLinkLifecycle(t, ops)
}
