package platform

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// junction links path to the directory target. Unlike a symbolic link it
// needs no privilege.
func junction(t *testing.T, target, path string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", path, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
}

func TestWindowsPrivateOpensRefuseReparseParents(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "dir")
	if err := CreateWindowsPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	handle, err := CreateWindowsPrivateFile(filepath.Join(dir, "token"), windows.GENERIC_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	windows.CloseHandle(handle)
	if handle, err := OpenWindowsPrivateObject(filepath.Join(dir, "token"), false); err != nil {
		t.Fatalf("direct private open: %v", err)
	} else {
		windows.CloseHandle(handle)
	}
	if f, err := OpenNoFollow(filepath.Join(dir, "token"), os.O_RDONLY, 0); err != nil {
		t.Fatalf("direct read-only open: %v", err)
	} else {
		f.Close()
	}

	link := filepath.Join(base, "link")
	junction(t, dir, link)
	if handle, err := OpenWindowsPrivateObject(filepath.Join(link, "token"), false); err == nil {
		windows.CloseHandle(handle)
		t.Fatal("private open followed a junction in a parent directory")
	}
	if f, err := OpenNoFollow(filepath.Join(link, "token"), os.O_RDONLY, 0); err == nil {
		f.Close()
		t.Fatal("read-only open followed a junction in a parent directory")
	}
	if handle, err := OpenWindowsPrivateObject(link, true); err == nil {
		windows.CloseHandle(handle)
		t.Fatal("private open accepted a junction as the directory")
	}
	if handle, err := CreateWindowsPrivateFile(filepath.Join(link, "new"), windows.GENERIC_WRITE); err == nil {
		windows.CloseHandle(handle)
		t.Fatal("private create followed a junction in a parent directory")
	}
	if err := CreateWindowsPrivateDir(filepath.Join(link, "sub")); err == nil {
		t.Fatal("private directory create followed a junction in a parent directory")
	}
	for _, name := range []string{"new", "sub"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was created through the junction: %v", name, err)
		}
	}
}

func TestWindowsLocalPathRefusesNonLocalPaths(t *testing.T) {
	missing := ""
	drives, err := windows.GetLogicalDrives()
	if err != nil {
		t.Fatal(err)
	}
	for i := 25; i >= 3; i-- {
		if drives&(1<<i) == 0 {
			missing = string(rune('A'+i)) + `:\agentsmith\token`
			break
		}
	}
	paths := []string{
		`\\fileserver.example.com\share\token`,
		`\\?\C:\agentsmith\token`,
		`\\.\C:\agentsmith\token`,
		`C:\agentsmith\token:stream`,
		`C:\`,
	}
	if missing != "" {
		paths = append(paths, missing)
	}
	for _, path := range paths {
		if _, _, err := windowsLocalPath(path); err == nil {
			t.Errorf("windowsLocalPath accepted %q", path)
		}
	}
	if _, names, err := windowsLocalPath(filepath.Join(t.TempDir(), "token")); err != nil || names[len(names)-1] != "token" {
		t.Fatalf("temp path refused: %v %q", err, names)
	}
}
