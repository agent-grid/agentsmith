//go:build unix

package pause

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"path"
	"slices"
	"strings"
	"testing"
)

// site is a fake with files, units and sockets, for the audit and for install.
type site struct {
	*fake
	files    map[string]file
	broken   map[string]error // what can't be read
	sysUnits []sysUnit
	sockets  []string
	program  string // of the agent
	home     string // its folder
	self     string // the program that install copies
	deaf     bool   // sudo does not read the folder with the rule
	later    string // a service with a drop-in that takes the start condition back
	mine     bool   // install or uninstall holds the lock
}

type file struct {
	node
	text string // of a link: where it leads
}

const (
	appID    = 500 // the uid of an account that has nothing to do with runners
	agentID  = 998
	dockerID = 999 // the gid of docker
	compiled = "\x7fELF"
)

// newSite is a machine in good order, with the pause installed. Nothing on it
// is a finding, though some of it looks like one at first sight.
func newSite(t *testing.T) *site {
	s := &site{fake: newFake(t), files: map[string]file{}, broken: map[string]error{},
		program: "/usr/local/bin/agentsmith", home: "/var/lib/agentsmith-agent/.agentsmith", self: "\x7fELF, version 1"}
	s.locked = true // the audit needs no lock; install and uninstall take that of site
	s.accounts["runner"] = account{UID: runnerID, GIDs: []int{runnerID}, Groups: []string{"runner", "ci-cache"}}
	s.accounts["agentsmith"] = account{UID: agentID, GIDs: []int{agentID}, Groups: []string{"agentsmith"}}
	s.dir("/", 0o755, 0)
	s.link("/bin", "usr/bin")
	s.link("/var/run", "/run")
	s.dir("/tmp", 0o777|fs.ModeSticky, 0)
	s.dir("/var/crash", 0o777|fs.ModeSticky, 0)
	s.dir("/root", 0o700, 0)
	s.put("/root/keep", 0o666, runnerID, "they can't get there")
	s.dir("/proc/1", 0o555, runnerID)
	s.put("/proc/1/exe", 0o755|fs.ModeSetuid, 0, compiled)
	s.put("/proc/sys/fs/protected_symlinks", 0o644, 0, "1\n")
	s.put("/proc/sys/fs/protected_hardlinks", 0o644, 0, "1\n")
	s.put("/dev/null", 0o666|fs.ModeDevice|fs.ModeCharDevice, 0, "")
	s.put("/dev/sda", 0o660|fs.ModeDevice, 0, "")

	for _, name := range []string{"/usr/bin/tool", "/usr/bin/test", "/usr/bin/python3", "/usr/sbin/cron", "/usr/lib/systemd/systemd-x", s.program} {
		s.put(name, 0o755, 0, compiled)
	}
	s.put("/sys/fs/cgroup/system.slice/cgroup.kill", 0o200, 0, "")
	s.put("/usr/bin/su", 0o755|fs.ModeSetuid, 0, compiled)
	s.dir("/var/lib/agentsmith-agent", 0o755, agentID)
	s.dir(s.home, 0o700, agentID)
	s.put(s.home+"/agent.json", 0o600, agentID, "")

	// What a runner's account has of its own.
	s.dir("/home/runner", 0o750, runnerID)
	s.put("/home/runner/runsvc.sh", 0o755, runnerID, "#!/bin/bash\nchown runner /home/runner\n")
	s.put("/home/runner/own-setuid", 0o755|fs.ModeSetuid|fs.ModeSetgid, runnerID, compiled)
	s.files["/home/runner/layer/su"] = file{node{Mode: 0o755 | fs.ModeSetuid | fs.ModeSetgid, UID: 165536, GID: 165578}, compiled}
	s.dir("/home/runner/layer", 0o755, runnerID)
	s.dir("/opt/app", 0o755, appID)
	s.put("/opt/app/run.sh", 0o755, appID, "#!/bin/sh\n/home/runner/tool\n")

	// What root goes by.
	s.put("/etc/passwd", 0o644, 0, "root:x:0:0::/root:/bin/sh\nrunner:x:1001:1001::/home/runner:/bin/sh\n")
	s.put("/etc/fstab", 0o644, 0, "/dev/sda1 /home/runner ext4 defaults 0 2\n")
	s.put("/etc/x.conf", 0o644, 0, "")
	s.put("/etc/a.sh", 0o644, 0, "install -o runner x /home/runner-old\n") // nobody runs it
	s.put("/etc/app.conf", 0o644, 0, "# see /home/runner\nlog = /tmp/app\nurl = https://example.com/home/runner\nnull = /dev/null\n")
	s.put("/etc/crontab", 0o644, 0, "PATH=/usr/sbin:/usr/bin\n17 * * * * root cd / && run-parts /etc/cron.hourly\n")
	s.put("/etc/cron.d/app", 0o644, 0, "@daily app /opt/app/run.sh\n*/5 * * * * root /usr/local/sbin/backup --quick\n")
	s.put("/etc/cron.daily/logs", 0o755, 0, "#!/bin/sh\n# not for runner\n#!/home/runner/sh\nchown app /var/log/app\nchmod 1777 /tmp/x\n/usr/bin/tool /tmp/x\n")
	s.put("/usr/local/sbin/backup", 0o755, 0, "#!/bin/sh\n. /etc/app.conf\nls /home/runner-old /home\n")
	s.put("/usr/local/sbin/local-work", 0o755, 0, "#!/bin/sh\necho clear $2\n")
	s.put("/var/spool/cron/crontabs/root", 0o600, 0, "0 4 * * * /usr/bin/python3 -u /usr/local/sbin/backup\n")
	s.put("/var/spool/cron/crontabs/app", 0o600, appID, "0 4 * * * /opt/app/run.sh\n")
	s.dir("/var/spool/cron/crontabs", 0o730|fs.ModeSticky, 0)
	s.put("/usr/share/polkit-1/rules.d/50-default.rules", 0o644, 0,
		`polkit.addRule(function(action, subject) { if (subject.isInGroup("sudo")) return polkit.Result.YES; });`)
	s.dir("/usr/share/polkit-1/rules.d", 0o700, appID)
	s.put("/var/lib/polkit-1/localauthority/10-vendor.d/a.pkla", 0o644, 0, "[x]\nIdentity=unix-user:app\nResultAny=yes\n")

	s.put("/etc/systemd/system/multi-user.target", 0o644, 0, "[Unit]\n")
	s.put("/usr/lib/systemd/system/cron.service", 0o644, 0, "[Service]\nExecStart=/usr/sbin/cron -f\n")
	s.put("/etc/default/cron", 0o644, 0, "TZ=UTC\n")
	s.put("/etc/systemd/system/app.service", 0o644, 0, "[Service]\nUser=app\nExecStart=/opt/app/run.sh /home/runner\n")
	s.put("/run/systemd/generator/home.mount", 0o644, 0, "[Mount]\nWhere=/home/runner\n")
	s.sysUnits = []sysUnit{
		{Name: "multi-user.target", Files: []string{"/etc/systemd/system/multi-user.target"}, Starts: []string{"cron.service", serviceA, serviceB}},
		{Name: "cron.service", Files: []string{"/usr/lib/systemd/system/cron.service", "/etc/default/cron"}, Commands: [][]string{{"/usr/sbin/cron", "-f"}}},
		{Name: "app.service", User: "app", Files: []string{"/etc/systemd/system/app.service"}},
		{Name: "home.mount", Files: []string{"/run/systemd/generator/home.mount"}, Commands: [][]string{{"/usr/bin/tool", "/home/runner"}}},
		{Name: "rescue.service", Files: []string{"/opt/app/rescue.service"}, Commands: [][]string{{"/opt/app/run.sh"}}, User: "runner",
			Starts: []string{serviceA}, Stops: []string{"shutdown.target", "cron.service"}, Unused: true},
	}
	for _, service := range []string{serviceA, serviceB} {
		name := "/etc/systemd/system/" + service
		s.put(name, 0o644, 0, "[Service]\nUser=runner\nEnvironment=OLD_X=1\n# Environment=LD_PRELOAD=x\nExecStart=/home/runner/runsvc.sh\n")
		s.put(dropInFile(service), 0o644, 0, dropIn)
		s.sysUnits = append(s.sysUnits, sysUnit{Name: service, User: "runner", Files: []string{dropInFile(service), name}, Restart: "always",
			KillMode: "process", Stop: 300e6, Watchdog: 0, RunLimit: math.MaxUint64, Stops: []string{"shutdown.target"}})
	}

	s.put("/run/docker.sock", 0o660|fs.ModeSocket, 0, "")
	s.files["/run/docker.sock"] = file{node{Mode: 0o660 | fs.ModeSocket, GID: dockerID}, ""}
	s.put("/run/systemd/private", 0o700|fs.ModeSocket, 0, "")
	s.put("/run/systemd/notify", 0o777|fs.ModeSocket, 0, "")
	s.put("/run/user/1001/docker.sock", 0o660|fs.ModeSocket, runnerID, "")
	s.dir("/run/user/1001", 0o700, runnerID)
	s.sockets = []string{"/var/run/docker.sock", "/run/systemd/private", "/run/systemd/notify", "/run/user/1001/docker.sock"}

	s.dir("/var/lib/waagent", 0o700, 0)
	s.put("/etc/firewall.conf", 0o644, 0, "keep them out\n")
	s.file.Reviewed = []reviewed{{Path: "/etc/firewall.conf", SHA256: s.sum("/etc/firewall.conf"), Metadata: true}}

	text, err := json.MarshalIndent(s.file, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	s.put(ownerPath, 0o644, 0, string(text))
	s.put(Path, 0o755, 0, s.self)
	s.put(rulePath, 0o440, 0, ruleFile("agentsmith", s.sum(Path)))
	s.dir(stateDir, 0o700, 0)
	return s
}

// put makes a file, with the folders above it that are not there yet.
func (s *site) put(name string, mode fs.FileMode, uid int, text string) {
	s.files[name] = file{node{Mode: mode, UID: uid, GID: uid}, text}
	for dir := path.Dir(name); dir != "/"; dir = path.Dir(dir) {
		if _, ok := s.files[dir]; !ok {
			s.dir(dir, 0o755, 0)
		}
	}
}

func (s *site) dir(name string, mode fs.FileMode, uid int) { s.put(name, mode|fs.ModeDir, uid, "") }
func (s *site) link(name, to string)                       { s.put(name, 0o777|fs.ModeSymlink, 0, to) }

// edit changes who may do what with a file that is there.
func (s *site) edit(name string, change func(*file)) {
	s.t.Helper()
	f, ok := s.files[name]
	if !ok {
		s.t.Fatalf("no %s", name)
	}
	change(&f)
	s.files[name] = f
}

func (s *site) own(name string, uid int) { s.edit(name, func(f *file) { f.UID, f.GID = uid, uid }) }
func (s *site) mode(name string, mode fs.FileMode) {
	s.edit(name, func(f *file) { f.Mode = f.Mode.Type() | mode })
}
func (s *site) add(name, text string) { s.edit(name, func(f *file) { f.text += text }) }

func (s *site) sum(name string) string {
	sum := sha256.Sum256([]byte(s.files[name].text))
	return hex.EncodeToString(sum[:])
}

// review has the owner answer for a file as it is now.
func (s *site) review(name string) {
	s.file.Reviewed = append(s.file.Reviewed, reviewed{Path: name, SHA256: s.sum(name)})
}

func (s *site) unit(name string, change func(*sysUnit)) {
	s.t.Helper()
	i := slices.IndexFunc(s.sysUnits, func(u sysUnit) bool { return u.Name == name })
	if i < 0 {
		s.t.Fatalf("no unit %s", name)
	}
	change(&s.sysUnits[i])
}

// The machine as the audit reads it.

func (s *site) Lstat(name string) (node, error) {
	f, ok := s.files[name]
	if !ok {
		return node{}, fs.ErrNotExist
	}
	return f.node, s.broken["lstat "+name]
}

func (s *site) Readlink(name string) (string, error) { return s.files[name].text, nil }

func (s *site) List(dir string) ([]string, error) {
	var names []string
	for name := range s.files {
		if name != "/" && path.Dir(name) == dir {
			names = append(names, path.Base(name))
		}
	}
	slices.Sort(names)
	return names, s.broken["list "+dir]
}

func (s *site) Text(name string) ([]byte, error) {
	f, ok := s.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if !f.Mode.IsRegular() {
		return nil, errors.New("not a plain file")
	}
	if strings.HasPrefix(f.text, compiled) {
		return nil, nil
	}
	return []byte(f.text), s.broken["text "+name]
}

// Account goes by the rule that install writes, as sudo does.
func (s *site) Account(name string, gids []int) (account, error) {
	a, err := s.fake.Account(name, gids)
	for _, line := range strings.Split(s.files[rulePath].text, "\n") {
		if rule, ok := strings.CutPrefix(line, name+" ALL="); ok && !s.deaf {
			a.Sudo, a.Rules = true, append(slices.Clone(a.Rules), rule)
		}
	}
	return a, err
}

func (s *site) GateSum(name string) (string, error) {
	f, ok := s.files[name]
	if !ok || foreign(f.node) {
		return "", errors.New("missing or not root's alone")
	}
	return s.sum(name), s.broken["text "+name]
}

func (s *site) Systemd() ([]sysUnit, error) { return s.sysUnits, s.broken["systemd"] }
func (s *site) Sockets() ([]string, error)  { return s.sockets, s.broken["sockets"] }
func (s *site) Agent(string) (string, string, error) {
	return s.program, s.home, s.broken["agent"]
}

// Every case plants one fault in the machine that is in order. The audit must
// find it, by its code and the thing it is about, and nothing else.
func TestAudit(t *testing.T) {
	root := func(argv ...string) func(*site) {
		return func(s *site) {
			s.sysUnits = append(s.sysUnits, sysUnit{Name: "x.service", Commands: [][]string{argv}})
		}
	}
	for name, c := range map[string]struct {
		plant func(*site)
		want  []string // code and thing, in the order of the alphabet
	}{
		"nothing": {func(*site) {}, nil},

		// systemd and the kernel.
		"a systemd that shows too little":    {func(s *site) { s.systemd = 248 }, []string{"systemd_version systemd"}},
		"a systemd that starts them no more": {func(s *site) { s.systemd = 256 }, []string{"systemd_version systemd"}},
		"nobody knows which systemd":         {func(s *site) { s.fail["Version"] = errors.New("no") }, []string{"systemd_version systemd"}},
		"a kernel that can't end them":       {func(s *site) { delete(s.files, "/sys/fs/cgroup/system.slice/cgroup.kill") }, []string{"kernel cgroup.kill"}},
		"no program for the start condition": {func(s *site) { delete(s.files, "/usr/bin/test") }, []string{"start_condition /usr/bin/test"}},

		// The accounts.
		"a sudo rule that is left": {func(s *site) {
			s.accounts["runner"] = account{UID: runnerID, GIDs: []int{runnerID}, Groups: []string{"runner"}, Sudo: true}
		}, []string{"account_sudo runner"}},
		"a group that amounts to root": {func(s *site) {
			s.accounts["runner"] = account{UID: runnerID, GIDs: []int{runnerID}, Groups: []string{"runner", "docker"}}
		}, []string{"account_group runner"}},
		"such a group from the unit": {func(s *site) {
			main := s.procs[s.units[serviceB].Main]
			main.Groups = append(main.Groups, dockerID)
			s.procs[main.PID] = main
		}, []string{"account_group runner"}},
		"the agent's account": {func(s *site) {
			s.file.AgentUser = "runner"
		}, []string{"account_agent runner"}},
		"root": {func(s *site) {
			s.accounts["root"] = account{}
			for _, name := range []string{serviceA, serviceB} {
				u := s.units[name]
				u.User = "root"
				s.units[name] = u
			}
		}, []string{"account_root root"}},
		"the agent may do more with sudo": {func(s *site) {
			a := s.accounts["agentsmith"]
			a.Sudo, a.Rules = true, []string{"(ALL : ALL) ALL"}
			s.accounts["agentsmith"] = a
		}, []string{"account_sudo agentsmith"}},
		"the agent may give the command arguments": {func(s *site) {
			s.edit(rulePath, func(f *file) { f.text = strings.Replace(f.text, ` ""`, "", 1) })
		}, []string{"account_sudo agentsmith"}},
		"the agent may run any command of that name": {func(s *site) {
			s.edit(rulePath, func(f *file) { f.text = strings.Replace(f.text, "sha256:"+s.sum(Path)+" ", "", 1) })
		}, []string{"account_sudo agentsmith"}},
		"the agent may run it as somebody else": {func(s *site) {
			s.edit(rulePath, func(f *file) { f.text = strings.Replace(f.text, "(root)", "(app)", 1) })
		}, []string{"account_sudo agentsmith"}},
		"the agent may run something before it": {func(s *site) {
			s.edit(rulePath, func(f *file) { f.text = strings.Replace(f.text, "(root)", "(app) /usr/bin/tool, (root)", 1) })
		}, []string{"account_sudo agentsmith"}},
		"the agent may do nothing yet": {func(s *site) { delete(s.files, rulePath) }, nil},
		"a group of the agent's that amounts to root": {func(s *site) {
			a := s.accounts["agentsmith"]
			a.Groups = append(a.Groups, "docker")
			s.accounts["agentsmith"] = a
		}, []string{"account_group agentsmith"}},
		"no account": {func(s *site) {
			u := s.units[serviceB]
			u.User = ""
			s.units[serviceB] = u
		}, []string{"account_root " + serviceB}},
		"an account that can't be read": {func(s *site) {
			delete(s.accounts, "runner")
		}, []string{"unknown runner"}},
		"the agent's account can't be read": {func(s *site) {
			delete(s.accounts, "agentsmith")
		}, []string{"unknown agentsmith"}},
		"processes that can't be read": {func(s *site) {
			s.fail["Procs"] = errors.New("no")
		}, []string{"unknown services and processes"}},
		"a login": {func(s *site) {
			s.procs[7] = proc{PID: 7, Parent: 1, UIDs: []int{runnerID}, Exe: "/usr/bin/bash", Cgroup: "/user.slice"}
		}, []string{"account_active processes"}},
		"a runner that is not listed": {func(s *site) {
			s.units["actions.runner.acme-web.build-3.service"] = unit{Active: "inactive"}
		}, []string{"runner_unknown runners"}},
		"a job runs": {func(s *site) { s.spawn(serviceA, "Runner.Worker") }, nil},
		"lingering": {func(s *site) {
			s.put("/var/lib/systemd/linger/runner", 0o644, 0, "")
		}, []string{"other_start /var/lib/systemd/linger/runner"}},

		// Root's folders.
		"a folder of root's that everybody can write to": {func(s *site) {
			s.mode("/usr/local/bin", 0o777)
		}, []string{"writable /usr/local/bin"}},
		"a file of root's that they own": {func(s *site) {
			s.own("/etc/x.conf", runnerID)
		}, []string{"writable /etc/x.conf"}},
		"one that their group can write to": {func(s *site) {
			s.edit("/etc/x.conf", func(f *file) { f.Mode, f.GID = 0o664, runnerID })
		}, []string{"writable /etc/x.conf"}},
		"one that another group can write to": {func(s *site) {
			s.edit("/etc/x.conf", func(f *file) { f.Mode, f.GID = 0o664, appID })
		}, nil},
		"an ACL": {func(s *site) {
			s.edit("/etc/x.conf", func(f *file) { f.Mode, f.ACL = 0o664, true })
		}, []string{"writable /etc/x.conf"}},
		"an ACL that allows no change": {func(s *site) {
			s.edit("/etc/x.conf", func(f *file) { f.Mode, f.ACL = 0o644, true })
		}, nil},
		"a disk": {func(s *site) { s.mode("/dev/sda", 0o666) }, []string{"writable /dev/sda"}},
		"a link into their folder": {func(s *site) {
			s.link("/usr/local/bin/node", "/home/runner/node/bin/node")
		}, []string{"writable /usr/local/bin/node"}},
		"a link of root's elsewhere": {func(s *site) { s.link("/usr/local/bin/node", "/opt/node") }, nil},
		"many files of theirs in one folder": {func(s *site) {
			s.dir("/usr/local/share/x", 0o755, runnerID)
			s.put("/usr/local/share/x/a", 0o644, runnerID, "")
			s.put("/usr/local/share/x/b", 0o644, runnerID, "")
		}, []string{"writable /usr/local/share/x"}},
		"links are not kept from the wrong": {func(s *site) {
			s.put("/proc/sys/fs/protected_symlinks", 0o644, 0, "0\n")
		}, []string{"writable /proc/sys/fs/protected_symlinks"}},
		"nor hard ones": {func(s *site) {
			delete(s.files, "/proc/sys/fs/protected_hardlinks")
		}, []string{"writable /proc/sys/fs/protected_hardlinks"}},

		// Programs that give more rights.
		"setuid": {func(s *site) {
			s.put("/home/runner/bin/x", 0o755|fs.ModeSetuid, 0, compiled)
		}, []string{"setuid /home/runner/bin/x"}},
		"setgid": {func(s *site) {
			s.files["/home/runner/x"] = file{node{Mode: 0o755 | fs.ModeSetgid, UID: runnerID, GID: dockerID}, compiled}
		}, []string{"setuid /home/runner/x"}},
		"capabilities": {func(s *site) {
			s.files["/home/runner/x"] = file{node{Mode: 0o755, UID: runnerID, GID: runnerID, Caps: true}, compiled}
		}, []string{"setuid /home/runner/x"}},
		"setuid where everybody can write": {func(s *site) {
			s.put("/tmp/y", 0o755|fs.ModeSetuid, 0, compiled)
		}, []string{"setuid /tmp/y"}},
		"setuid of root's in a folder of root's in theirs": {func(s *site) {
			s.dir("/home/runner/a", 0o755, 0)
			s.put("/home/runner/a/x", 0o755|fs.ModeSetuid, 0, compiled)
		}, []string{"setuid /home/runner/a/x"}},

		// What systemd starts.
		"a program that they own": {func(s *site) {
			s.put("/opt/x", 0o755, runnerID, compiled)
			root("/opt/x")(s)
		}, []string{"not_roots /opt/x"}},
		"a program that somebody else owns": {func(s *site) {
			root("/opt/app/run.sh")(s)
		}, []string{"not_roots /opt/app"}},
		"a folder above it that they can write to": {func(s *site) {
			s.put("/srv/x/bin/x", 0o755, 0, compiled)
			s.edit("/srv/x", func(f *file) { f.Mode, f.GID = fs.ModeDir|0o775, runnerID })
			root("/srv/x/bin/x")(s)
		}, []string{"not_roots /srv/x"}},
		"a program that is a link through their folder": {func(s *site) {
			s.dir("/home/runner/x", 0o755, 0)
			s.put("/home/runner/x/y", 0o755, 0, compiled)
			s.link("/opt/x", "/home/runner/x/y")
			root("/opt/x")(s)
		}, []string{"not_roots /home/runner"}},
		"a program that is missing in their folder": {func(s *site) {
			root("/home/runner/new")(s)
		}, []string{"not_roots /home/runner"}},
		"a program that is missing in root's folder": {root("/usr/bin/new"), nil},
		"a program without a path":                   {root("tool", "x"), nil},
		"a program that can't be judged where they can't go": {func(s *site) {
			s.dir("/srv/closed", 0o700, 0)
			s.put("/srv/closed/x", 0o755, 0, compiled)
			s.broken["lstat /srv/closed/x"] = errors.New("no")
			root("/srv/closed/x")(s)
		}, []string{"unknown /srv/closed/x"}},
		"a script as an argument": {root("/usr/bin/python3", "-u", "/opt/app/run.sh"), []string{"not_roots /opt/app"}},
		"a script that can't be run by itself": {func(s *site) {
			s.put("/opt/x.py", 0o644, runnerID, "")
			root("/usr/bin/python3", "/opt/x.py")(s)
		}, []string{"not_roots /opt/x.py"}},
		"a script in a command for the shell": {root("/usr/bin/sh", "-c", "cd / && /opt/app/run.sh"), []string{"not_roots /opt/app"}},
		"a file of data as an argument": {func(s *site) {
			s.put("/var/log/x.log", 0o644, appID, "")
			root("/usr/bin/tool", "--log=/var/log/x.log")(s)
		}, nil},
		"a unit file that they own": {func(s *site) {
			s.own("/etc/systemd/system/app.service", runnerID)
		}, []string{"not_roots /etc/systemd/system/app.service", "writable /etc/systemd/system/app.service"}},
		"a drop-in in a folder of somebody's": {func(s *site) {
			s.unit("app.service", func(u *sysUnit) { u.Files = append(u.Files, "/opt/app/x.conf") })
			s.put("/opt/app/x.conf", 0o644, 0, "")
		}, []string{"not_roots /opt/app"}},
		"an environment from their folder": {func(s *site) {
			s.put("/home/runner/env", 0o644, runnerID, "")
			s.unit(serviceA, func(u *sysUnit) { u.Files = append(u.Files, "/home/runner/env") })
		}, []string{"not_roots /home/runner"}},
		"an environment from whatever is there": {func(s *site) {
			s.unit(serviceA, func(u *sysUnit) { u.Files = append(u.Files, "/srv/env/*.conf") })
		}, []string{"unknown /srv/env/*.conf"}},
		"a unit that names their folder": {func(s *site) {
			s.add("/usr/lib/systemd/system/cron.service", "WorkingDirectory=/home/runner/work\n")
		}, []string{"needs_review /usr/lib/systemd/system/cron.service"}},
		"an environment that names their folder": {func(s *site) {
			s.add("/etc/default/cron", "PYTHONPATH=/usr/lib:/home/runner/lib\n")
		}, []string{"needs_review /etc/default/cron"}},
		"an environment elsewhere that does": {func(s *site) {
			s.put("/srv/env", 0o644, 0, "PATH=/home/runner/bin:/usr/bin\n")
			s.unit("cron.service", func(u *sysUnit) { u.Files = append(u.Files, "/srv/env") })
		}, []string{"needs_review /srv/env"}},
		"systemd can't be read": {func(s *site) { s.broken["systemd"] = errors.New("no") }, []string{"unknown systemd"}},

		// What starts a runner, or runs as its account.
		"another unit as their account": {func(s *site) {
			s.unit("app.service", func(u *sysUnit) { u.User = "runner" })
		}, []string{"other_start app.service"}},
		"another unit as its uid": {func(s *site) {
			s.unit("app.service", func(u *sysUnit) { u.User = "1001" })
		}, []string{"other_start app.service"}},
		"a timer that starts a runner": {func(s *site) {
			s.sysUnits = append(s.sysUnits, sysUnit{Name: "x.timer", Starts: []string{serviceB}})
		}, []string{"other_start x.timer"}},
		"one runner that starts another": {func(s *site) {
			s.unit(serviceA, func(u *sysUnit) { u.Starts = []string{"app.service", serviceB} })
		}, []string{"other_start " + serviceA}},
		"a template that can start one": {func(s *site) {
			s.sysUnits = append(s.sysUnits, sysUnit{Name: "x@actions.runner.x.service", Starts: []string{"actions.runner.x.service"}})
		}, []string{"other_start x@actions.runner.x.service"}},
		"a template that can't": {func(s *site) {
			s.sysUnits = append(s.sysUnits, sysUnit{Name: "x@actions.runner.x.service", Starts: []string{"actions.runner.x.mount"}})
		}, nil},
		"systemd starts it again after a failure": {func(s *site) { s.unit(serviceB, func(u *sysUnit) { u.Restart = "on-failure" }) }, nil},
		"a watchdog":                       {func(s *site) { s.unit(serviceB, func(u *sysUnit) { u.Watchdog = 1 }) }, []string{"time_limit " + serviceB}},
		"a watchdog that never comes":      {func(s *site) { s.unit(serviceB, func(u *sysUnit) { u.Watchdog = math.MaxUint64 }) }, nil},
		"a limit to how long it runs":      {func(s *site) { s.unit(serviceB, func(u *sysUnit) { u.RunLimit = 3600e6 }) }, []string{"time_limit " + serviceB}},
		"another way to end it":            {func(s *site) { s.unit(serviceB, func(u *sysUnit) { u.KillMode, u.Stop = "control-group", 1 }) }, nil},
		"another service that does all so": {func(s *site) { s.unit("app.service", func(u *sysUnit) { u.Restart, u.Watchdog = "always", 1 }) }, nil},

		// What stops a runner, and so wakes it.
		"a link of a runner's to another unit": {func(s *site) { s.tied[serviceB] = true }, []string{"other_stop " + serviceB}},
		"another unit that stops a runner": {func(s *site) {
			s.unit("cron.service", func(u *sysUnit) { u.Stops = []string{"shutdown.target", serviceB} })
		}, []string{"other_stop cron.service"}},
		"one that systemd has not loaded": {func(s *site) {
			s.unit("rescue.service", func(u *sysUnit) { u.Stops = append(u.Stops, serviceA) })
		}, []string{"other_stop rescue.service"}},
		"a template that can stop one": {func(s *site) {
			s.unit("rescue.service", func(u *sysUnit) { u.Stops = append(u.Stops, "actions.runner.x.service") })
		}, []string{"other_stop rescue.service"}},
		"a file that systemd has not read again": {func(s *site) {
			s.unit("rescue.service", func(u *sysUnit) { u.Stale = true })
		}, []string{"unknown unit files"}},

		// What could keep the start condition from seeing the hold.
		"another view of the files": {func(s *site) {
			s.unit(serviceA, func(u *sysUnit) { u.Blinding = []string{"RootDirectory=", "BindPaths="} })
		}, []string{"start_condition " + serviceA}},
		"another view of another service": {func(s *site) {
			s.unit("cron.service", func(u *sysUnit) { u.Blinding = []string{"PAMName="} })
		}, nil},
		"a variable for the loader": {func(s *site) {
			s.add("/etc/systemd/system/"+serviceA, "Environment=\"A=1;2\" LD_LIBRARY_PATH=/srv/lib\n")
		}, []string{"start_condition /etc/systemd/system/" + serviceA}},
		"one in an environment of root's": {func(s *site) {
			s.put("/etc/default/runner", 0o644, 0, "A=1\n  LD_PRELOAD=/srv/x.so\n")
			s.unit(serviceA, func(u *sysUnit) { u.Files = append(u.Files, "/etc/default/runner") })
		}, []string{"start_condition /etc/default/runner"}},
		"one that is commented out": {func(s *site) {
			s.add("/etc/systemd/system/"+serviceA, "  ; Environment=LD_PRELOAD=x\n")
		}, nil},
		"one of another service": {func(s *site) { s.add("/etc/default/cron", "LD_PRELOAD=/usr/lib/x.so\n") }, nil},
		"an environment that can't be read": {func(s *site) {
			s.broken["text /etc/systemd/system/"+serviceA] = errors.New("no")
		}, []string{"unknown /etc/systemd/system/" + serviceA}},
		"the folder of the hold is theirs":     {func(s *site) { s.dir(holdDir, 0o755, runnerID) }, []string{"not_roots " + holdDir}},
		"everybody can write to the one above": {func(s *site) { s.mode("/run", 0o777) }, []string{"not_roots /run"}},

		// Cron and at.
		"a crontab of theirs": {func(s *site) {
			s.put("/var/spool/cron/crontabs/runner", 0o600, runnerID, "@reboot ./run.sh\n")
		}, []string{"other_start /var/spool/cron/crontabs/runner"}},
		"a job of at": {func(s *site) {
			s.put("/var/spool/at/a00001", 0o700, runnerID, "#!/bin/sh\n./run.sh\n")
		}, []string{"other_start /var/spool/at/a00001"}},
		"a line as their account":        {func(s *site) { s.add("/etc/cron.d/app", "@reboot runner x\n") }, []string{"other_start /etc/cron.d/app"}},
		"a line with their account's id": {func(s *site) { s.add("/etc/crontab", " 1 2 3 4 5 runner x\n") }, []string{"other_start /etc/crontab"}},
		"a program in a line of root's":  {func(s *site) { s.add("/etc/crontab", "1 2 3 4 5 root /opt/app/run.sh\n") }, []string{"not_roots /opt/app"}},
		"a program in root's crontab":    {func(s *site) { s.add("/var/spool/cron/crontabs/root", "@reboot /opt/app/run.sh\n") }, []string{"not_roots /opt/app"}},
		"a hook that somebody else owns": {func(s *site) {
			s.put("/etc/cron.hourly/x", 0o755, appID, "#!/bin/sh\n")
		}, []string{"not_roots /etc/cron.hourly/x"}},

		// Scripts that root runs.
		"it changes modes in their folder": {func(s *site) {
			s.add("/etc/cron.daily/logs", "chmod -R u+w /home/runner/work\n")
		}, []string{"needs_review /etc/cron.daily/logs"}},
		"it changes owners above their folder": {func(s *site) {
			s.add("/etc/cron.daily/logs", "for d in /home/*; do chown app $d /home; done\n")
		}, []string{"needs_review /etc/cron.daily/logs"}},
		"it only looks above their folder": {func(s *site) { s.add("/etc/cron.daily/logs", "ls /home\n") }, nil},
		"it gives something to them": {func(s *site) {
			s.add("/etc/cron.daily/logs", "who=runner\nchown $who $DIR\n")
		}, []string{"needs_review /etc/cron.daily/logs"}},
		"it goes to their home by its short name": {func(s *site) {
			s.add("/usr/local/sbin/backup", "cp -a /etc/motd ~runner/\n")
		}, []string{"needs_review /usr/local/sbin/backup"}},
		"a program of theirs runs it": {func(s *site) {
			s.put("/home/runner/sh", 0o755, runnerID, compiled)
			s.put("/etc/cron.daily/x", 0o755, 0, "#!/home/runner/sh -e\nid\n")
		}, []string{"needs_review /etc/cron.daily/x", "not_roots /home/runner"}},
		"it goes up from their folder": {func(s *site) {
			s.add("/usr/local/sbin/backup", "ls /home/runner/../../etc\n")
		}, []string{"needs_review /usr/local/sbin/backup"}},
		"it names them and changes nothing": {func(s *site) { s.add("/usr/local/sbin/backup", "id runner\n") }, nil},
		"it has to do with a runner's service": {func(s *site) {
			s.add("/usr/local/sbin/backup", "systemctl restart 'actions.runner.*'\n")
		}, []string{"needs_review /usr/local/sbin/backup"}},
		"it runs another one, and that": {func(s *site) {
			s.put("/opt/tools/a", 0o755, 0, "#!/bin/sh\n/opt/tools/b\n")
			s.put("/opt/tools/b", 0o755, 0, "#!/bin/sh\n/opt/app/run.sh\n/opt/tools/a\n")
			s.add("/etc/cron.daily/logs", "/opt/tools/a\n")
		}, []string{"not_roots /opt/app"}},
		"it runs a file that looks like configuration": {func(s *site) {
			s.add("/etc/cron.daily/logs", "sh /etc/a.sh\n")
		}, []string{"needs_review /etc/a.sh"}},
		"the owner's program": {func(s *site) {
			s.add("/usr/local/sbin/local-work", "install -o runner x /var/cache/y\n")
		}, []string{"needs_review /usr/local/sbin/local-work"}},
		"the owner's program is somebody else's": {func(s *site) {
			s.own("/usr/local/sbin/local-work", appID)
		}, []string{"not_roots /usr/local/sbin/local-work"}},
		"it can't be read": {func(s *site) {
			s.broken["text /etc/cron.daily/logs"] = errors.New("no")
		}, []string{"unknown /etc/cron.daily/logs"}},

		// What the owner has reviewed.
		"a file as it was reviewed": {func(s *site) {
			s.add("/etc/cron.daily/logs", "chmod -R u+w /home/runner/work\n/opt/app/run.sh\n")
			s.review("/etc/cron.daily/logs")
		}, nil},
		"one that has changed since": {func(s *site) {
			s.review("/etc/cron.daily/logs")
			s.add("/etc/cron.daily/logs", "chmod -R u+w /home/runner/work\n")
		}, []string{"needs_review /etc/cron.daily/logs"}},
		"the same text in another file": {func(s *site) {
			s.add("/etc/cron.daily/logs", "chmod -R u+w /home/runner/work\n")
			s.put("/etc/other", 0o644, 0, s.files["/etc/cron.daily/logs"].text)
			s.review("/etc/other")
		}, []string{"needs_review /etc/cron.daily/logs"}},
		"a reviewed file that they can change": {func(s *site) {
			s.review("/etc/cron.daily/logs")
			s.own("/etc/cron.daily/logs", runnerID)
		}, []string{"not_roots /etc/cron.daily/logs", "writable /etc/cron.daily/logs"}},

		// Configuration.
		"logs that root rotates in their folder": {func(s *site) {
			s.put("/etc/logrotate.d/x", 0o644, 0, "/home/runner/_diag/*.log {\n  daily\n}\n")
		}, []string{"needs_review /etc/logrotate.d/x"}},
		"libraries from their folder": {func(s *site) {
			s.put("/etc/ld.so.cache", 0o644, 0, "glibc\x00/usr/lib/a.so\x00/home/runner/lib/b.so\x00")
		}, []string{"needs_review /etc/ld.so.cache"}},
		"a rule of polkit for them": {func(s *site) {
			s.put("/etc/polkit-1/rules.d/x.rules", 0o644, 0, `if (subject.user == "runner") return polkit.Result.YES;`)
		}, []string{"needs_review /etc/polkit-1/rules.d/x.rules"}},
		"one for a group of theirs": {func(s *site) {
			s.add("/usr/share/polkit-1/rules.d/50-default.rules", `if (subject.isInGroup("ci-cache")) return polkit.Result.YES;`)
		}, []string{"needs_review /usr/share/polkit-1/rules.d/50-default.rules"}},
		"one for everybody": {func(s *site) {
			s.put("/etc/polkit-1/rules.d/x.rules", 0o644, 0, `polkit.addRule(function() { return "yes"; });`)
		}, []string{"needs_review /etc/polkit-1/rules.d/x.rules"}},
		"one for everybody in the old form": {func(s *site) {
			s.put("/etc/polkit-1/localauthority/50-local.d/x.pkla", 0o644, 0, "[x]\nIdentity=unix-user:*\nResultAny=yes\n")
		}, []string{"needs_review /etc/polkit-1/localauthority/50-local.d/x.pkla"}},
		"one that forbids": {func(s *site) {
			s.put("/etc/polkit-1/rules.d/x.rules", 0o644, 0, `if (subject.user == "runner") return polkit.Result.NO;`)
		}, nil},
		"a rule of doas": {func(s *site) {
			s.put("/etc/doas.conf", 0o400, 0, "permit nopass :ci-cache\n")
		}, []string{"needs_review /etc/doas.conf"}},

		// Sockets.
		"Docker's socket for everybody": {func(s *site) {
			s.mode("/run/docker.sock", 0o666)
		}, []string{"root_socket /var/run/docker.sock"}},
		"an ACL on it": {func(s *site) {
			s.edit("/run/docker.sock", func(f *file) { f.ACL = true })
		}, []string{"root_socket /var/run/docker.sock"}},
		"systemd's own socket":  {func(s *site) { s.mode("/run/systemd/private", 0o777) }, []string{"root_socket /run/systemd/private"}},
		"Docker's port":         {func(s *site) { s.sockets = append(s.sockets, dockerPort) }, []string{"root_socket TCP port 2375"}},
		"sockets can't be read": {func(s *site) { s.broken["sockets"] = errors.New("no") }, []string{"unknown sockets"}},

		// The agent.
		"the agent's program is theirs": {func(s *site) {
			s.put("/home/runner/agentsmith", 0o755, 0, compiled)
			s.program = "/home/runner/agentsmith"
		}, []string{"writable /home/runner"}},
		"its folder is open": {func(s *site) { s.mode(s.home, 0o750) }, []string{"agent_files " + "/var/lib/agentsmith-agent/.agentsmith"}},
		"its folder is missing": {func(s *site) {
			delete(s.files, s.home)
			s.mode("/var/lib/agentsmith-agent", 0o700)
		}, []string{"agent_files " + "/var/lib/agentsmith-agent/.agentsmith"}},
		"its folder can be replaced": {func(s *site) { s.mode("/var/lib/agentsmith-agent", 0o777) }, []string{"writable /var/lib/agentsmith-agent"}},
		"it has no service":          {func(s *site) { s.broken["agent"] = errors.New("none") }, []string{"agent_files agentsmith"}},

		// Where install puts something.
		"the owner's file is somebody else's":       {func(s *site) { s.own(ownerPath, appID) }, []string{"not_roots " + ownerPath}},
		"the command is somebody else's":            {func(s *site) { s.own(Path, appID) }, []string{"not_roots " + Path}},
		"the folder of the command is open":         {func(s *site) { s.mode("/usr/local/libexec", 0o775) }, []string{"not_roots /usr/local/libexec"}},
		"the same before anything is there":         {func(s *site) { s.bare(); s.mode("/usr/local", 0o775) }, []string{"not_roots /usr/local"}},
		"the rule is somebody else's":               {func(s *site) { s.own(rulePath, appID) }, []string{"not_roots " + rulePath}},
		"the state folder is the agent's":           {func(s *site) { s.own(stateDir, agentID) }, []string{"not_roots " + stateDir}},
		"nothing of it is there, and nothing wrong": {(*site).bare, nil},

		// The cloud.
		"nobody says who closes the endpoint": {func(s *site) { s.file.Reviewed[0].Metadata = false }, []string{"unknown metadata endpoint"}},
		"the file that does has changed":      {func(s *site) { s.add("/etc/firewall.conf", "x") }, []string{"unknown metadata endpoint"}},
		"it is somebody else's":               {func(s *site) { s.own("/etc/firewall.conf", appID) }, []string{"not_roots /etc/firewall.conf"}},
		"no guest agent": {func(s *site) {
			delete(s.files, "/var/lib/waagent")
			s.file.Reviewed = nil
		}, nil},

		"a folder that can't be read": {func(s *site) { s.broken["list /etc/cron.d"] = errors.New("no") }, []string{"unknown /etc/cron.d"}},
		"a file that can't be judged": {func(s *site) { s.broken["lstat /etc/x.conf"] = errors.New("no") }, []string{"unknown /etc/x.conf"}},
	} {
		t.Run(name, func(t *testing.T) { finds(t, c.plant, c.want) })
	}
}

// finds fails the test unless the audit of a machine with that fault finds just
// this, and install then changes nothing.
func finds(t *testing.T, plant func(*site), want []string) {
	t.Helper()
	s := newSite(t)
	plant(s)
	found, _ := audit(s, s.file)
	var got []string
	for _, f := range found {
		got = append(got, f.Code+" "+f.What)
		if !strings.HasSuffix(f.Fix, ".") || strings.Contains(f.Fix, "\n") {
			t.Errorf("not one sentence: %q", f.Fix)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q\n%+v", got, want, found)
	}

	s = newSite(t)
	plant(s)
	found, err := install(s)
	if refused := len(found) > 0 && err != nil && len(s.changes()) == 0; refused != (len(want) > 0) {
		t.Errorf("install: %+v, %v, %q", found, err, s.changes())
	}
}

// Every unit that a listed service needs has to be active, with nothing about to
// change, however deep in the chain it is. Which units these are may differ.
func TestAuditOfNeededUnits(t *testing.T) {
	for what, u := range map[string]unit{
		"is off":             {Active: "inactive"},
		"has failed":         {Active: "failed"},
		"is being stopped":   {Active: "deactivating"},
		"is being started":   {Active: "activating"},
		"is about to change": {Active: "active", Job: true},
	} {
		for _, name := range []string{storage, "srv-data.mount", disk} {
			t.Run(name+" "+what, func(t *testing.T) {
				finds(t, func(s *site) { s.units[name] = u }, []string{"needed_unit " + name})
			})
		}
	}
	for name, c := range map[string]struct {
		plant func(*site)
		want  []string
	}{
		"one is missing": {func(s *site) { delete(s.units, disk) }, []string{"needed_unit " + disk}},
		"two are off": {func(s *site) { s.units[storage], s.units["-.slice"] = unit{Active: "failed"}, unit{Active: "failed"} },
			[]string{"needed_unit -.slice", "needed_unit " + storage}},
		"one is off, and a runner is not listed": {func(s *site) {
			s.units[storage], s.units["actions.runner.acme-web.build-3.service"] = unit{Active: "failed"}, unit{Active: "inactive"}
		}, []string{"needed_unit " + storage, "runner_unknown runners"}},
		"nobody can tell": {func(s *site) { s.fail["Show"] = errors.New("no") }, []string{"unknown " + serviceA, "unknown " + serviceB}},
		"one unit more": {func(s *site) {
			s.units["guard.service"], s.needs[serviceA] = unit{Active: "active"}, append(s.needs[serviceA], "guard.service")
		}, nil},
	} {
		t.Run(name, func(t *testing.T) { finds(t, c.plant, c.want) })
	}

	_, services := audit(newSite(t), newSite(t).file)
	want := []string{"-.mount", "-.slice", "sysinit.target", "system.slice"}
	if len(services) != 2 || !slices.Equal(services[0].Needs, want) ||
		!slices.Equal(services[1].Needs, []string{"-.mount", "-.slice", disk, "srv-data.mount", storage, "sysinit.target", "system.slice"}) {
		t.Errorf("%+v", services)
	}
}
