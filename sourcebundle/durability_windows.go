package sourcebundle

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// FlushFileBuffers requires GENERIC_WRITE, including for directory handles.
// Reopening is identity-checked against the rooted handle so a replaced name
// cannot redirect the durability barrier to an unrelated object.
func fileBarrier(file *os.File) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := file.Sync(); err == nil {
			return nil
		} else if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
	}
	name, err := windows.UTF16PtrFromString(file.Name())
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("open writable durability handle for %s: %w", file.Name(), err)
	}
	writable := os.NewFile(uintptr(handle), file.Name())
	current, statErr := writable.Stat()
	if statErr != nil {
		return errors.Join(statErr, writable.Close())
	}
	if !os.SameFile(info, current) {
		return errors.Join(ErrSyncLocalChanged, writable.Close())
	}
	return errors.Join(writable.Sync(), writable.Close())
}
