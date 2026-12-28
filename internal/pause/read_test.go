package pause

import (
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// process puts one process into a made-up /proc.
func process(files fstest.MapFS, pid, name, letter, parent, start, exe, cgroup string, threads ...string) {
	stat := func(letter string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(pid + " (" + name + ") " + letter + " " + parent + strings.Repeat(" 0", 17) + " " + start + " 0 0\n")}
	}
	files[pid+"/stat"] = stat(letter)
	for i, l := range threads {
		files[pid+"/task/"+string(rune('1'+i))+"/stat"] = stat(l)
	}
	files[pid+"/status"] = &fstest.MapFile{Data: []byte("Name:\tx\nUid:\t1001\t1001\t0\t1001\nGid:\t1001\t1001\t1001\t1001\nGroups:\t27 999 \n")}
	files[pid+"/cgroup"] = &fstest.MapFile{Data: []byte("1:name=systemd:/other\n0::" + cgroup + "\n")}
	if exe != "" {
		files[pid+"/exe"] = &fstest.MapFile{Data: []byte(exe), Mode: fs.ModeSymlink}
	}
}

func TestReadProcs(t *testing.T) {
	files := fstest.MapFS{"uptime": {Data: []byte("1 1\n")}, "9/task": {Mode: fs.ModeDir}} // 9 has just ended
	process(files, "7", "a (b) S 1", "S", "1", "4711", "/srv/r/bin/Runner.Listener (deleted)", `/system.slice/a\x2db.service`)
	process(files, "8", "x", "T", "7", "4712", "/usr/bin/x", "/", "T", "T")
	process(files, "10", "x", "T", "7", "4713", "/usr/bin/x", "/", "T", "S")
	process(files, "11", "x", "Z", "7", "4714", "", "/")
	all, err := readProcs(files)
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]proc{}
	for _, p := range all {
		got[p.PID] = p
	}
	if want := (proc{PID: 7, Parent: 1, Start: 4711, UIDs: []int{1001, 1001, 0, 1001}, Groups: []int{1001, 1001, 1001, 1001, 27, 999},
		Exe: "/srv/r/bin/Runner.Listener (deleted)", Cgroup: `/system.slice/a\x2db.service`}); !reflect.DeepEqual(got[7], want) {
		t.Errorf("got  %+v\nwant %+v", got[7], want)
	}
	if len(got) != 4 || !got[8].Stopped || got[10].Stopped || !got[11].Dead || got[8].Dead || got[11].Exe != "" {
		t.Errorf("%+v", got)
	}
	for name, spoil := range map[string]func(fstest.MapFS){
		"a short stat":        func(f fstest.MapFS) { f["7/stat"] = &fstest.MapFile{Data: []byte("7 (x) S 1\n")} },
		"no uids":             func(f fstest.MapFS) { f["7/status"] = &fstest.MapFile{Data: []byte("Groups:\t1\n")} },
		"a uid that is none":  func(f fstest.MapFS) { f["7/status"] = &fstest.MapFile{Data: []byte("Uid:\ta\n")} },
		"no processes at all": func(f fstest.MapFS) { clear(f); f["uptime"] = &fstest.MapFile{} },
	} {
		files := fstest.MapFS{}
		process(files, "7", "x", "S", "1", "1", "/x", "/")
		spoil(files)
		if got, err := readProcs(files); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// changing is a /proc in which something happens after a file was read.
type changing struct {
	fstest.MapFS
	after func(name string)
}

func (c changing) ReadFile(name string) ([]byte, error) {
	data, err := c.MapFS.ReadFile(name)
	c.after(name)
	return data, err
}

// What is read of one process must not be half of another with the same pid.
func TestReadProcsWhileAPidIsReused(t *testing.T) {
	files := fstest.MapFS{}
	process(files, "5", "x", "S", "1", "10", "/x", "/")
	process(files, "7", "x", "S", "1", "100", "/usr/bin/x", "/")
	c := changing{files, func(name string) {
		if name == "7/status" {
			process(files, "7", "x", "S", "1", "200", "/srv/r/bin/Runner.Listener", "/")
		}
	}}
	all, err := readProcs(c)
	if err != nil || len(all) != 1 || all[0].PID != 5 {
		t.Fatalf("%+v, %v", all, err)
	}
}

// broken is a folder in which nothing can be read.
type broken struct{ fstest.MapFS }

func (broken) ReadFile(string) ([]byte, error) { return nil, fs.ErrPermission }

func TestReadEvent(t *testing.T) {
	files := fstest.MapFS{
		"a/cgroup.events": {Data: []byte("populated 1\nfrozen 1\n")},
		"b/cgroup.events": {Data: []byte("populated 1\nfrozen 0\n")},
		"c/cgroup.events": {Data: []byte("populated 0\nfrozen 1\n")},
		"d/cgroup.events": {Data: []byte("another 1\n")}, // as of a kernel without the freezer
	}
	// A cgroup that is gone holds nothing. A service that is off has none.
	for cgroup, want := range map[string][2]bool{"/a": {true, true}, "/b": {false, true}, "/c": {true, false}, "/gone": {}, "": {}} {
		for i, what := range []string{"frozen", "populated"} {
			if got, err := readEvent(files, cgroup, what); err != nil || got != want[i] {
				t.Errorf("%s %s: %v, %v", cgroup, what, got, err)
			}
		}
	}
	if got, err := readEvent(os.DirFS(t.TempDir()), "", "frozen"); err != nil || got {
		t.Errorf("a service that is off, on a real disk: %v, %v", got, err)
	}
	for _, what := range []string{"frozen", "populated"} {
		if _, err := readEvent(files, "/d", what); err == nil {
			t.Errorf("%s: no answer was taken for one", what)
		}
	}
	if _, err := readEvent(broken{files}, "/a", "frozen"); err == nil {
		t.Error("an error was taken for an answer")
	}
}

func TestParseVersion(t *testing.T) {
	for out, want := range map[string]int{"Version=255.4-1ubuntu8\n": 255, "Version=249.11-0ubuntu3.12\n": 249, "Version=256~rc1\n": 256, "Version=252\n": 252} {
		if v, err := parseVersion(out); err != nil || v != want {
			t.Errorf("%q: %d, %v", out, v, err)
		}
	}
	for _, out := range []string{"", "Version=\n", "Version=v255\n", "255\n"} {
		if v, err := parseVersion(out); err == nil {
			t.Errorf("%q: %d", out, v)
		}
	}
}

// The lines of a runner service as systemctl shows them, and of units that
// differ from it.
func TestParseUnits(t *testing.T) {
	const condition = "ExecConditionEx={ path=/usr/bin/test ; argv[]=/usr/bin/test ! -e /run/agentsmith-pause/hold ; flags= ; " +
		"start_time=[Fri 2026-01-02 03:04:05 UTC] ; stop_time=[n/a] ; pid=40 ; code=exited ; status=0 }"
	normal := []string{"MainPID=4242", "ExecConditionEx={ path=/usr/bin/true ; argv[]=/usr/bin/true ; flags= ; start_time=[n/a] ; status=0/0 }", condition,
		"ControlGroup=/system.slice/a.service", "User=runner", "Id=a.service", "PartOf=", "BindsTo=", "Conflicts=shutdown.target", "ConflictedBy=",
		"StopPropagatedFrom=", "LoadState=loaded", "ActiveState=active", "SubState=running", "NeedDaemonReload=no", "Job="}
	parse := func(lines []string) unit {
		t.Helper()
		units, err := parseUnits([]byte(strings.Join(lines, "\n") + "\n"))
		if err != nil || len(units) != 1 {
			t.Fatalf("%q: %+v, %v", lines, units, err)
		}
		return units["a.service"]
	}
	var shown []string
	for _, line := range normal {
		name, _, _ := strings.Cut(line, "=")
		shown = append(shown, name)
	}
	asked := strings.Split(unitProperties, ",")
	slices.Sort(shown)
	slices.Sort(asked)
	if !slices.Equal(slices.Compact(shown), asked) {
		t.Fatalf("asked for %v, the lines have %v", asked, shown)
	}
	want := unit{Active: "active", Sub: "running", User: "runner", Main: 4242, Cgroup: "/system.slice/a.service", Guarded: true}
	if got := parse(normal); got != want {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	// with has the lines with one of them changed, or without it.
	with := func(name, line string) []string {
		out := slices.DeleteFunc(slices.Clone(normal), func(l string) bool { return strings.HasPrefix(l, name) })
		if line != "" {
			out = append(out, line)
		}
		return out
	}
	last := "ExecConditionEx={ path=/usr/bin/test"
	for name, lines := range map[string][]string{
		"none":                         with("ExecConditionEx=", ""),
		"none, on a systemd before it": with("ExecConditionEx=", "ExecConditionEx="),
		"the other way round":          with(last, strings.Replace(condition, "test ! -e", "test -e", 1)),
		"another file":                 with(last, strings.Replace(condition, "/hold", "/held", 1)),
		"another program":              with(last, strings.Replace(condition, "path=/usr/bin/test", "path=/usr/local/bin/test", 1)),
		"with one argument more":       with(last, strings.Replace(condition, "/hold ;", "/hold -o x ;", 1)),
		"one whose failure is ignored": with(last, strings.Replace(condition, "flags= ;", "flags=ignore-failure ;", 1)),
		"as root":                      with(last, strings.Replace(condition, "flags= ;", "flags=privileged ;", 1)),
		"changed on disk since":        with("NeedDaemonReload", "NeedDaemonReload=yes"),
		"nobody knows whether it was":  with("NeedDaemonReload", ""),
		"in another property":          with(last, strings.Replace(condition, "ExecConditionEx", "ExecStartPreEx", 1)),
	} {
		if parse(lines).Guarded {
			t.Errorf("%s: taken as the start condition", name)
		}
	}
	for name, lines := range map[string][]string{
		"another one stops it when it starts": with("ConflictedBy=", "ConflictedBy=other.service"),
		"it stops with another":               with("PartOf=", "PartOf=other.service"),
		"it is bound to another":              with("BindsTo=", "BindsTo=dev-x.device"),
		"another one passes its stop on":      with("StopPropagatedFrom=", "StopPropagatedFrom=other.service"),
		"it can't run beside another":         with("Conflicts=", "Conflicts=shutdown.target other.service"),
		"nor beside this one alone":           with("Conflicts=", "Conflicts=other.service"),
		"systemd does not show one of them":   with("StopPropagatedFrom=", ""),
	} {
		if !parse(lines).Tied {
			t.Errorf("%s: not seen", name)
		}
	}
	if parse(with("Conflicts=", "Conflicts=")).Tied { // as of one that may go on at the end
		t.Error("no conflict at all is none")
	}
	if !parse(with("Job=", "Job=4711")).Job {
		t.Error("a queued start is not seen")
	}

	units, err := parseUnits([]byte("Id=a.service\nMainPID=0\nLoadState=loaded\nActiveState=inactive\nSubState=dead\n\n" +
		"Id=named.service\nMainPID=0\nLoadState=not-found\nActiveState=inactive\n\n" +
		"Id=gone.service\nMainPID=7\nLoadState=not-found\nActiveState=active\n"))
	if err != nil || len(units) != 2 || units["a.service"].Active != "inactive" || units["gone.service"].Main != 7 {
		t.Fatalf("%+v, %v", units, err)
	}
	for _, bad := range []string{"", "Id=a.service\nMainPID=x\nActiveState=active", "MainPID=1\nActiveState=active", "Id=a.service\nMainPID=1"} {
		if units, err := parseUnits([]byte(bad)); err == nil {
			t.Errorf("%q: %+v", bad, units)
		}
	}
}

func TestAddInstalled(t *testing.T) {
	units := map[string]unit{"actions.runner.a.service": {Active: "active", Main: 5}}
	addInstalled(units, "actions.runner.a.service enabled enabled\nactions.runner.b.service   disabled -\nssh.service enabled enabled\n\n")
	want := map[string]unit{"actions.runner.a.service": {Active: "active", Main: 5}, "actions.runner.b.service": {Active: "inactive"}}
	if !reflect.DeepEqual(units, want) {
		t.Fatalf("%+v", units)
	}
}

func TestParseSudo(t *testing.T) {
	for out, want := range map[string]bool{
		"User runner is not allowed to run sudo on build-1.\n":                                                   false,
		"Matching Defaults entries for a on build-1:\nUser a may run the following commands on build-1:\n (ALL)": true,
	} {
		if got, err := parseSudo(out); err != nil || got != want {
			t.Errorf("%q: %v, %v", out, got, err)
		}
	}
	for _, out := range []string{"", "sudo: a password is required\n", "sudo: unknown user"} {
		if _, err := parseSudo(out); err == nil {
			t.Errorf("%q was taken for an answer", out)
		}
	}
}

func TestReadUptime(t *testing.T) {
	if s, err := readUptime([]byte("350735.47 234388.90\n")); err != nil || s != 350735.47 {
		t.Fatal(s, err)
	}
	if _, err := readUptime(nil); err == nil {
		t.Fatal("nothing was taken for a time")
	}
}
