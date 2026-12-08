//go:build windows

package upgrade

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The real Windows calls behind WinEnv, on a real NTFS volume. They need no
// elevation and change nothing outside the test's temp directory.

// TestWinHelperSleep is not a test: run as a child with AS_WIN_HELPER=sleep
// it keeps its image running for the rename tests.
func TestWinHelperSleep(t *testing.T) {
	if os.Getenv("AS_WIN_HELPER") != "sleep" {
		t.Skip("helper process only")
	}
	time.Sleep(30 * time.Second)
}

func tempWinDir(t *testing.T) *realWinDir {
	t.Helper()
	return &realWinDir{path: t.TempDir()}
}

func writeVia(t *testing.T, d *realWinDir, name, data string) {
	t.Helper()
	w, err := d.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func securityOfPath(t *testing.T, p string) winSecurity {
	t.Helper()
	h, _, err := openNoReparse(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, shareAll, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	sec, err := securityOf(h)
	if err != nil {
		t.Fatal(err)
	}
	return sec
}

func TestWinRealDefaults(t *testing.T) {
	env, err := DefaultWinEnv(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(env.ProgramFiles) || !filepath.IsAbs(env.ProgramData) {
		t.Fatalf("known folders %q %q", env.ProgramFiles, env.ProgramData)
	}
	if _, err := env.Elevated(); err != nil {
		t.Fatal(err)
	}
	// Without an install.json the home is the default; with one, its home.
	home, err := agentHomeWin(env.ProgramData)
	if err != nil {
		t.Logf("install.json present and refused: %v", err)
	} else if !winLocalAbs(home) {
		t.Fatalf("agent home %q", home)
	}
}

// Create makes a new file under the staged DACL (SYSTEM and Administrators
// only); Release gives it the binary's (Users read and execute too).
func TestWinRealCreateAndRelease(t *testing.T) {
	d := tempWinDir(t)
	writeVia(t, d, "staged.exe", "bytes")
	if _, err := d.Create("staged.exe"); err == nil {
		t.Fatal("Create opened an existing file")
	}
	sids := func(sec winSecurity) map[string]uint32 {
		m := map[string]uint32{}
		for _, a := range sec.DACL {
			if a.Type == aceAllowed {
				m[a.SID] |= a.Mask
			}
		}
		return m
	}
	staged := sids(securityOfPath(t, filepath.Join(d.path, "staged.exe")))
	if len(staged) != 2 || staged[sidSystem] == 0 || staged[sidAdministrators] == 0 {
		t.Fatalf("staged DACL %v", staged)
	}
	if err := d.Release("staged.exe"); err != nil {
		t.Fatal(err)
	}
	released := sids(securityOfPath(t, filepath.Join(d.path, "staged.exe")))
	if len(released) != 3 || released["S-1-5-32-545"] != 0x1200a9 {
		t.Fatalf("released DACL %v", released)
	}
	sum1, err := d.Hash("staged.exe")
	if err != nil || sum1 != sum([]byte("bytes")) {
		t.Fatalf("hash %s %v", sum1, err)
	}
}

// plainFile writes a file with the directory's inherited DACL. A file under
// the staged DACL grants a non-elevated test process no DELETE, so it could
// not be renamed here; the upgrade itself runs elevated.
func plainFile(t *testing.T, d *realWinDir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.path, name), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWinRealRenameNeverReplaces(t *testing.T) {
	d := tempWinDir(t)
	plainFile(t, d, "a.exe", "a")
	plainFile(t, d, "b.exe", "b")
	if err := d.Rename("a.exe", "b.exe"); err == nil {
		t.Fatal("Rename replaced an existing name")
	}
	if err := d.Rename("a.exe", "c.exe"); err != nil {
		t.Fatal(err)
	}
	if err := d.Publish("c.exe", "b.exe"); err != nil {
		t.Fatal(err)
	}
	if data, _ := d.Read("b.exe", 10); string(data) != "a" {
		t.Fatalf("published %q", data)
	}
	if _, err := d.Hash("c.exe"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Hash of a missing name: %v", err)
	}
	if names, _ := d.List("b"); len(names) != 1 {
		t.Fatalf("List %q", names)
	}
}

// What the swap relies on: a running image can be renamed, but neither
// deleted nor replaced.
func TestWinRealRunningImage(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := tempWinDir(t)
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.path, winLive), data, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(d.path, winLive), "-test.run=^TestWinHelperSleep$")
	cmd.Env = append(os.Environ(), "AS_WIN_HELPER=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	time.Sleep(500 * time.Millisecond)
	if !aliveWin(cmd.Process.Pid) {
		t.Fatal("helper not alive")
	}
	if exe, ok := procExeWin(cmd.Process.Pid); !ok || !winSamePath(exe, filepath.Join(d.path, winLive)) {
		t.Fatalf("procExe = %q %v", exe, ok)
	}
	if err := d.Remove(winLive); err == nil {
		t.Fatal("a running image was deleted")
	}
	plainFile(t, d, "new.exe", "new")
	if err := d.Publish("new.exe", winLive); err == nil {
		t.Fatal("a running image was replaced")
	}
	if err := d.Rename(winLive, winPrev); err != nil {
		t.Fatalf("a running image could not be renamed: %v", err)
	}
	if err := d.Rename("new.exe", winLive); err != nil {
		t.Fatal(err)
	}
	if exe, ok := procExeWin(cmd.Process.Pid); ok {
		t.Logf("image path after the rename: %s", exe)
	}
	proc, err := openProcessWin(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Close()
	if proc.Exited() {
		t.Fatal("the running helper reports exited")
	}
	if err := proc.Terminate(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if !proc.Exited() || aliveWin(cmd.Process.Pid) {
		t.Fatal("terminated helper still alive")
	}
}

func TestWinRealLockIsExclusive(t *testing.T) {
	p := t.TempDir()
	lock := func() (windows.Handle, error) {
		h, _, err := openNoReparse(filepath.Join(p, winLockName), windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_ALWAYS, nil, false)
		if err != nil {
			return h, err
		}
		return h, windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	}
	h1, err := lock()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h1)
	h2, err := lock()
	defer windows.CloseHandle(h2)
	if err == nil {
		t.Fatal("a second lock was granted")
	}
}

// A directory the user owns fails the trust walk: another account than
// SYSTEM, Administrators and TrustedInstaller could swap the binary.
func TestWinRealTrustWalkRefusesUserDir(t *testing.T) {
	if _, err := openWinDir(t.TempDir(), nil); err == nil {
		t.Fatal("a user-owned directory passed the trust walk")
	}
	if _, err := openWinDir(`\\server\share\agentsmith`, nil); err == nil {
		t.Fatal("a UNC path was accepted")
	}
}

func TestWinRealReparsePointRefused(t *testing.T) {
	d := tempWinDir(t)
	target := t.TempDir()
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", filepath.Join(d.path, "junction"), target).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	if _, _, err := openNoReparse(filepath.Join(d.path, "junction"), windows.READ_CONTROL, shareAll, windows.OPEN_EXISTING, nil, true); err == nil {
		t.Fatal("a junction was opened")
	}
}

func TestWinRealRunBinary(t *testing.T) {
	cmdExe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	out, err := runBinaryWin(context.Background(), cmdExe, []string{"/c", "echo agentsmith v1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := parseVersionOutput(out); !ok || v != "v1.2.3" {
		t.Fatalf("output %q", out)
	}
	old := runTimeout
	runTimeout = time.Second
	defer func() { runTimeout = old }()
	start := time.Now()
	if _, err := runBinaryWin(context.Background(), cmdExe, []string{"/c", "ping -n 30 127.0.0.1 >nul"}); err == nil {
		t.Fatal("a run past the timeout succeeded")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("the timeout took %s", time.Since(start))
	}
}

func TestWinRealServiceAbsent(t *testing.T) {
	s, err := openAgentService()
	if err != nil {
		t.Skipf("SCM: %v", err)
	}
	if s == nil {
		return
	}
	defer s.Close()
	if _, err := s.Config(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Status(); err != nil {
		t.Fatal(err)
	}
}
