//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

const credentialFullAccess windows.ACCESS_MASK = 0x1f01ff // FILE_ALL_ACCESS (WinNT.h).

func replaceCredentialFile(source, target string) error {
	sourcePtr, err := windows.UTF16PtrFromString(filepath.Clean(source))
	if err != nil {
		return err
	}
	targetPtr, err := windows.UTF16PtrFromString(filepath.Clean(target))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(sourcePtr, targetPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func syncCredentialDirectory(string) error {
	return nil
}

func credentialACL(directory bool) (*windows.ACL, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	flags := ""
	if directory {
		flags = "OICI"
	}
	sddl := "D:P(A;" + flags + ";FA;;;" + user.User.Sid.String() + ")"
	if user.User.Sid.String() != "S-1-5-18" {
		sddl += "(A;" + flags + ";FA;;;SY)"
	}
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	acl, _, err := descriptor.DACL()
	return acl, err
}

// Credentials use a protected DACL: only the process user and LocalSystem can
// access them. Directory ACEs propagate this restriction to coordination files.
func secureCredentialDirectory(path string) error {
	acl, err := credentialACL(true)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

func secureCredentialFile(file *os.File) error {
	original, err := file.Stat()
	if err != nil {
		return err
	}
	acl, err := credentialACL(false)
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(file.Name())
	if err != nil {
		return err
	}
	// Go's data-writing handle does not request WRITE_DAC. The security handle
	// must identify the same temporary file before changing its permissions.
	handle, err := windows.CreateFile(name, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	securityFile := os.NewFile(uintptr(handle), file.Name())
	current, err := securityFile.Stat()
	if err != nil {
		return errors.Join(err, securityFile.Close())
	}
	if !os.SameFile(original, current) {
		return errors.Join(errors.New("credential security handle identity differs"), securityFile.Close())
	}
	return errors.Join(windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil), securityFile.Close())
}

func credentialFileSecure(path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return credentialPathPrivate(path, false)
}

func credentialPathPrivate(path string, directory bool) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if info.IsDir() != directory {
		return false, nil
	}
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	control, _, err := descriptor.Control()
	if err != nil {
		return false, err
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return false, nil
	}
	acl, _, err := descriptor.DACL()
	if err != nil {
		return false, err
	}
	if acl == nil {
		return false, nil
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, err
	}
	userSID := user.User.Sid.String()
	wantCount := uint16(2)
	if userSID == "S-1-5-18" {
		wantCount = 1
	}
	if acl.AceCount != wantCount {
		return false, nil
	}
	seen := make(map[string]bool)
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return false, err
		}
		flags := byte(0)
		if directory {
			flags = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != flags || ace.Mask != credentialFullAccess {
			return false, nil
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		if (sid != userSID && sid != "S-1-5-18") || seen[sid] {
			return false, nil
		}
		seen[sid] = true
	}
	return seen[userSID] && seen["S-1-5-18"], nil
}
