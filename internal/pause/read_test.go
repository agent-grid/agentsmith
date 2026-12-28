package pause

import (
	"io/fs"
	"maps"
	"math"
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
		"ControlGroup=/system.slice/a.service", "User=runner", "Id=a.service", "PartOf=", `BindsTo="dev-by\\x2did-c.device" d.service`, "Conflicts=shutdown.target", "ConflictedBy=",
		"StopPropagatedFrom=", `Requires=system.slice -.mount "srv-a\\x2db\\x2dc.mount"`, "Requisite=b.target", "LoadState=loaded", "ActiveState=active",
		"SubState=running", "NeedDaemonReload=no", "Job="}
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
	want := unit{Active: "active", Sub: "running", User: "runner", Main: 4242, Cgroup: "/system.slice/a.service", Guarded: true,
		Needs: []string{"system.slice", "-.mount", `srv-a\x2db\x2dc.mount`, "b.target", `dev-by\x2did-c.device`, "d.service"}}
	if got := parse(normal); !reflect.DeepEqual(got, want) {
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
		"another one passes its stop on":      with("StopPropagatedFrom=", "StopPropagatedFrom=other.service"),
		"it can't run beside another":         with("Conflicts=", "Conflicts=shutdown.target other.service"),
		"nor beside this one alone":           with("Conflicts=", "Conflicts=other.service"),
		"systemd does not show one of them":   with("StopPropagatedFrom=", ""),
		"nor what it can't run beside":        with("Conflicts=", ""),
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

	const links = "Requires=\nRequisite=\nBindsTo=\nJob=\n"
	units, err := parseUnits([]byte(links + "Id=a.service\nMainPID=0\nLoadState=loaded\nActiveState=inactive\nSubState=dead\n\n" +
		links + "Id=named.service\nMainPID=0\nLoadState=not-found\nActiveState=inactive\n\n" +
		links + "Id=gone.service\nMainPID=7\nLoadState=not-found\nActiveState=active\n\n" +
		links + "Id=-.mount\nLoadState=loaded\nActiveState=active\n")) // only a service has a main process
	if err != nil || len(units) != 3 || units["a.service"].Active != "inactive" || units["gone.service"].Main != 7 || units["-.mount"].Active != "active" {
		t.Fatalf("%+v, %v", units, err)
	}
	for _, bad := range []string{"", links + "Id=a.service\nMainPID=x\nActiveState=active", links + "Id=a.service\nActiveState=active",
		links + "MainPID=1\nActiveState=active", links + "Id=a.service\nMainPID=1",
		// What it needs, and whether it is to change, has to be said.
		strings.Join(with("Requires=", ""), "\n"), strings.Join(with("Requisite=", ""), "\n"), strings.Join(with("BindsTo=", ""), "\n"),
		strings.Join(with("Job=", ""), "\n")} {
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

func TestParseUnitNames(t *testing.T) {
	const (
		loaded = `{"type":"a(ssssssouso)","data":[[["cron.service","Jobs","loaded","active","running","","/x",0,"","/"],` +
			`["boot.mount","/boot","loaded","active","mounted","","/x",0,"","/"]]]}` + "\n"
		files = `{"type":"a(ss)","data":[[["/usr/lib/systemd/system/cron.service","enabled"],["/usr/lib/systemd/system/a.timer","static"],` +
			`["/usr/lib/systemd/system/b.service","disabled"],["/etc/systemd/system/c.service","masked"],["/run/systemd/system/d.service","masked-runtime"],` +
			`["/etc/systemd/system/e.service","bad"],["/usr/lib/systemd/system/f@.service","indirect"],["/run/systemd/system/g.service","enabled-runtime"],` +
			`["/usr/lib/systemd/system/h@.service","disabled"],["/usr/lib/systemd/system/boot.mount","disabled"]]]}` + "\n"
	)
	names, unused, err := parseUnitNames([]byte(loaded), []byte(files))
	want := []string{"a.timer", "b.service", "boot.mount", "cron.service", "e.service", "f@actions.runner.x.service", "g.service", "h@actions.runner.x.service"}
	if err != nil || !slices.Equal(names, want) {
		t.Fatalf("got  %q, %v\nwant %q", names, err, want)
	}
	if want := map[string]bool{"b.service": true, "h@actions.runner.x.service": true}; !maps.Equal(unused, want) {
		t.Fatalf("unused: %v, want %v", unused, want)
	}
	for name, args := range map[string][2]string{
		"no answer":        {"", files},
		"no second answer": {loaded, ""},
		"no units":         {`{"type":"a(ssssssouso)","data":[[]]}`, files},
		"no files":         {loaded, `{"type":"a(ss)","data":[[]]}`},
		"another form":     {`{"type":"as","data":[["cron.service"]]}`, files},
	} {
		if names, _, err := parseUnitNames([]byte(args[0]), []byte(args[1])); err == nil {
			t.Errorf("%s: %q", name, names)
		}
	}
}

// properties are what busctl prints for GetAll.
func properties(p ...string) []byte {
	return []byte(`{"type":"a{sv}","data":[{` + strings.Join(p, ",") + "}]}\n")
}

func TestParseSysUnit(t *testing.T) {
	const (
		id     = `"Id":{"type":"s","data":"x.service"}`
		loaded = `"LoadState":{"type":"s","data":"loaded"}`
		times  = `,0,0,0,0,0,0,0]`
		start  = `"ExecStart":{"type":"a(sasbttttuii)","data":[["/usr/bin/x",["/usr/bin/x","-a","b c"],false` + times + `]}`
	)
	user := func(name string) string { return `"User":{"type":"s","data":"` + name + `"}` }
	// How systemd gives the same command with its prefixes.
	prefixed := func(list, flags string) string {
		return `"` + list + `Ex":{"type":"a(sasasttttuii)","data":[["/usr/bin/x",["x","-a","b c"],[` + flags + `]` + times + `]}`
	}
	command := [][]string{{"/usr/bin/x", "-a", "b c"}}
	for name, c := range map[string]struct {
		out  []byte
		want sysUnit
	}{
		"all of it": {properties(id, loaded, user(""), start,
			`"FragmentPath":{"type":"s","data":"/etc/systemd/system/x.service"}`, `"SourcePath":{"type":"s","data":"/etc/init.d/x"}`,
			`"DropInPaths":{"type":"as","data":["/etc/systemd/system/x.service.d/a.conf"]}`,
			`"EnvironmentFiles":{"type":"a(sb)","data":[["/etc/default/x",true]]}`,
			`"Wants":{"type":"as","data":["a.service"]}`, `"Requires":{"type":"as","data":["b.service"]}`, `"BindsTo":{"type":"as","data":["c.service"]}`,
			`"Upholds":{"type":"as","data":["d.service"]}`, `"OnFailure":{"type":"as","data":["e.service"]}`, `"OnSuccess":{"type":"as","data":["f.service"]}`,
			`"Triggers":{"type":"as","data":["g.service"]}`, `"After":{"type":"as","data":["h.service"]}`,
			`"Conflicts":{"type":"as","data":["i.service"]}`, `"PropagatesStopTo":{"type":"as","data":["j.service"]}`, `"ConflictedBy":{"type":"as","data":["k.service"]}`,
			`"NeedDaemonReload":{"type":"b","data":true}`,
			`"Restart":{"type":"s","data":"on-failure"}`, `"KillMode":{"type":"s","data":"process"}`, `"TimeoutStopUSec":{"type":"t","data":90000000}`,
			`"WatchdogUSec":{"type":"t","data":0}`, `"RuntimeMaxUSec":{"type":"t","data":18446744073709551615}`),
			sysUnit{Name: "x.service", Commands: command,
				Files:  []string{"/etc/systemd/system/x.service.d/a.conf", "/etc/default/x", "/etc/systemd/system/x.service", "/etc/init.d/x"},
				Starts: []string{"a.service", "b.service", "c.service", "d.service", "e.service", "f.service", "g.service"},
				Stops:  []string{"i.service", "j.service"}, Stale: true,
				Restart: "on-failure", KillMode: "process", Stop: 90e6, RunLimit: math.MaxUint64}},
		"a target":                      {properties(id, loaded), sysUnit{Name: "x.service"}},
		"as root by name":               {properties(id, loaded, user("root"), start), sysUnit{Name: "x.service", User: "root", Commands: command}},
		"as root by its id":             {properties(id, loaded, user("0"), start), sysUnit{Name: "x.service", User: "0", Commands: command}},
		"as another account":            {properties(id, loaded, user("app"), start), sysUnit{Name: "x.service", User: "app"}},
		"as an account made for it":     {properties(id, loaded, start, `"DynamicUser":{"type":"b","data":true}`), sysUnit{Name: "x.service"}},
		"only its start as an account":  {properties(id, loaded, user("app"), start, `"PermissionsStartOnly":{"type":"b","data":true}`), sysUnit{Name: "x.service", User: "app", Commands: command}},
		"with +":                        {properties(id, loaded, user("app"), prefixed("ExecStart", `"privileged"`)), sysUnit{Name: "x.service", User: "app", Commands: command}},
		"with !":                        {properties(id, loaded, user("app"), prefixed("ExecStart", `"no-setuid"`)), sysUnit{Name: "x.service", User: "app", Commands: command}},
		"with !!":                       {properties(id, loaded, user("app"), prefixed("ExecStart", `"ambient"`)), sysUnit{Name: "x.service", User: "app", Commands: command}},
		"with -":                        {properties(id, loaded, user("app"), prefixed("ExecStart", `"ignore-failure"`)), sysUnit{Name: "x.service", User: "app"}},
		"both forms of one command":     {properties(id, loaded, user("app"), start, prefixed("ExecStart", `"privileged"`)), sysUnit{Name: "x.service", User: "app", Commands: command}},
		"the environment of an account": {properties(id, loaded, user("app"), start, `"EnvironmentFiles":{"type":"a(sb)","data":[["/etc/default/x",true]]}`), sysUnit{Name: "x.service", User: "app"}},
		"that of a runner": {properties(strings.Replace(id, "x.service", serviceA, 1), loaded, user("runner"), start, `"EnvironmentFiles":{"type":"a(sb)","data":[["/etc/default/x",true]]}`),
			sysUnit{Name: serviceA, User: "runner", Files: []string{"/etc/default/x"}}},
		"missing": {properties(id, `"LoadState":{"type":"s","data":"not-found"}`, start), sysUnit{}},
		"masked":  {properties(id, `"LoadState":{"type":"s","data":"masked"}`), sysUnit{}},
	} {
		if got, err := parseSysUnit(c.out); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, %v\nwant %+v", name, got, err, c.want)
		}
	}
	// A setting counts as soon as it says something.
	for name, data := range map[string][2]string{
		"PassEnvironment": {`[]`, `["LD_PRELOAD"]`}, "PAMName": {`""`, `"login"`}, "RootDirectory": {`""`, `"/srv/root"`}, "RootImage": {`""`, `"/srv/root.raw"`},
		"MountImages": {`[]`, `[["/a","/b",false,[]]]`}, "ExtensionImages": {`[]`, `[["/a",false,[]]]`}, "ExtensionDirectories": {`[]`, `["/a"]`},
		"BindPaths": {`[]`, `[["/a","/run",false,0]]`}, "BindReadOnlyPaths": {`[]`, `[["/a","/run",false,0]]`},
		"TemporaryFileSystem": {`[]`, `[["/run",""]]`}, "InaccessiblePaths": {`[]`, `["/run"]`},
	} {
		for i, want := range [][]string{nil, {name + "="}} {
			got, err := parseSysUnit(properties(id, loaded, `"`+name+`":{"type":"x","data":`+data[i]+`}`))
			if err != nil || !slices.Equal(got.Blinding, want) {
				t.Errorf("%s=%s: %q, %v", name, data[i], got.Blinding, err)
			}
		}
	}
	// Whatever root runs at any time of a unit's life counts.
	for _, list := range []string{"ExecCondition", "ExecStartPre", "ExecStart", "ExecStartPost", "ExecReload", "ExecStopPre", "ExecStop", "ExecStopPost"} {
		if got, err := parseSysUnit(properties(id, loaded, prefixed(list, ""))); err != nil || !reflect.DeepEqual(got.Commands, command) {
			t.Errorf("%s: %+v, %v", list, got, err)
		}
	}
	for name, out := range map[string][]byte{
		"no answer":              nil,
		"no name":                properties(loaded),
		"no word whether loaded": properties(id),
		"a command in another form": properties(id, loaded,
			`"ExecStart":{"type":"as","data":["/usr/bin/x"]}`),
		"a list in another form": properties(id, loaded, `"Wants":{"type":"s","data":"a.service"}`),
		"a limit below zero":     properties(id, loaded, `"WatchdogUSec":{"type":"x","data":-1}`),
	} {
		if got, err := parseSysUnit(out); err == nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestParseSockets(t *testing.T) {
	const (
		unix = "Num       RefCount Protocol Flags    Type St Inode Path\n" +
			"0000000000000000: 00000002 00000000 00010000 0001 01 20101 /run/docker.sock\n" +
			"0000000000000000: 00000003 00000000 00000000 0001 03 20102 /run/docker.sock\n" +
			"0000000000000000: 00000002 00000000 00010000 0001 01 20103 /srv/a b.sock\n" +
			"0000000000000000: 00000002 00000000 00010000 0001 01 20104 @abstract\n" +
			"0000000000000000: 00000003 00000000 00000000 0001 03 20105\n"
		head = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	)
	line := func(local, state string) string {
		return "   0: " + local + " 00000000:0000 " + state + " 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0\n"
	}
	files := []string{"/run/docker.sock", "/srv/a b.sock"}
	for name, c := range map[string]struct {
		tcp  string
		want []string
	}{
		"no port":               {head + line("00000000:0016", "0A"), files},
		"Docker's":              {head + line("0100007F:0947", "0A"), append([]string{files[0], files[1]}, dockerPort)},
		"Docker's over IPv6":    {head + line("00000000000000000000000000000000:0947", "0A"), append([]string{files[0], files[1]}, dockerPort)},
		"a connection from it":  {head + line("0100007F:0947", "01"), files},
		"a port that ends so":   {head + line("0100007F:10947", "0A"), files},
		"the machine's address": {head + line("09470947:0016", "0A"), files},
	} {
		if got := parseSockets(unix, c.tcp); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestCountsHere(t *testing.T) {
	caps := func(revision byte, root ...byte) []byte {
		return append([]byte{1, 0, 0, revision, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, root...)
	}
	for name, c := range map[string]struct {
		caps []byte
		want bool
	}{
		"none":                         {nil, false},
		"for every root":               {caps(2), true},
		"for the root of the machine":  {caps(3, 0, 0, 0, 0), true},
		"for the root of a container":  {caps(3, 0xa0, 0x86, 1, 0), false},
		"a revision that is not known": {caps(4, 0xa0, 0x86, 1, 0), true},
		"half of one":                  {caps(3)[:9], true},
	} {
		if got := countsHere(c.caps); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestUnitObject(t *testing.T) {
	if got, want := unitObject(`actions.runner.a-b.c\x2d1.service`), `/org/freedesktop/systemd1/unit/actions_2erunner_2ea_2db_2ec_5cx2d1_2eservice`; got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestParseSudo(t *testing.T) {
	const (
		defaults = "Matching Defaults entries for a on build-1:\n    env_reset, mail_badpass\n\n"
		may      = "User a may run the following commands on build-1:\n"
		ours     = "(root) NOPASSWD: sha256:0a1b /usr/local/libexec/agentsmith-pause "
	)
	for out, want := range map[string][]string{
		defaults + may + "    " + ours + "\"\"\n":                      {ours + `""`},
		defaults + may + "    " + ours + `\"\"` + "\n":                 {ours + `""`}, // before sudo 1.9.13
		may + "    (ALL : ALL) ALL\n    (root) NOPASSWD: /bin/x, /y\n": {"(ALL : ALL) ALL", "(root) NOPASSWD: /bin/x, /y"},
		may: nil,
	} {
		if may, got, err := parseSudo(out); err != nil || !may || !slices.Equal(got, want) {
			t.Errorf("%q: %v, %q, %v", out, may, got, err)
		}
	}
	if may, rules, err := parseSudo("User runner is not allowed to run sudo on build-1.\n"); may || rules != nil || err != nil {
		t.Errorf("a clear no: %v, %q, %v", may, rules, err)
	}
	for _, out := range []string{"", "sudo: a password is required\n", "sudo: unknown user"} {
		if _, _, err := parseSudo(out); err == nil {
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
