package pause

import (
	"io/fs"
	"reflect"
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

func TestReadFrozen(t *testing.T) {
	files := fstest.MapFS{
		"a/cgroup.events": {Data: []byte("populated 1\nfrozen 1\n")},
		"b/cgroup.events": {Data: []byte("populated 1\nfrozen 0\n")},
		"c/cgroup.events": {Data: []byte("populated 1\n")}, // a kernel without the freezer
	}
	for cgroup, want := range map[string]bool{"/a": true, "/b": false, "/gone": false} {
		if got, err := readFrozen(files, cgroup); err != nil || got != want {
			t.Errorf("%s: %v, %v", cgroup, got, err)
		}
	}
	if _, err := readFrozen(files, "/c"); err == nil {
		t.Error("no answer was taken for one")
	}
}

func TestParseUnits(t *testing.T) {
	block := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	units, err := parseUnits([]byte(strings.Join([]string{
		block("MainPID=4242", "ControlGroup=/system.slice/a.service", "User=runner", "Id=a.service", "LoadState=loaded", "ActiveState=active", "SubState=running", "ConditionResult=yes", "ConditionTimestampMonotonic=5"),
		block("MainPID=0", "ControlGroup=", "User=", "Id=kept.service", "LoadState=loaded", "ActiveState=inactive", "SubState=dead", "ConditionResult=no", "ConditionTimestampMonotonic=5"),
		block("MainPID=0", "ControlGroup=", "User=", "Id=never.service", "LoadState=loaded", "ActiveState=inactive", "SubState=dead", "ConditionResult=no", "ConditionTimestampMonotonic=0"),
		block("MainPID=0", "ControlGroup=", "User=", "Id=named.service", "LoadState=not-found", "ActiveState=inactive", "SubState=dead", "ConditionResult=no", "ConditionTimestampMonotonic=0"),
	}, "\n")))
	want := map[string]unit{
		"a.service":     {Active: "active", Sub: "running", User: "runner", Main: 4242, Cgroup: "/system.slice/a.service"},
		"kept.service":  {Active: "inactive", Sub: "dead", Kept: true},
		"never.service": {Active: "inactive", Sub: "dead"},
	}
	if err != nil || !reflect.DeepEqual(units, want) {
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

func TestParseCondition(t *testing.T) {
	const no, hold = `{"type":"b","data":false}` + "\n", `["ConditionPathExists",false,true,"/var/lib/agentsmith-pause/hold",1]`
	say := func(reload, conditions string) error {
		return parseCondition([]byte(reload + `{"type":"a(sbbsi)","data":[` + conditions + `]}` + "\n"))
	}
	if err := say(no, `["ConditionACPower",false,false,"true",0],`+hold); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"none":                        say(no, ""),
		"only one of several":         say(no, strings.Replace(hold, "false,true", "true,true", 1)),
		"the other way round":         say(no, strings.Replace(hold, "false,true", "false,false", 1)),
		"another file":                say(no, strings.Replace(hold, "/hold", "/held", 1)),
		"another type":                say(no, strings.Replace(hold, "PathExists", "PathIsDirectory", 1)),
		"unit files changed since":    say(strings.Replace(no, "false", "true", 1), hold),
		"no word about the unit file": say(`{}`, hold),
		"no output":                   parseCondition(nil),
	} {
		if err == nil {
			t.Errorf("%s: taken as a start condition", name)
		}
	}
}

func TestUnitObject(t *testing.T) {
	if got, want := unitObject(`actions.runner.a-b.c\x2d1.service`), `/org/freedesktop/systemd1/unit/actions_2erunner_2ea_2db_2ec_5cx2d1_2eservice`; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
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

// The lines are those of the runner's own source.
func TestLastEntry(t *testing.T) {
	line := func(level, source, text string) string {
		return "[" + logAt + " " + level + " " + source + "] " + text + "\n"
	}
	const free, busy, other = acceptedNo, acceptedYes, acceptedUnknown
	online := line("INFO", "BrokerMessageListener", "Received job status event. JobState: Online")
	taken := line("INFO", "JobDispatcher", "Job request 7 for plan 1-2 job 3-4 received.")
	for text, want := range map[string]string{
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Listening for Jobs"): free,
		online: free,
		line("INFO", "MessageListener", "Received job status event. JobState: Online"):                              free,
		line("INFO", "Runner", "Skipping message Job. Job not found"):                                               free,
		line("ERR ", "Runner", "Caught exception from acquiring job message: System.Net.Http.HttpRequestException"): free,

		taken: busy,
		line("INFO", "BrokerMessageListener", "Acknowledging runner request '0a-1b'."):                busy,
		line("INFO", "MessageListener", "Acknowledging runner request '0a-1b'."):                      busy,
		line("INFO", "Runner", "Received job message of length 4711 from service, with hash 'ab'"):    busy,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Busy"):            busy,
		line("INFO", "MessageListener", "Received job status event. JobState: Busy"):                  busy,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Running job: build"):                         busy,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Running job: "+logAt+": Listening for Jobs"): busy,

		// None of these says anything.
		"":   other,
		"\n": other,
		line("INFO", "Runner", "Received job status event. JobState: Online"):                                      other,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Offline"):                      other,
		line("INFO", "BrokerMessageListener", "Received job status event. JobState: Online or so"):                 other,
		line("INFO", "JobDispatcher", "Job request 3-4 processed succeed."):                                        other,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Job Listening for Jobs completed with result: Succeeded"): other,
		line("INFO", "Terminal", "WRITE LINE: "+logAt+": Listening for Jobs or so"):                                other,
		line("INFO", "Terminal", "WRITE LINE: x "+logAt+": Listening for Jobs"):                                    other,
		"x " + online: other,

		// The last one counts, whatever else comes after it.
		online + taken: busy,
		taken + online: free,
		online + taken + line("INFO", "HostContext", "Well known directory") + "   at System.Net\n\n": busy,
		taken + online + "   at " + taken: free,

		// A line that isn't finished could be one of them.
		online + strings.TrimSuffix(taken, "\n"):       other,
		online + "[" + logAt + " INFO JobDispatcher] ": other,
	} {
		if got := lastEntry([]byte(text)); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}
