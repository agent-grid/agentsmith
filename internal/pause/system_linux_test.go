package pause

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

func TestKill(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "system.slice", serviceA, "cgroup.kill")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := kill(root, "/system.slice/"+serviceA); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "1" {
		t.Fatalf("%q, %v", data, err)
	}
	// A kernel that can't do it, or a cgroup that is gone, is an error. Nothing is
	// written then, and the error goes to the log without the name of a service.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for _, service := range []string{serviceA, serviceB} {
		if err := kill(root, "/system.slice/"+service); !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "actions") {
			t.Errorf("%v", err)
		}
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("a file was made")
	}
}

// If this machine runs systemd: it knows every property that is asked for, under
// that name, and a unit that isn't there is no error.
func TestTheSystemdOfThisMachine(t *testing.T) {
	v, err := linux{}.Version()
	if err != nil {
		t.Skip("no systemd here")
	}
	const none = "agentsmith-pause-test-none.service"
	units, err := linux{}.Units(none)
	if err != nil {
		t.Fatal(err)
	}
	if _, there := units[none]; there || len(units) == 0 {
		t.Fatalf("%d units, one that isn't there: %v", len(units), there)
	}
	out, err := run(systemctl, "show", "--all", "--property="+unitProperties, none)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range strings.Split(unitProperties, ",") {
		// A list of commands has a line for each, so an empty one has none.
		if v >= minSystemd && name != "ExecConditionEx" && !strings.Contains("\n"+out, "\n"+name+"=") {
			t.Errorf("systemd %d does not know %s", v, name)
		}
	}

	// Units of other types, one with a name like an option's.
	shown, err := linux{}.Show("-.mount", none, "sysinit.target", "system.slice")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"-.mount", "sysinit.target", "system.slice"} {
		if shown[name].Active != "active" || shown[name].Job {
			t.Errorf("%s: %+v", name, shown[name])
		}
	}
	if len(shown) != 3 {
		t.Errorf("%+v", shown)
	}

	// A list has the names as they are, also those with a backslash, as most disks
	// have, and such a unit is found by its name. The log of a failure has no name
	// of this machine.
	for _, u := range units {
		for _, name := range u.Needs {
			if strings.ContainsAny(name, `"'`) || strings.Contains(name, `\\`) {
				t.Fatal("a name in quotes was not read")
			}
		}
	}
	out, err = run(systemctl, "list-units", "--type=device", "--full", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(out, "\n") {
		if name, _, _ := strings.Cut(line, " "); strings.Contains(name, `\`) {
			if shown, err := (linux{}).Show(name); err != nil || shown[name].Active != "active" {
				t.Errorf("a device that is there is not found by its name: %d units, %v", len(shown), err)
			}
			break
		}
	}

	// The audit can read every unit.
	all, err := linux{}.Systemd()
	if err != nil {
		t.Errorf("one of %d units can't be read", len(all))
	}
	starts, stops, runs := 0, 0, 0
	for _, u := range all {
		starts, stops, runs = starts+len(u.Starts), stops+len(u.Stops), runs+len(u.Commands)
	}
	if len(all) < len(units) || starts == 0 || stops == 0 || runs == 0 {
		t.Errorf("%d units, which start %d, stop %d and run %d", len(all), starts, stops, runs)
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
	timed := pause{ID: strings.Repeat("a", 32)}
	for args, want := range map[string]struct {
		exit int
		out  string
	}{
		"":                            {1, `"code":"not_root"`},
		"expire " + timed.forTimer():  {1, `"code":"not_root"`},
		"expire " + timed.ID:          {2, ""},
		"expire":                      {2, ""},
		"status " + timed.forTimer():  {2, ""},
		timed.forTimer():              {2, ""},
		timed.forTimer() + " expire":  {2, ""},
		"expire " + timed.ID + " now": {2, ""},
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
