package cliutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsSecretFileDACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := WriteSecretFile(path, "asj_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if control, _, err := sd.Control(); err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("new file lacks a protected DACL: %v", err)
	}
	if token, err := ReadSecretFile(path, 64); err != nil || token != "asj_TESTTOKEN" {
		t.Fatalf("private token read failed: %v", err)
	}

	link := path + "-hardlink"
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(path, 64); Code(err) != Usage {
		t.Fatalf("accepted file with two links: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}

	// Give Everyone a read ACE alongside the current user's access.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err = windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FR;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(path, 64); Code(err) != Usage || !strings.Contains(err.Error(), "DACL") || !strings.Contains(err.Error(), "icacls <file>") || strings.Contains(err.Error(), path) {
		t.Fatalf("expected a path-free DACL refusal: %v", err)
	}
}
