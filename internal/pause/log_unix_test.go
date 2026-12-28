//go:build unix

package pause

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// openLog makes a listener that has a log open, in a made-up /proc.
func openLog(t *testing.T, text string) (procfs, dir string, listener proc) {
	t.Helper()
	runner := filepath.Join(t.TempDir(), "runner")
	procfs, dir = filepath.Join(t.TempDir(), "proc"), filepath.Join(runner, "_diag")
	for _, d := range []string{dir, filepath.Join(procfs, "7", "fd")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(dir, "Runner_20260102-030405-utc.log")
	if err := os.WriteFile(log, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, "/dev/null", filepath.Join(procfs, "7", "fd", "0"))
	testutil.Symlink(t, "socket:[4711]", filepath.Join(procfs, "7", "fd", "3"))
	testutil.Symlink(t, log, filepath.Join(procfs, "7", "fd", "4"))
	return procfs, dir, proc{PID: 7, Exe: filepath.Join(runner, "bin.2.330.0", "Runner.Listener")}
}

func TestReadLog(t *testing.T) {
	procfs, dir, listener := openLog(t, "one\ntwo\n")
	// A newer one that the listener does not have open says nothing about it.
	if err := os.WriteFile(filepath.Join(dir, "Runner_20270102-030405-utc.log"), []byte("three\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := readLog(procfs, listener); err != nil || string(data) != "one\ntwo\n" {
		t.Fatalf("%q, %v", data, err)
	}

	// Of a long one only the end is read, from the first whole line on.
	long := strings.Repeat("0123456789abcde\n", maxLog/8) + "the end\n"
	procfs, _, listener = openLog(t, long)
	data, err := readLog(procfs, listener)
	if err != nil || len(data) > maxLog || len(data) < maxLog-16 || !strings.HasSuffix(long, "\n"+string(data)) {
		t.Fatalf("%d bytes, %v", len(data), err)
	}

	const log = "Runner_20260102-030405-utc.log"
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, spoil := range map[string]func(fd, dir string, listener *proc){
		"no such process": func(_, _ string, l *proc) { l.PID = 8 },
		"no listener":     func(_, _ string, l *proc) { l.Exe = "/usr/bin/x" },
		"another runner":  func(_, _ string, l *proc) { l.Exe = "/srv/other/bin/Runner.Listener" },
		"no log open":     func(fd, _ string, _ *proc) { must(os.Remove(fd)) },
		"the log is gone": func(_, dir string, _ *proc) { must(os.Remove(filepath.Join(dir, log))) },
		"two logs open":   func(fd, dir string, _ *proc) { testutil.Symlink(t, filepath.Join(dir, log), fd+"0") },
		"the worker's log": func(fd, dir string, _ *proc) {
			must(os.Rename(filepath.Join(dir, log), filepath.Join(dir, "Worker"+log[6:])))
			must(os.Remove(fd))
			testutil.Symlink(t, filepath.Join(dir, "Worker"+log[6:]), fd)
		},
		"one of the same name elsewhere": func(fd, dir string, _ *proc) {
			must(os.MkdirAll(filepath.Join(dir, "x", "_diag"), 0o755))
			must(os.Rename(filepath.Join(dir, log), filepath.Join(dir, "x", "_diag", log)))
			must(os.Remove(fd))
			testutil.Symlink(t, filepath.Join(dir, "x", "_diag", log), fd)
		},
		"a folder": func(_, dir string, _ *proc) {
			must(os.Remove(filepath.Join(dir, log)))
			must(os.Mkdir(filepath.Join(dir, log), 0o755))
		},
		"a device": func(_, dir string, _ *proc) {
			must(os.Remove(filepath.Join(dir, log)))
			testutil.Symlink(t, "/dev/zero", filepath.Join(dir, log))
		},
		"a pipe that nobody writes to": func(_, dir string, _ *proc) {
			must(os.Remove(filepath.Join(dir, log)))
			must(syscall.Mkfifo(filepath.Join(dir, log), 0o644))
		},
	} {
		procfs, dir, listener := openLog(t, "one\n")
		spoil(filepath.Join(procfs, "7", "fd", "4"), dir, &listener)
		if data, err := readLog(procfs, listener); err == nil {
			t.Errorf("%s: %q", name, data)
		}
	}
}
