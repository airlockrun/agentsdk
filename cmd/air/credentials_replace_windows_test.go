package main

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func setCredentialTestACL(t *testing.T, path, sddl string) {
	t.Helper()
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsCredentialACLRejectsBroadAccess(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, extra string }{
		{"everyone read", "(A;;GR;;;WD)"},
		{"authenticated users read", "(A;;GR;;;AU)"},
		{"extra user ACE", "(A;;FA;;;SY)(A;;GR;;;WD)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credentials.json")
			if err := os.WriteFile(path, []byte("synthetic credentials"), 0600); err != nil {
				t.Fatal(err)
			}
			setCredentialTestACL(t, path, "D:P(A;;FA;;;"+user.User.Sid.String()+")"+test.extra)
			if secure, err := credentialPathPrivate(path, false); err != nil || secure {
				t.Fatalf("broad ACL accepted: secure=%v error=%v", secure, err)
			}
			file, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := secureCredentialFile(file); err != nil {
				file.Close()
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
			if secure, err := credentialPathPrivate(path, false); err != nil || !secure {
				t.Fatalf("private ACL rejected: secure=%v error=%v", secure, err)
			}
		})
	}
}

func TestWindowsCredentialACLRepair(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := saveLoginCredentials("https://example.test", "fixture@example.test", testAccessToken, ""); err != nil {
		t.Fatal(err)
	}
	path, err := credentialsPath()
	if err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setCredentialTestACL(t, path, "D:P(A;;FA;;;"+user.User.Sid.String()+")(A;;GR;;;WD)")
	if _, err := loadCredentials(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path      string
		directory bool
	}{{path, false}, {filepath.Dir(path), true}} {
		if secure, err := credentialPathPrivate(test.path, test.directory); err != nil || !secure {
			t.Fatalf("admitted credential access did not repair privacy: %v %v", secure, err)
		}
	}
}

func TestWindowsCredentialACLErrors(t *testing.T) {
	if err := secureCredentialDirectory(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing directory security failure ignored")
	}
	file, err := os.CreateTemp(t.TempDir(), "closed-")
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := secureCredentialFile(file); err == nil {
		t.Fatal("closed handle security failure ignored")
	}
}
