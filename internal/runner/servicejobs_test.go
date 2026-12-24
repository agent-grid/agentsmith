//go:build !windows

package runner

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	out = binary.BigEndian.AppendUint64(out, 0)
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
	named = true
	step(93*time.Second, down(jobRoot), "disabled", 3)
}

func TestServiceStateByFolderSystemd(t *testing.T) {
	unit := func(name, body string) folderJob {
		job, err := parseSystemdJob([]byte("[Unit]\nDescription=x\n[Service]\n" + body + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		job.name, job.domain = name, "system"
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
		"program":              {jobs: []folderJob{mine}, want: "disabled", asked: off},
		"program, no bin":      {jobs: []folderJob{unit(off, "ExecStart=-"+jobRoot+"/runsvc.sh")}, want: "disabled", asked: off},
		"continued line":       {jobs: []folderJob{unit(off, "ExecStart=/bin/bash \\\n  \""+jobRoot+"/run.sh\"")}, want: "disabled", asked: off},
		"working directory":    {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"\nExecStart=/usr/local/bin/start")}, want: "disabled", asked: off},
		"enabled":              {jobs: []folderJob{unit("on.service", "ExecStart="+jobRoot+"/run.sh")}, want: "enabled", asked: "on.service"},
		"longer name":          {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"0\nExecStart="+jobRoot+"0/run.sh")}},
		"two, both disabled":   {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh")}, want: "disabled", asked: off + " off-2.service"},
		"three, one enabled":   {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh"), unit("on.service", "WorkingDirectory="+jobRoot)}, want: "enabled", asked: off + " off-2.service on.service"},
		"two, and .service":    {jobs: []folderJob{mine, unit("off-2.service", "ExecStart="+jobRoot+"/run.sh")}, service: svc, want: "enabled", asked: off + " off-2.service " + svc},
		"two, one a user unit": {jobs: []folderJob{mine, user}, service: svc},
		"too many":             {jobs: tooMany, service: svc},
		"names another runner": {jobs: []folderJob{unit(off, "WorkingDirectory="+jobRoot+"\nExecStart=/home/runner/runner-2/run.sh")}, local: []Local{up2}, service: svc},
		".service of another":  {jobs: []folderJob{unit(offSvc, "ExecStart=/home/runner/runner-2/run.sh")}, local: []Local{up2}, service: offSvc},
		".service, no file":    {service: offSvc, want: "disabled", asked: offSvc},
		"user unit":            {jobs: []folderJob{user}},
		"other section":        {jobs: []folderJob{unit(off, "[X]\nExecStart="+jobRoot+"/run.sh")}},
		"own unit comes first": {jobs: []folderJob{mine}, units: []string{svc}, want: "enabled", asked: svc},
		".service adds only":   {jobs: []folderJob{mine}, service: svc, want: "enabled", asked: off + " " + svc},
		".service alone":       {service: svc, want: "enabled", asked: svc},
		"odd name":             {jobs: []folderJob{unit("--root=x.service", "ExecStart="+jobRoot+"/run.sh")}},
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
	if found, ok := jobsOfFolder(jobs[:2], []Local{{Root: root}}, 0); !ok || len(found) != 2 || found[0].name != "com.example.a" {
		t.Fatalf("%+v %v", found, ok)
	}

	// Any file that is not read makes the whole answer not known.
	for name, spoil := range map[string]func() string{
		"link":      func() string { p := filepath.Join(daemons, "x.plist"); _ = os.Symlink("/srv/x.plist", p); return p },
		"too large": func() string { return put(daemons, "x.plist", strings.Repeat(" ", maxJobFile+1), 0o600) },
		"broken":    func() string { return put(daemons, "x.plist", "<plist>", 0o600) },
		"no access": func() string { // root can read it, so there it is broken too
			body := xmlPlist("com.example.x", "", "/bin/true")
			if os.Geteuid() == 0 {
				body = ""
			}
			return put(daemons, "x.plist", body, 0)
		},
	} {
		path := spoil()
		if jobs, err := s.read(t.Context()); err == nil || jobs != nil {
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
	job.resolve()
	if found, ok := jobsOfFolder([]folderJob{job}, []Local{{Root: root}}, 0); !ok || len(found) != 1 {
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
	search := jobSearch{ext: ".plist", parse: parseLaunchdJob, dirs: []jobDir{{daemons, "system"}}}
	s := &ServiceStates{goos: "darwin", jobs: search.read,
		service: func(string) (string, int, bool) { return "", 0, false },
		run:     func(context.Context, string, ...string) (string, error) { return list, nil }}
	fill := func() string {
		local := []Local{down(root("1")), down(root("2")), down(root("3")), down(root("4"))}
		s.Fill(t.Context(), time.Now(), local)
		return local[0].ServiceState + "," + local[1].ServiceState + "," + local[2].ServiceState + "," + local[3].ServiceState
	}
	if got := fill(); got != "disabled,enabled,enabled," {
		t.Fatalf("%q", got)
	}
	// A real plist that can't be read could be one more job of any folder.
	write("com.example.locked.plist", "<plist>", 0o644)
	s.jobList = nil
	if got := fill(); got != ",,," {
		t.Fatalf("with a file that is not read: %q", got)
	}
}
