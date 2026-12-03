//go:build windows

package provision

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// Real NT relative opens stay bound to a parent directory. A multiply linked
// file is refused before its owner or DACL could authorize it.
func TestPolicyRelativeOpenRejectsHardLinks(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "original")
	if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(path, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_TRAVERSE|policyRead, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if _, err := policyRelative(h, "../other", 0, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil); err == nil {
		t.Fatal("relative open escaped parent")
	}
	f, err := policyRelative(h, "alias", windows.FILE_READ_DATA, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(f)
	if err := verifyPolicyHandle(f, true, false); err == nil || err.Error() != "invalid provisioning policy object" {
		t.Fatalf("hard link verdict %v", err)
	}
}
