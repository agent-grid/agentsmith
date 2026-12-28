package pause

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// program writes a script and opens it as the gate is opened.
func program(t *testing.T, text string) (path string, open func() *os.File) {
	t.Helper()
	path = filepath.Join(testutil.TrustedTempDir(t, config.SystemTrust().CheckPath), "gate")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, func() *os.File {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
}

func TestRunGate(t *testing.T) {
	t.Setenv("SECRET", "of the caller")
	path, open := program(t, `echo "clear $2"`)
	if out, err := runGate(open(), gateTime, "close", "id"); err != nil || out != "clear id\n" {
		t.Fatalf("%q, %v", out, err)
	}
	// What was opened runs, not what has its name by now.
	f := open()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho another\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runGate(f, gateTime, "close", "id"); err != nil || out != "clear id\n" {
		t.Fatalf("%q, %v", out, err)
	}
	// No environment of the caller, no input, a folder that is always there.
	_, open = program(t, `[ -z "$SECRET" ] && [ "$PWD" = / ] && ! read -r x && echo ok`)
	if out, err := runGate(open(), gateTime, "check", "id"); err != nil || out != "ok\n" {
		t.Fatalf("%q, %v", out, err)
	}
	for name, text := range map[string]string{
		"a failure": "echo clear id; exit 3",
		"a flood":   "while :; do echo clear id; done",
		"no answer": "kill -9 $$",
	} {
		_, open := program(t, text)
		if out, err := runGate(open(), gateTime, "close", "id"); err == nil {
			t.Errorf("%s: %q", name, out)
		}
	}
}

// Neither a program that hangs nor one that leaves something behind which
// holds its output open is waited for, and nothing of either stays.
func TestRunGateKillsTheWholeGroup(t *testing.T) {
	for name, text := range map[string]string{
		"it hangs":                "sleep 60 & echo $! >$2; sleep 60",
		"it leaves something":     "sleep 60 & echo $! >$2; echo clear id",
		"it does not want to end": "trap '' TERM INT HUP; sleep 60 & echo $! >$2; while :; do sleep 1; done",
	} {
		_, open := program(t, text)
		note := filepath.Join(t.TempDir(), "pid")
		began := time.Now()
		if out, err := runGate(open(), 500*time.Millisecond, "close", note); err == nil {
			t.Errorf("%s: %q", name, out)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("%s: waited %v", name, took)
		}
		data, err := os.ReadFile(note)
		if err != nil {
			t.Fatal(err)
		}
		left, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, name+": a process is left", func() bool {
			p, err := readProc(procfs, left)
			return ended(err) || p.Dead
		})
	}
}

// What a system program leaves behind is not waited for either, and it gets no
// environment of the caller.
func TestRun(t *testing.T) {
	t.Setenv("SECRET", "of the caller")
	began := time.Now()
	if out, err := run("/bin/sh", "-c", "sleep 30 & echo done"); err == nil {
		t.Errorf("%q", out)
	}
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("waited %v", took)
	}
	if out, err := run("/bin/sh", "-c", "echo $LC_ALL$SECRET; pwd"); err != nil || out != "C\n/\n" {
		t.Errorf("%q, %v", out, err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func TestGateChecksTheProgram(t *testing.T) {
	path, _ := program(t, `echo "clear $2"`)
	l := linux{store{trust: config.SystemTrust()}}
	sum, err := l.GateSum(path)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := l.Gate(path, sum, "check", "id"); err != nil || out != "clear id\n" {
		t.Fatalf("%q, %v", out, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho \"clear $2\" # changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := l.Gate(path, sum, "check", "id"); err == nil {
		t.Fatalf("another program was run: %q", out)
	}
	if err := os.Chmod(path, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, err := l.GateSum(path); err == nil {
		t.Fatal("a program that others can change was accepted")
	}
}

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

func TestWithin(t *testing.T) {
	never := make(chan struct{})
	defer close(never)
	if data, err := within(10*time.Millisecond, func() ([]byte, error) { <-never; return []byte("late"), nil }); err == nil || data != nil {
		t.Fatalf("%q, %v", data, err)
	}
	if data, err := within(time.Minute, func() ([]byte, error) { return []byte("x"), nil }); err != nil || string(data) != "x" {
		t.Fatalf("%q, %v", data, err)
	}
}

func TestPin(t *testing.T) {
	child := func() *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	cmd := child()
	pid := cmd.Process.Pid
	me, err := readProc(procfs, pid)
	if err != nil || me.Parent != os.Getpid() || me.UIDs[0] != os.Getuid() {
		t.Fatalf("%+v, %v", me, err)
	}
	p, err := linux{}.Pin(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if start, err := p.Start(); err != nil || start != me.Start {
		t.Fatalf("start %d, %v; want %d", start, err, me.Start)
	}
	stopped := func(want bool) func() bool {
		return func() bool {
			p, err := readProc(procfs, pid)
			return err == nil && p.Stopped == want
		}
	}
	if err := p.Stop(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "not stopped", stopped(true))
	if err := p.Continue(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "still stopped", stopped(false))

	// Once it has ended, nothing is reached any more.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := p.Stop(); !errors.Is(err, errGone) {
		t.Fatalf("a stop after the end: %v", err)
	}
	if _, err := (linux{}).Pin(pid); !errors.Is(err, errGone) {
		t.Fatalf("a pin after the end: %v", err)
	}
}

// Not root is a clear answer, before anything is read or changed.
func TestMainNeedsRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("this is root")
	}
	if os.Getenv("AGENTSMITH_PAUSE_MAIN") == "1" {
		os.Exit(Main(strings.Fields(os.Getenv("AGENTSMITH_PAUSE_ARGS")), os.Stdin, os.Stdout, os.Stderr))
	}
	for args, want := range map[string]struct {
		exit int
		out  string
	}{
		"":                                  {1, `"code":"not_root"`},
		"expire " + strings.Repeat("a", 32): {1, `"code":"not_root"`},
		"expire x":                          {2, ""},
		"status":                            {2, ""},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMainNeedsRoot$")
		cmd.Env = append(os.Environ(), "AGENTSMITH_PAUSE_MAIN=1", "AGENTSMITH_PAUSE_ARGS="+args)
		cmd.Stdin = strings.NewReader(`{"v":1,"do":"status"}`)
		out, _ := cmd.Output()
		if got := cmd.ProcessState.ExitCode(); got != want.exit || !strings.Contains(string(out), want.out) || want.out == "" && len(out) > 0 {
			t.Errorf("%q: exit %d, %s", args, got, out)
		}
	}
}
