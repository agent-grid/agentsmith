package cloud

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Only change a disposable test directory. The optional grant names the
// null SID, so the fixture never gives another account access.
func historyDirectoryACL(t *testing.T, dir, grant string) {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal("process account unavailable")
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + user.User.Sid.String() + ")" + grant)
	if err != nil {
		t.Fatal("fixture descriptor")
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal("fixture DACL")
	}
	if windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil) != nil {
		t.Fatal("cannot protect test directory")
	}
}

func TestHistoryWindowsDirectoryTrust(t *testing.T) {
	src, _ := historyFiles(t, historyEmpty)
	for _, tc := range []struct {
		name, ancestor, parent string
		allow                  bool
	}{
		{"private", "", "", true},
		{"readable ancestor", "(A;;GR;;;S-1-0-0)", "", true},
		{"replaceable parent", "(A;;0x40;;;S-1-0-0)", "", false},
		{"writable directory", "", "(A;;GA;;;S-1-0-0)", false},
		{"readable directory", "", "(A;;GR;;;S-1-0-0)", false},
		{"inheritable read", "", "(A;OIIO;GR;;;S-1-0-0)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			historyDirectoryACL(t, base, tc.ancestor)
			dir := filepath.Join(base, "reports")
			if os.Mkdir(dir, 0700) != nil {
				t.Fatal("fixture directory")
			}
			historyDirectoryACL(t, dir, tc.parent)
			t.Chdir(dir)
			for _, out := range []string{filepath.Join(dir, "absolute.html"), "relative.html"} {
				err := history([]string{"--file", src, "--out", out})
				if tc.allow {
					if err != nil {
						t.Fatal("refused trusted destination")
					}
					assertHistoryProtected(t, out)
					continue
				}
				entries, readErr := os.ReadDir(dir)
				if err == nil || readErr != nil || len(entries) != 0 {
					t.Fatal("expected refusal without creating a report")
				}
			}
		})
	}
}

func assertHistoryProtected(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal("missing report descriptor")
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatal("report allows DACL inheritance")
	}
}
