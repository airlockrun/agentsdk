package sourcebundle

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func platformFileOps() sourceFileOps { return sourceFileOps{renameOriginal: renameOriginalAt} }

// Pin the verified file against writes and deletes through the rename. Both
// names are single components relative to already-open directory handles.
func renameOriginalAt(from *os.File, name string, to *os.File, backup string, expected os.FileInfo) error {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." ||
		!filepath.IsLocal(backup) || filepath.Base(backup) != backup || backup == "." {
		return os.ErrInvalid
	}
	source, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return err
	}
	attrs := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(from.Fd()), ObjectName: source}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var status windows.IO_STATUS_BLOCK
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		&attrs, &status, nil, 0, windows.FILE_SHARE_READ, windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0)
	runtime.KeepAlive(from)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(handle), name)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		return errors.Join(ErrSyncLocalChanged, err)
	}
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &data); err != nil {
		return err
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return ErrSyncLocalChanged
	}
	// FILE_RENAME_INFORMATION, with ReplaceIfExists explicitly clear.
	var rename struct {
		ReplaceIfExists byte
		RootDirectory   windows.Handle
		FileNameLength  uint32
		FileName        [256]uint16
	}
	target, err := windows.UTF16FromString(backup)
	if err != nil || len(target) > len(rename.FileName) {
		return os.ErrInvalid
	}
	rename.RootDirectory = windows.Handle(to.Fd())
	rename.FileNameLength = uint32(2 * (len(target) - 1))
	copy(rename.FileName[:], target)
	err = windows.NtSetInformationFile(handle, &status, (*byte)(unsafe.Pointer(&rename)),
		uint32(unsafe.Offsetof(rename.FileName))+rename.FileNameLength, windows.FileRenameInformation)
	runtime.KeepAlive(to)
	if errors.Is(err, windows.STATUS_OBJECT_NAME_COLLISION) {
		return os.ErrExist
	}
	return err
}
