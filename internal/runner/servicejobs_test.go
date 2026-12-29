//go:build !windows

package runner

import (
	"context"
	"encoding/binary"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/agent-grid/agentsmith/internal/api"
)

const jobRoot = "/home/runner/runner-1"

func xmlPlist(label, workDir string, args ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>EnvironmentVariables</key><dict><key>Label</key><string>not-this-one</string></dict>
<key>RunAtLoad</key><true/>
<key>Label</key><string>` + label + `</string>
<key>UserName</key><string>runner</string>
<key>ProgramArguments</key><array>`)
	for _, arg := range args {
		b.WriteString("<string>" + strings.ReplaceAll(arg, "&", "&amp;") + "</string>")
	}
	b.WriteString("</array>\n")
	if workDir != "" {
		b.WriteString("<key>WorkingDirectory</key><string>" + workDir + "</string>\n")
	}
	b.WriteString("</dict></plist>\n")
	return b.String()
}

// binPlist writes the binary format: the top dictionary is object 0, a wide
// string is UTF-16, and a true stands for a key that is not read.
func binPlist(label, workDir string, args ...string) string {
	var objects []string
	text := func(s string) byte {
		marker, body, n := byte(0x50), s, len(s)
		if strings.ContainsFunc(s, func(r rune) bool { return r > 127 }) {
			units := utf16.Encode([]rune(s))
			marker, body, n = 0x60, "", len(units)
			for _, u := range units {
				body += string([]byte{byte(u >> 8), byte(u)})
			}
		}
		head := string([]byte{marker | byte(n)})
		if n >= 15 {
			head = string([]byte{marker | 0xF, 0x10, byte(n)})
		}
		objects = append(objects, head+body)
		return byte(len(objects) - 1)
	}
	objects = append(objects, "")
	keys := []byte{text("RunAtLoad"), text("Label"), text("ProgramArguments")}
	objects = append(objects, "\x09")
	values := []byte{byte(len(objects) - 1), text(label), 0}
	array := []byte{0xA0 | byte(len(args))}
	for _, arg := range args {
		array = append(array, text(arg))
	}
	objects = append(objects, string(array))
	values[2] = byte(len(objects) - 1)
	if workDir != "" {
		keys, values = append(keys, text("WorkingDirectory")), append(values, text(workDir))
	}
	objects[0] = string([]byte{0xD0 | byte(len(keys))}) + string(keys) + string(values)

	return binObjects(objects)
}

// binObjects writes a binary list of objects that refer to each other by
// one-byte numbers; object 0 is the top one.
func binObjects(objects []string) string { return binList(objects, 0) }

func binList(objects []string, top int) string {
	out := []byte("bplist00")
	var table []byte
	for _, object := range objects {
		table = binary.BigEndian.AppendUint16(table, uint16(len(out)))
		out = append(out, object...)
	}
	at := len(out)
	out = append(out, table...)
	out = append(out, 0, 0, 0, 0, 0, 0, 2, 1)
	out = binary.BigEndian.AppendUint64(out, uint64(len(objects)))
	out = binary.BigEndian.AppendUint64(out, uint64(top))
	out = binary.BigEndian.AppendUint64(out, uint64(at))
	return string(out)
}

func TestParseLaunchdJob(t *testing.T) {
	for format, write := range map[string]func(string, string, ...string) string{"xml": xmlPlist, "binary": binPlist} {
		// Both shapes seen in the field, a folder with a space and a letter
		// outside ASCII, and a wrapper that only has the working directory.
		for _, tc := range []struct {
			root, workDir string
			args          []string
		}{
			{jobRoot, "", []string{"/bin/bash", jobRoot + "/bin/runsvc.sh"}},
			{jobRoot, "", []string{"/bin/bash", jobRoot + "/runsvc.sh"}},
			{"/home/runner/läufer 1", "", []string{"/home/runner/läufer 1/run.sh"}},
			{jobRoot, jobRoot, []string{"/usr/local/bin/start-runner"}},
		} {
			job, err := parseLaunchdJob([]byte(write("com.example.runner", tc.workDir, tc.args...)))
			if err != nil || job.name != "com.example.runner" || !job.runsFrom([]string{tc.root}) || job.touches([]string{"/home/runner/runner-10"}) {
				t.Errorf("%s %q: %+v %v", format, tc.args, job, err)
			}
		}
		for _, label := range []string{`a" => disabled`, "a\nb", strings.Repeat("a", 250) + "123456"} {
			if format == "binary" && len(label) > 255 {
				continue
			}
			if job, err := parseLaunchdJob([]byte(write(label, jobRoot, "/bin/true"))); err != nil || job.name != "" {
				t.Errorf("%s: label %q is used", format, job.name)
			}
		}
		if job, err := parseLaunchdJob([]byte(write("", jobRoot, "/bin/true"))); err != nil || len(job.paths) != 0 {
			t.Errorf("%s: a list without a label is a job: %+v %v", format, job, err)
		}
	}
	good := xmlPlist("com.example.runner", jobRoot, "/bin/true")
	for name, data := range map[string]string{
		"empty": "", "text": "{ Label = x; }", "cut": good[:len(good)-30], "other": "<html><dict></dict></html>",
		"not a dict":  `<plist><array/></plist>`,
		"label twice": strings.Replace(good, "</dict></plist>", "<key>Label</key><string>b</string></dict></plist>", 1),
		"wrong type":  strings.Replace(good, "<string>/bin/true</string>", "<integer>1</integer>", 1),
	} {
		if job, err := parseLaunchdJob([]byte(data)); err == nil {
			t.Errorf("%s: read as %+v", name, job)
		}
	}
}

// Whatever is broken in a binary list, it is refused, without a crash.
func TestPlistBinaryBroken(t *testing.T) {
	good := []byte(binPlist("com.example.runner", jobRoot, "/bin/bash", jobRoot+"/runsvc.sh"))
	for n := range good {
		_, _ = plistBinary(good[:n])
		for _, v := range []byte{0, 1, 0x1F, 0x5F, 0x80, 0xAF, 0xDF, 0xFF} {
			bad := slices.Clone(good)
			bad[n] = v
			_, _ = plistBinary(bad)
			for i := n; i < min(n+8, len(bad)); i++ {
				bad[i] = 0xFF
			}
			_, _ = plistBinary(bad)
		}
	}
	if _, err := plistBinary(good[:len(good)-1]); err == nil {
		t.Error("a cut list was read")
	}
}

func TestNamesPath(t *testing.T) {
	for text, want := range map[string]bool{
		"cd /r/runner-1 && ./run.sh": true, "cd '/r/runner-1/bin'": true, "--dir=/r/runner-1": true, "/r/runner-1": true,
		"cd /r/runner-10 && ./run.sh": false, "cd /r/runner-1.old": false, "/mnt/r/runner-1/run.sh": false, "": false,
		"cp /r/runner-10 /r/runner-1": true,
	} {
		if got := namesPath(text, "/r/runner-1"); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func plistJob(t *testing.T, label, workDir string, args ...string) folderJob {
	t.Helper()
	job, err := parseLaunchdJob([]byte(xmlPlist(label, workDir, args...)))
	if err != nil {
		t.Fatal(err)
	}
	job.domain = "system"
	if err := job.finish(true); err != nil {
		t.Fatal(err)
	}
	return job
}

// macOS without a readable .service: the one job of the folder is asked about.
func TestServiceStateByFolderLaunchd(t *testing.T) {
	list := "disabled services = {\n\t\"com.example.off\" => disabled\n\t\"com.example.off-2\" => disabled\n\t\"com.example.off-3\" => disabled\n\t\"com.example.on\" => enabled\n}\n"
	job := func(label string, args ...string) folderJob { return plistJob(t, label, "", args...) }
	agents := job("com.example.off", jobRoot+"/run.sh")
	agents.name, agents.domain = "", ""
	mine := job("com.example.off", "/bin/bash", jobRoot+"/bin/runsvc.sh")
	old2 := plistJob(t, "com.example.off-2", jobRoot, "/bin/bash", jobRoot+"/bin/runsvc.sh")
	old3 := plistJob(t, "com.example.off-3", jobRoot, "/bin/bash", jobRoot+"/bin/runsvc.sh")
	var many []folderJob
	for n := range maxRunnerUnits + 1 {
		many = append(many, job("com.example.off-"+string(rune('a'+n)), jobRoot+"/run.sh"))
	}
	other := Local{Root: "/home/runner/runner-10"}
	managed := Local{Root: "/home/runner/runner-2", RunnerState: api.RunnerState{Managed: true}}
	for name, tc := range map[string]struct {
		jobs  []folderJob
		err   error
		local []Local
		want  string
	}{
		"disabled":              {jobs: []folderJob{job("com.example.x", "/usr/bin/true"), mine}, want: "disabled"},
		"disabled, no bin":      {jobs: []folderJob{job("com.example.off", "/bin/bash", jobRoot+"/runsvc.sh")}, want: "disabled"},
		"enabled":               {jobs: []folderJob{job("com.example.on", "/bin/bash", jobRoot+"/runsvc.sh")}, want: "enabled"},
		"not listed":            {jobs: []folderJob{job("com.example.new", jobRoot+"/run.sh")}, want: "enabled"},
		"no job":                {},
		"only a longer name":    {jobs: []folderJob{job("com.example.off", "/bin/bash", "/home/runner/runner-10/runsvc.sh")}},
		"beside a longer name":  {jobs: []folderJob{job("com.example.on", "/home/runner/runner-10/runsvc.sh"), mine}, local: []Local{other}, want: "disabled"},
		"two, both disabled":    {jobs: []folderJob{mine, job("com.example.off-2", jobRoot+"/run.sh")}, want: "disabled"},
		"three, all disabled":   {jobs: []folderJob{old2, mine, old3}, want: "disabled"},
		"three, one enabled":    {jobs: []folderJob{old2, old3, job("com.example.on", "/bin/bash", jobRoot+"/bin/runsvc.sh")}, want: "enabled"},
		"three, one not listed": {jobs: []folderJob{job("com.example.new", "/bin/bash", jobRoot+"/bin/runsvc.sh"), old2, old3}, want: "enabled"},
		"the same file twice":   {jobs: []folderJob{mine, mine}, want: "disabled"},
		"two, one enabled":      {jobs: []folderJob{mine, job("com.example.on", jobRoot+"/run.sh")}, want: "enabled"},
		"second in a shell":     {jobs: []folderJob{mine, job("com.example.on", "/bin/sh", "-c", "cd "+jobRoot+" && ./run.sh")}, want: "enabled"},
		"shell one disabled":    {jobs: []folderJob{mine, job("com.example.off-2", "/bin/sh", "-c", "cd "+jobRoot+" && ./run.sh")}, want: "disabled"},
		"cleanup job enabled":   {jobs: []folderJob{mine, job("com.example.on", "/usr/bin/find", jobRoot+"/_work", "-delete")}, want: "enabled"},
		"too many":              {jobs: many},
		"one of three elsewhere too": {jobs: []folderJob{mine, old2, plistJob(t, "com.example.off-3", jobRoot, "/bin/bash", "/home/runner/runner-2/runsvc.sh")},
			local: []Local{managed}},
		"second not askable":    {jobs: []folderJob{mine, agents}},
		"only not askable":      {jobs: []folderJob{agents}},
		"same label elsewhere":  {jobs: []folderJob{mine, job("com.example.off", "/usr/bin/true")}},
		"a cleanup job":         {jobs: []folderJob{job("com.example.off", "/usr/bin/find", jobRoot+"/_work", "-delete")}},
		"names the folder only": {jobs: []folderJob{job("com.example.off", "/usr/bin/du", jobRoot)}},
		"names another runner": {jobs: []folderJob{plistJob(t, "com.example.off", jobRoot, "/bin/bash", "/home/runner/runner-2/runsvc.sh")},
			local: []Local{managed}},
		"a file not read": {jobs: []folderJob{mine}, err: os.ErrPermission},
	} {
		var asked []string
		s := &ServiceStates{goos: "darwin",
			service: func(string) (string, int, bool) { return "", 0, false },
			jobs:    func(context.Context) ([]folderJob, error) { return tc.jobs, tc.err },
			run: func(_ context.Context, name string, args ...string) (string, error) {
				asked = append(asked, name+" "+strings.Join(args, " "))
				return list, nil
			}}
		local := append([]Local{{Root: jobRoot}}, tc.local...)
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want {
			t.Errorf("%s: %q, want %q", name, local[0].ServiceState, tc.want)
		}
		if want := "/bin/launchctl print-disabled system"; tc.want != "" && !slices.Equal(asked, []string{want}) || tc.want == "" && len(asked) != 0 {
			t.Errorf("%s: asked %q", name, asked)
		}
	}
}

// The files are read only while a runner without a service is down, once a
// minute, also after a failure. A .service that can be read is used alone.
func TestServiceJobsAreCached(t *testing.T) {
	reads, named := 0, false
	var fail error
	s := &ServiceStates{goos: "darwin",
		service: func(string) (string, int, bool) {
			return "/Library/LaunchDaemons/actions.runner.acme-web.build-1.plist", 501, named
		},
		jobs: func(ctx context.Context) ([]folderJob, error) {
			if d, ok := ctx.Deadline(); !ok || time.Until(d) > serviceStateBudget {
				t.Error("no time limit")
			}
			reads++
			return []folderJob{plistJob(t, "com.example.runner", "", jobRoot+"/run.sh")}, fail
		},
		run: func(context.Context, string, ...string) (string, error) { return launchdList, nil }}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	step := func(at time.Duration, r Local, want string, wantReads int) {
		t.Helper()
		local := []Local{r}
		s.Fill(t.Context(), now.Add(at), local)
		if local[0].ServiceState != want || reads != wantReads {
			t.Fatalf("%v: %q after %d reads, want %q after %d", at, local[0].ServiceState, reads, want, wantReads)
		}
	}
	up := Local{Root: jobRoot, RunnerState: api.RunnerState{Listener: true}}
	step(0, up, "", 0)
	step(0, down(jobRoot), "enabled", 1)
	step(50*time.Second, down(jobRoot), "enabled", 1)
	fail = errors.New("no")
	step(time.Minute, down(jobRoot), "", 2)
	step(90*time.Second, down(jobRoot), "", 2)
	step(91*time.Second, up, "", 2)
	fail = nil
	step(92*time.Second, down(jobRoot), "enabled", 3) // it ran in between: read afresh
	// Beside the disabled plist of .service the folder's other job counts.
	named = true
	step(93*time.Second, down(jobRoot), "enabled", 3)
}

func TestServiceStateByFolderSystemd(t *testing.T) {
	unit := func(name, body string) folderJob {
		job, err := parseSystemdJob([]byte("[Unit]\nDescription=x\n[Service]\n" + body + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		job.name, job.domain = name, "system"
		if err := job.finish(false); err != nil {
			t.Fatal(err)
		}
		return job
	}
	user := unit("", "ExecStart="+jobRoot+"/run.sh")
	user.domain = ""
	const off, svc, offSvc = "ci-runner.service", "actions.runner.acme-web.build-1.service", "actions.runner.acme-web.off.service"
	// The other runner is up, so only the first one is asked about.
	up2 := Local{Root: "/home/runner/runner-2", RunnerState: api.RunnerState{Listener: true}}
	var tooMany []folderJob
	for n := range maxRunnerUnits + 1 {
		tooMany = append(tooMany, unit("off-"+string(rune('a'+n))+".service", "ExecStart="+jobRoot+"/run.sh"))
	}
	mine := unit(off, "ExecStart=/bin/bash "+jobRoot+"/bin/runsvc.sh")
	for name, tc := range map[string]struct {
		jobs    []folderJob
		local   []Local
		units   []string // found by its own name
		service string   // named by .service
		want    string
		asked   string
	}{
		"program":               {jobs: []folderJob{mine}, want: "disabled", asked: off},
		"program, no bin":       {jobs: []folderJob{unit(off, "ExecStart=-"+jobRoot+"/runsvc.sh")}, want: "disabled", asked: off},
		"continued line":        {jobs: []folderJob{unit(off, "ExecStart=/bin/bash \\\n  \""+jobRoot+"/run.sh\"")}, want: "disabled", asked: off},
		"working directory":     {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"\nExecStart=/usr/local/bin/start")}, want: "disabled", asked: off},
		"enabled":               {jobs: []folderJob{unit("on.service", "ExecStart="+jobRoot+"/run.sh")}, want: "enabled", asked: "on.service"},
		"longer name":           {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"0\nExecStart="+jobRoot+"0/run.sh")}},
		"two, both disabled":    {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh")}, want: "disabled", asked: off + " off-2.service"},
		"three, one enabled":    {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh"), unit("on.service", "WorkingDirectory="+jobRoot)}, want: "enabled", asked: off + " off-2.service on.service"},
		"two, and .service":     {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh")}, service: svc, want: "enabled", asked: off + " off-2.service " + svc},
		"two, one a user unit":  {jobs: []folderJob{mine, user}, service: svc},
		"too many":              {jobs: tooMany, service: svc},
		"names another runner":  {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"\nExecStart=/home/runner/runner-2/run.sh")}, local: []Local{up2}, service: svc},
		".service of another":   {jobs: []folderJob{unit(offSvc, "ExecStart=/home/runner/runner-2/run.sh")}, local: []Local{up2}, service: offSvc},
		".service, no file":     {service: offSvc, want: "disabled", asked: offSvc},
		"user unit":             {jobs: []folderJob{user}},
		"other section":         {jobs: []folderJob{unit(off, "[X]\nExecStart="+jobRoot+"/run.sh")}},
		"beside the usual unit": {jobs: []folderJob{mine}, units: []string{svc}, want: "enabled", asked: svc + " " + off},
		"usual unit old and disabled, one by hand enabled": {jobs: []folderJob{unit("on.service", "ExecStart="+jobRoot+"/run.sh")}, units: []string{offSvc},
			want: "enabled", asked: offSvc + " on.service"},
		"usual unit and one by hand, both disabled": {jobs: []folderJob{mine}, units: []string{offSvc}, want: "disabled", asked: offSvc + " " + off},
		"usual unit, a user unit by hand":           {jobs: []folderJob{user}, units: []string{offSvc}},
		".service adds only":                        {jobs: []folderJob{mine}, service: svc, want: "enabled", asked: off + " " + svc},
		".service alone":                            {service: svc, want: "enabled", asked: svc},
		"odd name":                                  {jobs: []folderJob{unit("--root=x.service", "ExecStart="+jobRoot+"/run.sh")}},
	} {
		asked := ""
		s := &ServiceStates{goos: "linux",
			units:   func([]Local) map[string][]string { return map[string][]string{"aaaaaaaaaaaa": tc.units} },
			service: func(string) (string, int, bool) { return tc.service, 1000, tc.service != "" },
			jobs:    func(context.Context) ([]folderJob, error) { return tc.jobs, nil },
			run: func(_ context.Context, _ string, args ...string) (string, error) {
				asked = strings.Join(args[7:], " ")
				var blocks []string
				for _, u := range args[7:] {
					state := "enabled"
					if u == off || strings.Contains(u, "off") {
						state = "disabled"
					}
					blocks = append(blocks, show(u, state, "inactive"))
				}
				return strings.Join(blocks, "\n"), nil
			}}
		local := append([]Local{{Root: jobRoot, RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa"}}}, tc.local...)
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want || asked != tc.asked {
			t.Errorf("%s: %q asked %q, want %q asked %q", name, local[0].ServiceState, asked, tc.want, tc.asked)
		}
	}
}

func TestJobSearchRead(t *testing.T) {
	daemons, agents, root := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "runner-1")
	put := func(dir, name, body string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	s := jobSearch{ext: ".plist", parse: parseLaunchdJob, dirs: []jobDir{{daemons, "system"}, {filepath.Join(daemons, "missing"), "system"}, {agents, ""}}}
	put(daemons, "a.plist", xmlPlist("com.example.a", "", "/bin/bash", root+"/bin/runsvc.sh"), 0o600)
	put(daemons, "b.plist", binPlist("com.example.b", "", "/bin/bash", root+"/runsvc.sh"), 0o600)
	put(daemons, "notes.txt", "not a job", 0o600)
	// launchd loads only *.plist: a backup copy is not looked at, whatever its mode.
	put(daemons, "a.plist.before-change-1", xmlPlist("com.example.old", root, root+"/run.sh"), 0)
	put(daemons, "b.plist.bak", "<plist>", 0o600)
	put(agents, "c.plist", xmlPlist("com.example.c", root, "/bin/true"), 0o600)
	if err := os.Mkdir(filepath.Join(daemons, "dir.plist"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.plist", filepath.Join(daemons, "alias.plist")); err != nil {
		t.Fatal(err)
	}
	// The runner's folder can't even be entered: only the files' text counts.
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(root), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(root), 0o700) })
	jobs, err := s.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, job := range jobs {
		if !job.runsFrom([]string{root}) {
			t.Errorf("%s is not matched", job.name)
		}
		got = append(got, job.domain+"/"+job.name)
	}
	if !slices.Equal(got, []string{"system/com.example.a", "system/com.example.b", "/"}) {
		t.Fatalf("%q", got)
	}
	if found, ok := jobsOfFolder(jobs[:2], []Local{{Root: root}}, 0, false); !ok || len(found) != 2 || found[0].name != "com.example.a" {
		t.Fatalf("%+v %v", found, ok)
	}

	// Any file that is not read makes the whole answer not known.
	for name, spoil := range map[string]func() string{
		"link":      func() string { p := filepath.Join(daemons, "x.plist"); _ = os.Symlink("/srv/x.plist", p); return p },
		"too large": func() string { return put(daemons, "x.plist", strings.Repeat(" ", maxJobFile+1), 0o600) },
		"broken":    func() string { return put(daemons, "x.plist", "<plist>", 0o600) },
		"folder":    func() string { p := filepath.Join(daemons, "x.plist"); _ = os.Mkdir(p, 0o700); return p },
		"no access": func() string { // root can read it, so there it is broken too
			body := xmlPlist("com.example.x", "", "/bin/true")
			if os.Geteuid() == 0 {
				body = ""
			}
			return put(daemons, "x.plist", body, 0)
		},
	} {
		path := spoil()
		jobs, err := s.read(t.Context())
		var unread unreadJobs
		if name == "folder" { // a folder is no job
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		} else if len(jobs) != 3 || !errors.As(err, &unread) || unread != 1 || strings.Contains(err.Error(), "x.plist") || strings.Contains(err.Error(), "/") {
			t.Errorf("%s: %d jobs, %v", name, len(jobs), err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.read(done); err == nil {
		t.Error("read on after the time was up")
	}
	if _, err := readDirMax(daemons, 2); err == nil {
		t.Error("no limit on the number of files")
	}
	if _, err := readJobFile(filepath.Join(daemons, "a.plist"), 10); err == nil {
		t.Error("no limit on the bytes of all files")
	}

	// systemd: an earlier directory shadows a later one, also when it masks.
	etc, lib := t.TempDir(), t.TempDir()
	u := jobSearch{ext: ".service", parse: parseSystemdJob, dirs: []jobDir{{etc, "system"}, {lib, "system"}}}
	body := "[Service]\nExecStart=" + jobRoot + "/run.sh\n"
	put(etc, "ci.service", body, 0o600)
	put(lib, "ci.service", "[Service]\nExecStart=/bin/true\n", 0o600)
	put(lib, "masked.service", body, 0o600)
	if err := os.Symlink("/dev/null", filepath.Join(etc, "masked.service")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(lib, "ci.service"), filepath.Join(etc, "alias.service")); err != nil {
		t.Fatal(err)
	}
	if jobs, err := u.read(t.Context()); err != nil || len(jobs) != 1 || jobs[0].name != "ci.service" || !jobs[0].runsFrom([]string{jobRoot}) {
		t.Fatalf("%+v %v", jobs, err)
	}
}

// A job may start the runner through a symbolic link of the folder.
func TestFolderJobThroughLink(t *testing.T) {
	base := t.TempDir()
	root, link := filepath.Join(base, "runner-1"), filepath.Join(base, "current")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	job := plistJob(t, "com.example.runner", "", "/bin/bash", link+"/bin/runsvc.sh")
	if found, ok := jobsOfFolder([]folderJob{job}, []Local{{Root: root}}, 0, true); !ok || len(found) != 1 {
		t.Fatal("not found")
	}
}

// A folder set up under three names keeps three daemons. All disabled: the
// runner is stopped on purpose. The current one enabled, or never disabled
// and so not in launchd's list: it is not.
func TestStoppedRunnerWithOldLabels(t *testing.T) {
	daemons := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(daemons, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	root := func(n string) string { return "/home/runner/runner-" + n }
	list := "disabled services = {\n"
	for label, at := range map[string][2]string{
		"com.example.ci-1": {"1", "disabled"}, "com.example.build-1": {"1", "disabled"}, "com.example.runner-1": {"1", "disabled"},
		"com.example.ci-2": {"2", "disabled"}, "com.example.build-2": {"2", "disabled"}, "com.example.runner-2": {"2", "enabled"},
		"com.example.ci-3": {"3", "disabled"}, "com.example.runner-3": {"3", ""},
		"com.example.runner-10": {"10", "disabled"},
	} {
		write(label+".plist", xmlPlist(label, root(at[0]), "/bin/bash", root(at[0])+"/bin/runsvc.sh"), 0o644)
		if at[1] != "" {
			list += "\t\"" + label + "\" => " + at[1] + "\n"
		}
	}
	list += "}\n"
	write("com.example.runner-2.plist.before-change-1", xmlPlist("com.example.runner-2", root("1"), root("1")+"/run.sh"), 0)
	search := jobSearch{ext: ".plist", parse: parseLaunchdJob, fold: true, dirs: []jobDir{{daemons, "system"}}}
	s := &ServiceStates{goos: "darwin", jobs: search.read,
		service: func(string) (string, int, bool) { return "", 0, false },
		run:     func(context.Context, string, ...string) (string, error) { return list, nil }}
	fill := func() string {
		sibling := Local{Root: root("10"), RunnerState: api.RunnerState{Listener: true}}
		local := []Local{down(root("1")), down(root("2")), down(root("3")), down(root("4")), sibling}
		s.Fill(t.Context(), time.Now(), local)
		return local[0].ServiceState + "," + local[1].ServiceState + "," + local[2].ServiceState + "," + local[3].ServiceState
	}
	if got := fill(); got != "disabled,enabled,enabled," {
		t.Fatalf("%q", got)
	}
	// A real plist that can't be read could be one more job of any folder.
	// The log says how many, never which file: its path names an account.
	write("com.example.locked.plist", "<plist>", 0o644)
	s.jobList = nil
	var logged strings.Builder
	log.SetOutput(&logged)
	got := fill()
	log.SetOutput(os.Stderr)
	if got != ",,," {
		t.Fatalf("with a file that is not read: %q", got)
	}
	if text := logged.String(); !strings.Contains(text, "1 of the service files can't be read") || strings.Contains(text, "locked") || strings.Contains(text, daemons) {
		t.Fatalf("logged %q", text)
	}
}

// An enabled job may spell the runner's folder another way. It still counts,
// or the runner would read disabled beside its one disabled job. And a job
// that starts a runner script from a folder no known runner has may start any
// of them: then nothing reads disabled.
func TestFolderJobSpelledAnotherWay(t *testing.T) {
	base := t.TempDir()
	root, link, tool, stranger := filepath.Join(base, "runner-1"), filepath.Join(base, "current"), filepath.Join(base, "tool"), filepath.Join(base, "runner-2")
	for _, dir := range []string{filepath.Join(root, "bin"), tool, filepath.Join(stranger, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join(tool, "run.sh"), filepath.Join(stranger, "run.sh"), filepath.Join(stranger, "runsvc.sh"), filepath.Join(stranger, "bin", "Runner.Listener")} {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	none := func(string) (string, int, bool) { return "", 0, false }
	known := Local{Root: stranger, RunnerState: api.RunnerState{Listener: true}}
	list := "disabled services = {\n\t\"com.example.off\" => disabled\n\t\"com.example.off-2\" => disabled\n\t\"com.example.on\" => enabled\n}\n"
	// Whether a script is there is asked of the file system, whatever the OS.
	// Where it takes either case (macOS by default), RUNSVC.SH is the
	// stranger's runsvc.sh: a stray starter. Where it does not (Linux), no
	// such file exists, so that job starts nothing.
	upperCase := "disabled"
	if _, err := os.Stat(filepath.Join(stranger, "RUNSVC.SH")); err == nil {
		upperCase = ""
	}
	for name, tc := range map[string]struct {
		workDir string
		args    []string
		label   string // of the second job, enabled unless named
		local   []Local
		want    string
	}{
		"working directory through a link, relative script": {workDir: link, args: []string{"/bin/bash", "./run.sh"}, want: "enabled"},
		"shell line through a link":                         {args: []string{"/bin/sh", "-c", "cd " + link + " && ./run.sh"}, want: "enabled"},
		"other letter case":                                 {args: []string{"/bin/bash", filepath.Join(base, "RUNNER-1", "bin", "runsvc.sh")}, want: "enabled"},
		"other letter case in a shell line":                 {args: []string{"/bin/sh", "-c", "exec '" + filepath.Join(base, "Runner-1") + "/run.sh'"}, want: "enabled"},
		"parent folder as working directory":                {workDir: base, args: []string{"/bin/bash", "runner-1/run.sh"}, want: "enabled"},
		"script through a link":                             {args: []string{"/usr/bin/sudo", "-u", "runner", "/usr/bin/env", "X=1", link + "/bin/runsvc.sh"}, want: "enabled"},
		// A runner script from a folder that is not known.
		"relative script, no folder":      {args: []string{"/bin/bash", "./run.sh"}},
		"shell line with a variable":      {args: []string{"/bin/sh", "-c", "cd $RUNNER_HOME && ./run.sh"}},
		"path after a variable":           {args: []string{"/bin/sh", "-c", "exec \"${RUNNER_HOME}\"/bin/runsvc.sh"}},
		"runner that is not known":        {args: []string{"/bin/bash", stranger + "/runsvc.sh"}},
		"run.sh of one that is not known": {args: []string{stranger + "/run.sh"}},
		"~ in a shell line":               {args: []string{"/bin/sh", "-c", "cd ~/runner-1 && ./run.sh"}},
		"path from ~ in a shell line":     {args: []string{"/bin/sh", "-c", "exec ~/runner-1/bin/runsvc.sh"}},
		"relative path in a shell line":   {args: []string{"/bin/sh", "-c", "cd runner-1 && ./run.sh"}},
		"parent folder, shell line":       {workDir: base, args: []string{"/bin/sh", "-c", "cd runner-1 && exec ./run.sh"}},
		// Not one, or one that can start nothing.
		"its script in upper case":   {args: []string{"/bin/bash", stranger + "/RUNSVC.SH"}, want: upperCase},
		"that runner is known":       {args: []string{"/bin/bash", stranger + "/runsvc.sh"}, local: []Local{known}, want: "disabled"},
		"that job is disabled too":   {args: []string{"/bin/bash", stranger + "/runsvc.sh"}, label: "com.example.off-2", want: "disabled"},
		"run.sh of something else":   {args: []string{tool + "/run.sh"}, want: "disabled"},
		"a script that is not there": {args: []string{"/bin/bash", filepath.Join(base, "gone", "bin", "runsvc.sh")}, want: "disabled"},
		"no runner script":           {args: []string{"/usr/bin/true", "--once"}, want: "disabled"},
	} {
		daemons := t.TempDir()
		if tc.label == "" {
			tc.label = "com.example.on"
		}
		write(daemons, "off.plist", xmlPlist("com.example.off", "", "/bin/bash", root+"/bin/runsvc.sh"))
		write(daemons, "second.plist", xmlPlist(tc.label, tc.workDir, tc.args...))
		search := jobSearch{ext: ".plist", parse: parseLaunchdJob, fold: true, dirs: []jobDir{{daemons, "system"}}}
		s := &ServiceStates{goos: "darwin", jobs: search.read, service: none,
			run: func(context.Context, string, ...string) (string, error) { return list, nil }}
		local := append([]Local{down(root)}, tc.local...)
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want {
			t.Errorf("%s: %q, want %q", name, local[0].ServiceState, tc.want)
		}
	}

	// systemd, the same: a link, a template, a folder that only an instance
	// name or a variable gives.
	for name, tc := range map[string]struct{ file, body, dropIn, want string }{
		"working directory through a link":   {"on.service", "WorkingDirectory=" + link + "\nExecStart=/bin/bash ./run.sh", "", "enabled"},
		"parent folder as working directory": {"on.service", "WorkingDirectory=" + base + "\nExecStart=/bin/bash runner-1/run.sh", "", "enabled"},
		"~ as working directory":             {"on.service", "WorkingDirectory=~\nExecStart=/bin/bash ./run.sh", "", ""},
		"template that names the folder":     {"ci@.service", "ExecStart=" + root + "/run.sh", "", ""},
		"folder from the instance name":      {"ci@.service", "ExecStart=/bin/bash " + base + "/%i/run.sh", "", ""},
		"folder from a variable":             {"on.service", "ExecStart=/bin/bash ${RUNNER_HOME}/run.sh", "", ""},
		"run.sh of something else":           {"on.service", "ExecStart=" + tool + "/run.sh", "", "disabled"},
		"no other unit":                      {"on.service", "ExecStart=/usr/local/bin/start", "", "disabled"},
		"folder only in a drop-in":           {"on.service", "ExecStart=/usr/local/bin/start", "WorkingDirectory=" + root, "enabled"},
		"drop-in of a unit kept elsewhere":   {"far.service", "", "ExecStart=" + root + "/run.sh", "enabled"},
		"drop-in for every unit":             {"service", "", "WorkingDirectory=" + root, ""},
		"runner script in a drop-in":         {"on.service", "ExecStart=/usr/local/bin/start", "ExecStart=/bin/bash ${RUNNER_HOME}/run.sh", ""},
	} {
		etc := t.TempDir()
		write(etc, "off.service", "[Service]\nExecStart=/bin/bash "+root+"/bin/runsvc.sh\n")
		if tc.body != "" {
			write(etc, tc.file, "[Service]\n"+tc.body+"\n")
		}
		if tc.dropIn != "" {
			if err := os.Mkdir(filepath.Join(etc, tc.file+".d"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(etc, tc.file+".d"), "10-more.conf", "[Service]\n"+tc.dropIn+"\n")
			write(filepath.Join(etc, tc.file+".d"), "notes.txt", "[Service]\nWorkingDirectory=/nowhere\n")
		}
		search := jobSearch{ext: ".service", parse: parseSystemdJob, dirs: []jobDir{{etc, "system"}}}
		s := &ServiceStates{goos: "linux", jobs: search.read, service: none,
			units: func([]Local) map[string][]string { return nil },
			run: func(_ context.Context, _ string, args ...string) (string, error) {
				var blocks []string
				for _, u := range args[7:] {
					state := "enabled"
					if u == "off.service" {
						state = "disabled"
					}
					blocks = append(blocks, show(u, state, "inactive"))
				}
				return strings.Join(blocks, "\n"), nil
			}}
		local := []Local{down(root)}
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want {
			t.Errorf("systemd, %s: %q, want %q", name, local[0].ServiceState, tc.want)
		}
	}
}

func TestShellWords(t *testing.T) {
	for text, want := range map[string]string{
		"cd /srv/a_b && ./run.sh":       "cd|/srv/a_b*|./run.sh",
		"exec '/srv/a/run.sh' --once":   "exec|/srv/a/run.sh*|--once",
		"--dir=\"/srv/a\"":              "--dir|/srv/a*",
		"\"$DIR\"/run.sh ${DIR}/run.sh": "DIR|/run.sh|DIR|/run.sh",
		"~/a/run.sh;/srv/b/run.sh":      "/a/run.sh|/srv/b/run.sh",
		"":                              "",
	} {
		var got []string
		shellWords(text, func(word string, whole bool) {
			if whole {
				word += "*"
			}
			got = append(got, word)
		})
		if strings.Join(got, "|") != want {
			t.Errorf("%q: %q, want %q", text, strings.Join(got, "|"), want)
		}
	}
}

// What one file and one search may give is bounded, whatever a file holds.
func TestJobTextIsBounded(t *testing.T) {
	// A binary list can use one string any number of times: 60 kB as 255
	// arguments would be 15 MB from one file that is inside the size limit.
	big := strings.Repeat("a", 60000)
	shared := func(n int) []byte {
		return []byte(binObjects([]string{
			"\xD2\x01\x02\x03\x04", "\x55Label", "\x5F\x10\x10ProgramArguments", "\x51x",
			"\xAF\x10" + string([]byte{byte(n)}) + strings.Repeat("\x05", n), "\x5F\x11\xEA\x60" + big,
		}))
	}
	if len(shared(255)) > maxJobFile {
		t.Fatal("the file is over the size limit anyway")
	}
	if job, err := parseLaunchdJob(shared(1)); err != nil || len(job.texts) != 1 || len(job.texts[0]) != len(big) {
		t.Fatalf("used once: %d texts, %v", len(job.texts), err)
	}
	for _, n := range []int{2, 255} {
		if job, err := parseLaunchdJob(shared(n)); err == nil {
			t.Fatalf("used %d times: %d bytes were read", n, job.size())
		}
	}

	// 512 keys that are all one 60 kB string: 30 MB for a moment.
	keys := []byte(binObjects([]string{"\xDF\x11\x02\x00" + strings.Repeat("\x01", 512) + strings.Repeat("\x02", 512), "\x5F\x11\xEA\x60" + big, "\x51x"}))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := plistBinary(keys)
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; err == nil || used > 1<<20 {
		t.Fatalf("one string as every key: %d bytes allocated, %v", used, err)
	}

	// A shell line full of paths.
	job := folderJob{texts: []string{strings.Repeat("/a ", maxJobPaths+1)}}
	if err := job.finish(false); err == nil {
		t.Fatalf("%d paths from one job", len(job.paths))
	}

	// Many files, each inside its own limit.
	daemons := t.TempDir()
	search := jobSearch{ext: ".plist", parse: parseLaunchdJob, dirs: []jobDir{{daemons, "system"}}}
	writeJob := func(n int) {
		t.Helper()
		// Keep every label the same length so each job keeps the same bytes.
		label := "com.example." + strconv.Itoa(100+n)
		name := filepath.Join(daemons, label+".plist")
		if err := os.WriteFile(name, []byte(xmlPlist(label, "", big)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	readAll := func(count int) []folderJob {
		t.Helper()
		jobs, err := search.read(t.Context())
		if err != nil || len(jobs) != count {
			t.Fatalf("%d files: %d jobs, %v", count, len(jobs), err)
		}
		return jobs
	}

	writeJob(0)
	fits := maxJobsKept / readAll(1)[0].size()
	if fits < 60 || fits >= 72 {
		t.Fatalf("the job limit fits %d files, want at least 60 and fewer than 72", fits)
	}
	for count := 2; count <= 72; count++ {
		writeJob(count - 1)
		switch {
		case count == 60 || count == fits:
			readAll(count)
		case count == fits+1 || count == 72:
			jobs, err := search.read(t.Context())
			if !errors.Is(err, errJobLimit) || len(jobs) != 0 {
				t.Fatalf("%d files: got %d jobs and %v, want only the job limit error", count, len(jobs), err)
			}
		}
	}
}

// Every bounds check of the binary reader, one list each: refused, no crash.
func TestPlistBinaryGuards(t *testing.T) {
	good := binObjects([]string{"\xD1\x01\x02", "\x55Label", "\x51x"})
	if got, err := plistBinary([]byte(good)); err != nil || len(got["Label"]) != 1 || got["Label"][0] != "x" {
		t.Fatalf("%v %v", got, err)
	}
	trailer := func(change func(tr []byte)) string {
		b := []byte(good)
		change(b[len(b)-32:])
		return string(b)
	}
	offset := func(v byte) string { // of object 0, in the table
		b := []byte(good)
		at := binary.BigEndian.Uint64(b[len(b)-8:])
		b[at], b[at+1] = 0, v
		return string(b)
	}
	put, ff := binary.BigEndian.PutUint64, strings.Repeat("\xFF", 8)
	label, args := "\x55Label", "\x5F\x10\x10ProgramArguments"
	for name, data := range map[string]string{
		"no trailer":                        good[:39],
		"offset size 0":                     trailer(func(tr []byte) { tr[6] = 0 }),
		"offset size 9":                     trailer(func(tr []byte) { tr[6] = 9 }),
		"reference size 0":                  trailer(func(tr []byte) { tr[7] = 0 }),
		"reference size 9":                  trailer(func(tr []byte) { tr[7] = 9 }),
		"more objects than the table holds": trailer(func(tr []byte) { put(tr[8:], 4) }),
		"a number of objects past any file": trailer(func(tr []byte) { put(tr[8:], 1<<62) }),
		"top object outside":                trailer(func(tr []byte) { put(tr[16:], 3) }),
		"table after the end":               trailer(func(tr []byte) { put(tr[24:], uint64(len(good))) }),
		"table at the start":                trailer(func(tr []byte) { put(tr[24:], 0) }),
		"object in the header":              offset(7),
		"object in the table":               offset(byte(len(good) - 32 - 6)),
		"dictionary count of 8 bytes":       binObjects([]string{"\xDF\x13" + ff, label, "\x51x"}),
		"dictionary longer than the file":   binObjects([]string{"\xDF\x11\x01\xF4", label, "\x51x"}),
		"more keys than are read":           binObjects([]string{"\xDF\x11\x02\x01" + strings.Repeat("\x01", 1026), label, "\x51x"}),
		"count that is no number":           binObjects([]string{"\xDF\x20\x01\x01\x02", label, "\x51x"}),
		"count 16 bytes wide":               binObjects([]string{"\xDF\x14" + ff + ff, label, "\x51x"}),
		"count cut off":                     binList([]string{label, "\x51x", "\xDF\x13\xFF"}, 2),
		"string longer than the file":       binObjects([]string{"\xD1\x01\x02", label, "\x5F\x11\xFF\xFF" + "x"}),
		"wide string longer than the file":  binObjects([]string{"\xD1\x01\x02", label, "\x6F\x11\x7F\xFF" + "x"}),
		"string count of 8 bytes":           binObjects([]string{"\xD1\x01\x02", label, "\x5F\x13" + ff}),
		"array count of 8 bytes":            binObjects([]string{"\xD1\x01\x02", args, "\xAF\x13" + ff}),
		"array longer than the file":        binObjects([]string{"\xD1\x01\x02", args, "\xAF\x10\xC8"}),
		"more arguments than are read":      binObjects([]string{"\xD1\x01\x02", args, "\xAF\x11\x01\x01" + strings.Repeat("\x01", 257)}),
		"argument that is no string":        binObjects([]string{"\xD1\x01\x02", args, "\xA1\x00"}),
		"value outside":                     binObjects([]string{"\xD1\x01\x07", label}),
		"key outside":                       binObjects([]string{"\xD1\x07\x01", label}),
		"key that is no string":             binObjects([]string{"\xD1\x01\x02", "\x09", "\x51x"}),
		"label twice":                       binObjects([]string{"\xD2\x01\x01\x02\x02", label, "\x51x"}),
		"top object is no dictionary":       binObjects([]string{"\xA1\x01", label}),
	} {
		if got, err := plistBinary([]byte(data)); err == nil {
			t.Errorf("%s: read as %v", name, got)
		}
	}
}

// A service of the usual name that reads disabled is not the last word: the
// folder's other jobs are asked too, and a stray starter counts.
func TestOtherJobsBesideTheUsualService(t *testing.T) {
	const usual = "actions.runner.acme-web.build-1"
	list := "disabled services = {\n\t\"" + usual + "\" => disabled\n\t\"com.example.off\" => disabled\n\t\"com.example.on\" => enabled\n}\n"
	job := func(label string, args ...string) folderJob { return plistJob(t, label, "", args...) }
	own := job(usual, jobRoot+"/runsvc.sh")
	agents := job("com.example.off", jobRoot+"/run.sh")
	agents.name, agents.domain = "", ""
	for name, tc := range map[string]struct {
		jobs []folderJob
		err  error
		want string
	}{
		"no other job":            {jobs: []folderJob{own}, want: "disabled"},
		"its plist not seen":      {want: "disabled"},
		"one by hand, enabled":    {jobs: []folderJob{own, job("com.example.on", "/bin/bash", jobRoot+"/bin/runsvc.sh")}, want: "enabled"},
		"one by hand, no entry":   {jobs: []folderJob{own, job("com.example.new", "/bin/bash", jobRoot+"/bin/runsvc.sh")}, want: "enabled"},
		"one by hand, disabled":   {jobs: []folderJob{own, job("com.example.off", "/bin/bash", jobRoot+"/bin/runsvc.sh")}, want: "disabled"},
		"one that can't be asked": {jobs: []folderJob{own, agents}},
		"a stray starter":         {jobs: []folderJob{own, job("com.example.on", "/bin/sh", "-c", "cd ~/runner && ./run.sh")}},
		// The search could not be made: as before it, .service is asked alone.
		"service files not read": {jobs: []folderJob{own}, err: os.ErrPermission, want: "disabled"},
	} {
		s := &ServiceStates{goos: "darwin",
			service: func(string) (string, int, bool) { return "/Library/LaunchDaemons/" + usual + ".plist", 501, true },
			jobs:    func(context.Context) ([]folderJob, error) { return tc.jobs, tc.err },
			run:     func(context.Context, string, ...string) (string, error) { return list, nil }}
		local := []Local{down(jobRoot)}
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want {
			t.Errorf("%s: %q, want %q", name, local[0].ServiceState, tc.want)
		}
	}
}

// One service file can't be read: the search is incomplete. The files that
// were read still count beside the plist of .service, and only against
// disabled; alone they never say a runner is disabled.
func TestIncompleteSearchBesideTheUsualService(t *testing.T) {
	const usual = "actions.runner.acme-web.build-1"
	list := "disabled services = {\n\t\"" + usual + "\" => disabled\n\t\"com.example.off\" => disabled\n\t\"com.example.on\" => enabled\n}\n"
	for name, tc := range map[string]struct {
		label   string // of the job written by hand
		args    []string
		service bool // .service names the usual plist
		want    string
	}{
		"an enabled job of the folder": {"com.example.on", []string{"/bin/bash", jobRoot + "/bin/runsvc.sh"}, true, "enabled"},
		"an enabled stray starter":     {"com.example.on", []string{"/bin/sh", "-c", "cd ~/runner && ./run.sh"}, true, ""},
		"a disabled job of the folder": {"com.example.off", []string{"/bin/bash", jobRoot + "/bin/runsvc.sh"}, true, "disabled"},
		"that one without .service":    {"com.example.off", []string{"/bin/bash", jobRoot + "/bin/runsvc.sh"}, false, ""},
	} {
		daemons := t.TempDir()
		for file, body := range map[string]string{
			usual + ".plist":           xmlPlist(usual, jobRoot, jobRoot+"/runsvc.sh"),
			"by-hand.plist":            xmlPlist(tc.label, "", tc.args...),
			"com.example.locked.plist": "<plist>", // mode 0; not understood where root reads it anyway
		} {
			mode := os.FileMode(0o644)
			if body == "<plist>" {
				mode = 0
			}
			if err := os.WriteFile(filepath.Join(daemons, file), []byte(body), mode); err != nil {
				t.Fatal(err)
			}
		}
		search := jobSearch{ext: ".plist", parse: parseLaunchdJob, fold: true, dirs: []jobDir{{daemons, "system"}}}
		s := &ServiceStates{goos: "darwin", jobs: search.read,
			service: func(string) (string, int, bool) { return "/Library/LaunchDaemons/" + usual + ".plist", 501, tc.service },
			run:     func(context.Context, string, ...string) (string, error) { return list, nil }}
		local := []Local{down(jobRoot)}
		s.Fill(t.Context(), time.Now(), local)
		if local[0].ServiceState != tc.want {
			t.Errorf("%s: %q, want %q", name, local[0].ServiceState, tc.want)
		}
	}
}
