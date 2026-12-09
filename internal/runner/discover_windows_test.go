//go:build windows

package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsReadProcessTable(t *testing.T) {
	table, err := readWindowsProcessTable(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range table {
		if p.pid == os.Getpid() {
			if p.ppid <= 0 || p.created <= 0 || !strings.EqualFold(p.image, filepath.Base(executable)) {
				t.Fatal("process table returned invalid metadata for the test process")
			}
			return
		}
	}
	t.Fatal("process table omitted the test process")
}

func TestWindowsReadServiceControlManager(t *testing.T) {
	if _, err := listWindowsRunnerServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Exercise the per-service calls on a stock Windows installation.
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseServiceHandle(manager)
	service, err := queryWindowsRunnerService(manager, "EventLog")
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Skip("this Windows account can enumerate services but cannot query EventLog")
	}
	if err != nil {
		t.Fatal(err)
	}
	if service.root != "" {
		t.Fatal("a stock Windows service was classified as a runner")
	}
}

func TestWindowsServiceImagePath(t *testing.T) {
	for _, tt := range []struct{ image, root string }{
		{`"C:\actions-runner\bin\RunnerService.exe"`, `C:\actions-runner`},
		{`  "C:\Build Tools\Runner\bin\RunnerService.exe" --run "two words"`, `C:\Build Tools\Runner`},
		{`D:\runner\BIN\RUNNERSERVICE.EXE --run`, `D:\runner`},
		{`runner\bin\RunnerService.exe`, ""},
		{`C:runner\bin\RunnerService.exe`, ""},
		{`C:\runner\other\RunnerService.exe`, ""},
		{`C:\runner\bin\RunnerService.exe.other`, ""},
		{`C:\other.exe "C:\runner\bin\RunnerService.exe"`, ""},
		{`"\\example.com\share\runner\bin\RunnerService.exe"`, ""},
	} {
		if got := windowsServiceRoot(tt.image); got != tt.root {
			t.Errorf("windowsServiceRoot(%q) = %q, want %q", tt.image, got, tt.root)
		}
	}
}

func TestWindowsReadProcessImage(t *testing.T) {
	path, err := readWindowsProcessImage(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	got := windowsDrivePath(path, windowsDriveDevices())
	if !filepath.IsAbs(got) || !strings.EqualFold(filepath.Base(got), filepath.Base(executable)) {
		t.Fatal("the kernel image path did not identify the test process")
	}
}

func TestWindowsRunnerImageRoot(t *testing.T) {
	image := "Runner.Listener.exe"
	path := windowsDrivePath(`\Device\HarddiskVolume9\Build Tools\runner\bin.2.338.0\Runner.Listener.exe`,
		map[string]string{`\Device\HarddiskVolume9`: "D:", `\Device\HarddiskVolume`: "C:"})
	if got := windowsRunnerRoot(path, image); got != `D:\Build Tools\runner` {
		t.Error("the device path should identify the runner root above a versioned bin directory")
	}
	if windowsRunnerRoot(`D:\runner\other\Runner.Listener.exe`, image) != "" {
		t.Error("an image outside the runner bin layout should not identify a root")
	}
}

func TestWindowsRootHashCanonicalPath(t *testing.T) {
	root := t.TempDir()
	plain := physicalRoot(root)
	extended := physicalRoot(`\\?\` + strings.ToUpper(root))
	if plain != extended || plain != strings.ToLower(plain) || strings.HasPrefix(plain, `\\?\`) {
		t.Fatal("local path aliases should produce a single lowercased hash input")
	}
}
