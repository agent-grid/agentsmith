package pause

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// The log is read through the process that writes it, whatever has its name by
// now, and while that process is stopped too.
func TestLogOfAProcess(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "_diag")
	log := filepath.Join(dir, "Runner_20260102-030405-utc.log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `exec 4>>"$0"; echo from the listener >&4; exec sleep 60`, log)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	listener := proc{PID: cmd.Process.Pid, Exe: filepath.Join(root, "bin", "Runner.Listener")}
	read := func(want string) func() bool {
		return func() bool {
			data, err := linux{}.Log(listener)
			return err == nil && string(data) == want
		}
	}
	eventually(t, "the log can't be read", read("from the listener\n"))
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	if !read("from the listener\n")() {
		t.Fatal("the log of a stopped process can't be read")
	}
	// Another file in its place is not the one that the process has open.
	if err := os.Rename(log, log+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, []byte("from somebody else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := (linux{}).Log(listener); err == nil {
		t.Fatalf("%q", data)
	}
}
