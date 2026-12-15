package cloudpath

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReporterUserParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "state")
	if !Parents(dir) {
		t.Fatal("choose a trusted private temporary directory")
	}
	// A synthetic trustee has no real account. Do not touch the parent's
	// ancestors or the process account's rights.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal("process account")
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;GA;;;S-1-0-0)(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		t.Fatal("fixture descriptor")
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal("fixture ACL")
	}
	if err := windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal("fixture protection")
	}
	if Parents(dir) {
		t.Fatal("accepted a parent with an unrelated write grant")
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("created state while checking ancestry")
	}
}
