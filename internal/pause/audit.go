//go:build unix

package pause

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

// This file is the audit of `agentsmith pause check` and `install` (SPEC.md
// §3.10, "The audit"): could a job on a listed runner become root, undo a
// pause, or run a listener outside of its service? It only reads, and runs
// nothing that it finds. What can't be read is a finding, never a pass. It
// shows one moment; what counts at every pause is looked at again there.

// finding is one thing that has to change first.
type finding struct {
	Code string `json:"code"`
	What string `json:"what"` // the file, account, unit or socket
	Line int    `json:"line,omitempty"`
	Fix  string `json:"fix"` // one sentence
}

// Codes of findings, besides those of an answer.
const (
	codeWritable   = "writable"      // a runner's account can change what root runs or goes by
	codeNotRoots   = "not_roots"     // root runs or goes by it, and it is not root's alone
	codeSetuid     = "setuid"        // it gives more rights, and lies where a runner's account can write
	codeSocket     = "root_socket"   // as good as root, and open to a runner's account
	codeReview     = "needs_review"  // only a person can tell whether it is harmless
	codeOtherStart = "other_start"   // something else starts a listed service, or runs as its account
	codeTimeLimit  = "time_limit"    // systemd ends a listed service by itself
	codeKernel     = "kernel"        // it can't end what is frozen
	codeAgent      = "agent_files"   // a runner's account can read or change what the agent needs
	codeInstall    = "not_installed" // a part of the pause is missing or not as installed
	codeUnknown    = "unknown"       // it can't be read, or not seen from here
)

// serviceInfo is how systemd treats a listed service, for the owner to see.
type serviceInfo struct {
	Service  string   `json:"service"`
	Restart  string   `json:"restart"`
	KillMode string   `json:"kill_mode"`
	Stop     uint64   `json:"timeout_stop_seconds"`
	Needs    []string `json:"needs"` // systemd stops it when one of these units stops
}

// Root runs what is in these folders, or goes by it.
var rootTrees = []string{
	"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/boot", "/root", "/dev", "/run/polkit-1",
	"/run/systemd", "/run/udev", "/var/lib/apt", "/var/lib/cloud", "/var/lib/dpkg", "/var/lib/polkit-1", "/var/lib/snapd",
	"/var/lib/systemd", "/var/lib/waagent", "/var/spool/at", "/var/spool/cron",
}

// Every file in these is read as well: what they name is run by root, or is a
// place that root goes to.
var textTrees = append([]string{
	"/etc", "/lib/systemd", "/usr/lib/systemd", "/usr/local/lib/systemd", "/usr/share/polkit-1", "/usr/local/share/polkit-1",
	"/run/polkit-1", "/run/udev/rules.d", "/var/lib/polkit-1",
}, spools...)

var spools = []string{"/var/spool/at", "/var/spool/cron"}

func under(name string, trees []string) bool {
	return slices.ContainsFunc(trees, func(t string) bool { return name == t || strings.HasPrefix(name, t+"/") })
}

type auditor struct {
	ground
	o        owner
	uids     map[int]bool    // of the accounts that the listed services run as
	gids     map[int]bool    // of all their groups
	accounts map[string]bool // their names and uids, as User= has them
	named    *regexp.Regexp  // finds the name of one of them in a text
	granted  *regexp.Regexp  // finds that, or the name of one of their groups
	me       *account        // the agent's
	needs    map[string][]string

	places []string // the topmost folders that they can write to
	texts  []text   // the files in textTrees
	read   map[string]int
	found  []finding
}

type text struct {
	name string
	node
}

func newAuditor(g ground, o owner) *auditor {
	return &auditor{ground: g, o: o, uids: map[int]bool{}, gids: map[int]bool{}, accounts: map[string]bool{},
		needs: map[string][]string{}, read: map[string]int{}}
}

// audit judges the machine, without what install puts there.
func audit(g ground, o owner) ([]finding, []serviceInfo) {
	a := newAuditor(g, o)
	if !a.who() {
		return a.found, nil
	}
	a.versions()
	a.search("/", false)
	services := a.units()
	a.config()
	a.links()
	a.sockets()
	a.agent()
	a.metadata()
	a.program(o.Gate)
	for _, name := range []string{ownerPath, Path, rulePath, stateDir, holdDir} {
		a.roots(name) // before install or a seal puts something there, and after
	}
	return a.found, services
}

// add notes a finding. One for each code and thing is enough.
func (a *auditor) add(code, what string, line int, fix string) {
	if !slices.ContainsFunc(a.found, func(f finding) bool { return f.Code == code && f.What == what }) {
		a.found = append(a.found, finding{code, what, line, strings.Join(strings.Fields(fix), " ")})
	}
}

// unread notes what could not be read. What is gone by now is no finding.
func (a *auditor) unread(what string, err error) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		a.add(codeUnknown, what, 0, "Find out why this can't be read, as nothing is known about it: "+err.Error()+".")
	}
}

// who finds out which accounts all this is about, and what they may do anyway.
func (a *auditor) who() bool {
	seen, err := (&engine{sys: a.ground, log: slog.New(slog.DiscardHandler)}).look(a.o, nil)
	if err != nil {
		a.unread("services and processes", err)
		return false
	}
	switch codeOf(seen.wrong) {
	case codeRunnerUnknown:
		a.add(codeRunnerUnknown, "runners", 0, "Name every runner of this machine in the owner's file, or remove the one that is not there.")
	case codeAccountActive:
		a.add(codeAccountActive, "processes", 0, "End what runs as a runner's account outside of its service, such as a login or a container daemon.")
	}
	agent, err := a.Account(a.o.AgentUser, nil)
	if a.unread(a.o.AgentUser, err); err == nil {
		a.me = &agent
	}
	var names, groups []string
	for i, r := range a.o.Runners {
		s := seen.runners[i]
		if s.unit.Tied {
			a.add(codeOtherStop, r.Service, 0, `Take every Conflicts=, PartOf= and PropagatesStopTo= between this service and another unit out,
				as it would stop the runner and so wake it during a pause.`)
		}
		a.unread(r.Service, s.unread)
		for _, n := range once(s.needs) {
			if a.needs[r.Service] = append(a.needs[r.Service], n.Unit); !n.ready() {
				a.add(codeNeeded, n.Unit, 0, `Have this unit active and let systemd finish with it, as a listed service needs it: when it stops or
					restarts, systemd stops the runner too, which would wake it during a pause.`)
			}
		}
		if s.unit.User == "" {
			a.add(codeAccountRoot, r.Service, 0, "Install this service, or have it run as an account of its own: it is missing or runs as root.")
			continue
		}
		var main proc
		for _, q := range s.procs {
			if q.PID == s.unit.Main {
				main = q // systemd may have given it further groups
			}
		}
		is, err := a.Account(s.unit.User, main.Groups)
		if err != nil {
			a.unread(s.unit.User, err)
			continue
		}
		for _, code := range is.tooMuch(agent) {
			a.add(code, s.unit.User, 0, tooMuch[code])
		}
		if is.UID == 0 {
			continue
		}
		a.uids[is.UID] = true
		for _, gid := range is.GIDs {
			a.gids[gid] = true
		}
		a.accounts[s.unit.User], a.accounts[strconv.Itoa(is.UID)] = true, true
		names, groups = append(names, s.unit.User), append(groups, is.Groups...)
		if _, err := a.Lstat("/var/lib/systemd/linger/" + s.unit.User); err == nil {
			a.add(codeOtherStart, "/var/lib/systemd/linger/"+s.unit.User, 0, "Turn lingering off for this account: it lets it run services of its own from the start of the machine.")
		}
	}
	a.named, a.granted = words(names), words(slices.Concat(names, groups))
	return true
}

var tooMuch = map[string]string{
	codeAccountRoot:  "Have the runner's service run as an account of its own that is not root.",
	codeAccountAgent: "Have the runner's service run as another account than the agent.",
	codeAccountSudo:  "Take every sudo rule away from this account.",
	codeAccountGroup: "Take this account out of every group that amounts to root, such as sudo, docker, lxd or disk.",
}

// words finds one of these names where it stands alone.
func words(names []string) *regexp.Regexp {
	any := `[^\x00-\x{10FFFF}]` // nothing is that
	for _, n := range names {
		any += "|" + regexp.QuoteMeta(n)
	}
	return regexp.MustCompile(`(^|[^A-Za-z0-9_-])(` + any + `)($|[^A-Za-z0-9_-])`)
}

// may tells whether one of these accounts has a right on n: 2 to write, 1 to
// enter. An owner has every right, as it can change the mode.
func (a *auditor) may(n node, right fs.FileMode) bool {
	perm := n.Mode.Perm()
	return a.uids[n.UID] || perm&right != 0 || perm>>3&right != 0 && (a.gids[n.GID] || n.ACL)
}

// changes tells whether they can change n, or replace what is in it. In a
// folder such as /tmp, only the owner of a file can do that.
func (a *auditor) changes(n node) bool {
	if n.Mode&fs.ModeSymlink != 0 || n.Mode.IsDir() && n.Mode&fs.ModeSticky != 0 {
		return a.uids[n.UID]
	}
	return a.may(n, 2)
}

// foreign tells whether somebody else than root can change n.
func foreign(n node) bool {
	return n.UID != 0 || n.Mode&fs.ModeSymlink == 0 && n.Mode.Perm()&0o022 != 0
}

// follow goes along a path as the kernel does, through links too. It returns
// where that ends, and the first part of the way that is bad.
func (a *auditor) follow(name string, bad func(node) bool) (end text, at string, err error) {
	way := config.Trust{Readlink: a.Readlink, Lstat: func(part string) (config.FileOwner, error) {
		n, err := a.Lstat(part)
		if err != nil {
			return config.FileOwner{}, err
		}
		if end = (text{part, n}); at == "" && bad(n) {
			at = part
		}
		return config.FileOwner{Mode: n.Mode.Type()}, nil // here it only leads the way
	}}
	return end, at, way.CheckPath(name)
}

// theirs is the first part of a path that they can change, or nothing.
func (a *auditor) theirs(name string) string {
	_, at, _ := a.follow(name, func(n node) bool {
		return n.Mode&(fs.ModeDevice|fs.ModeSocket) == 0 && a.changes(n)
	})
	return at
}

// roots makes sure that a file is root's alone, with every folder and link on
// the way to it. If it is missing, only root can put one there.
func (a *auditor) roots(name string) (text, bool) {
	end, at, err := a.follow(name, foreign)
	if at != "" {
		a.add(codeNotRoots, at, 0, "Make this root's, and writable by nobody else, as root uses "+name+".")
		return text{}, false
	}
	a.unread(name, err)
	return end, err == nil
}

// search goes everywhere these accounts can get to. In root's folders nothing
// may be theirs to change, and where they can write, no program may give more
// rights than they have.
func (a *auditor) search(dir string, theirs bool) {
	names, err := a.List(dir)
	a.unread(dir, err)
	for _, name := range names {
		p := path.Join(dir, name)
		if p == "/proc" || p == "/sys" {
			continue // the kernel's
		}
		n, err := a.Lstat(p)
		if err != nil {
			a.unread(p, err)
			continue
		}
		open := a.changes(n)
		switch {
		case theirs || !under(p, rootTrees):
		case under(p, spools) && a.uids[n.UID]:
			a.add(codeOtherStart, p, 0, "Remove this job, as it runs as a runner's account outside of its service.")
		case n.Mode&fs.ModeSymlink != 0:
			if at := a.theirs(p); at != "" {
				a.add(codeWritable, p, 0, "Have this link lead elsewhere, as a runner's account can change "+at+".")
			}
		case open && n.Mode&(fs.ModeCharDevice|fs.ModeSocket) == 0:
			a.add(codeWritable, p, 0, "Take the right to change this away from the runners' accounts, as root goes by what is there.")
		}
		switch {
		case n.Mode.IsRegular():
			if theirs && a.gains(n) {
				a.add(codeSetuid, p, 0, "Remove this program or its setuid, setgid or capability bits, as a runner's account can write where it lies.")
			}
			if under(p, textTrees) {
				a.texts = append(a.texts, text{p, n})
			}
		case n.Mode.IsDir():
			if open && !theirs {
				a.places = append(a.places, p)
			}
			if a.may(n, 1) || under(p, textTrees) {
				a.search(p, theirs || a.may(n, 2))
			}
		}
	}
}

// gains tells whether whoever runs n gets rights that these accounts don't
// have. An id above those of accounts is one that a container of theirs uses.
func (a *auditor) gains(n node) bool {
	more := func(id int, theirs map[int]bool) bool { return !theirs[id] && id < 1<<16 }
	return n.Caps || n.Mode&fs.ModeSetuid != 0 && more(n.UID, a.uids) || n.Mode&fs.ModeSetgid != 0 && more(n.GID, a.gids)
}

// versions makes sure that systemd and the kernel can do what a pause needs.
func (a *auditor) versions() {
	if v, err := a.Version(); err != nil || v < minSystemd || v > maxSystemd {
		a.add(codeSystemd, "systemd", 0, `Use systemd 249 to 255, as an older one does not show every unit that would stop a runner, and
			a later one does not start a runner again that was ended while it was frozen.`)
	}
	// Every cgroup has this file, except the first one.
	if _, err := a.Lstat("/sys/fs/cgroup/system.slice/cgroup.kill"); err != nil {
		a.add(codeKernel, "cgroup.kill", 0, "Use Linux 5.14 or later with cgroup v2 alone, as nothing else ends a frozen runner without waking it.")
	}
	if _, err := a.Lstat(testProgram); err != nil {
		a.add(codeCondition, testProgram, 0, "Install this program (coreutils), as systemd would start no runner without it once the pause is installed.")
	}
}

// Variables for the loader decide which code runs in a program. In a unit file
// they are part of an Environment= line.
var loaderRE = regexp.MustCompile(`(?m)^[ \t]*([^#;\s].*)?\bLD_[A-Z_]+=`)

// units judges what systemd starts, and what would stop a listed service.
func (a *auditor) units() (services []serviceInfo) {
	units, err := a.Systemd()
	a.unread("systemd", err)
	listed := map[string]bool{}
	for _, r := range a.o.Runners {
		listed[r.Service] = true
	}
	for _, u := range units {
		if u.Stale {
			a.add(codeUnknown, "unit files", 0, "Run systemctl daemon-reload, as some have changed since systemd read them.")
		}
		for _, s := range u.Stops {
			if serviceRE.MatchString(s) {
				a.add(codeOtherStop, u.Name, 0, "Take "+s+" out of this unit, as it would stop that runner and so wake it during a pause.")
			}
		}
		if u.Unused {
			continue
		}
		for _, f := range u.Files {
			if strings.ContainsAny(f, "*?[") {
				a.add(codeUnknown, f, 0, "Name each of these files by itself in "+u.Name+", as nobody knows which ones will be there.")
			}
			a.roots(f)
			if len(u.Commands) == 0 {
				a.read[f] = asProgram // it makes root run nothing
			} else if !strings.HasPrefix(f, "/run/systemd/generator") { // made from a file that is read by itself
				a.text(f, asConfig)
			}
		}
		for _, c := range u.Commands {
			a.program(c[0])
			a.programs(strings.Join(c, " "))
		}
		if a.accounts[u.User] && !listed[u.Name] {
			a.add(codeOtherStart, u.Name, 0, "Remove this unit or have it run as another account, as it runs as a runner's.")
		}
		for _, s := range u.Starts {
			// The one normal start is that at boot.
			if serviceRE.MatchString(s) && u.Name != "multi-user.target" {
				a.add(codeOtherStart, u.Name, 0, "Take "+s+" out of this unit, as only the start of the machine may start a runner's service.")
			}
		}
		if listed[u.Name] {
			services = append(services, a.service(u))
		}
	}
	return services
}

// service judges what systemd does with a listed service by itself. All about
// that is here. Restart= is only shown: the start condition holds for every
// start, and install and parts make sure of that. So are KillMode= and
// TimeoutStopSec=, as a seal ends the runner in another way.
func (a *auditor) service(u sysUnit) serviceInfo {
	if len(u.Blinding) > 0 {
		a.add(codeCondition, u.Name, 0, "Take "+strings.Join(u.Blinding, ", ")+" out of this service, as the start condition may not see a seal with it.")
	}
	for _, f := range u.Files {
		data, err := a.Text(f)
		if a.unread(f, err); loaderRE.Match(data) {
			a.add(codeCondition, f, 0, "Take the variables that begin with LD_ out of this file, as they can change what the start condition answers.")
		}
	}
	for name, limit := range map[string]uint64{"WatchdogSec": u.Watchdog, "RuntimeMaxSec": u.RunLimit} {
		if limit != 0 && limit != math.MaxUint64 {
			a.add(codeTimeLimit, u.Name, 0, "Take "+name+" out of this service, as systemd would end it while it is frozen.")
		}
	}
	return serviceInfo{u.Name, u.Restart, u.KillMode, u.Stop / 1e6, append([]string{}, a.needs[u.Name]...)}
}

// How a file is read.
const (
	asConfig  = 1 // root goes by it
	asProgram = 2 // root runs every line of it
)

// config judges what root is configured with.
func (a *auditor) config() {
	for _, t := range a.texts {
		switch {
		case under(t.name, spools) && t.UID != 0:
			// It runs as somebody else.
		case t.name == "/etc/passwd", t.name == "/etc/passwd-", t.name == "/etc/fstab", t.name == ownerPath:
			// They have to name homes, where disks go, and the runners' services.
		case t.Mode.Perm()&0o111 != 0:
			a.program(t.name)
		case under(t.name, spools), t.name == "/etc/anacrontab":
			a.text(t.name, asProgram)
		default:
			a.text(t.name, asConfig)
		}
	}
}

// program judges a file that root runs.
func (a *auditor) program(name string) {
	if !path.IsAbs(name) { // systemd looks for a bare name in root's folders only
		return
	}
	if end, ok := a.roots(name); ok && end.Mode.IsRegular() {
		a.text(end.name, asProgram)
	}
}

var (
	// An absolute path in a command, a list or quotes.
	pathRE = regexp.MustCompile("(?:^|[\\x00-\\x20\"'`=:(),;|&<>!@+\\[{-])(/[^\\x00-\\x20\"'`=:(),;|&<>$*?\\[\\]{}\\\\]*)")
	// The file that a shell or another interpreter is given.
	scriptRE = regexp.MustCompile(`(?:^|[\s;&|(/"'])(?:sh|bash|dash|ksh|zsh|source|\.|python[0-9.]*|perl|ruby|node|php)\s+(?:-\S+\s+)*["']?(/[^\s"';&|<>()$]+)`)
	setsRE   = regexp.MustCompile(`\b(chown|chgrp|chmod|setfacl|install)\b`)
	yesRE    = regexp.MustCompile(`(?i)\byes\b`)
)

// programs judges what a command of root's runs in turn: every program that it
// names, and the script that it gives to an interpreter.
func (a *auditor) programs(line string) {
	for _, m := range pathRE.FindAllStringSubmatch(line, -1) {
		end, _, err := a.follow(m[1], func(node) bool { return false })
		if err == nil && end.Mode.IsRegular() && end.Mode.Perm()&0o111 != 0 {
			a.program(m[1])
		}
	}
	for _, m := range scriptRE.FindAllStringSubmatch(line, -1) {
		a.program(m[1])
	}
}

// text reads a file of root's line by line. What has to do with these accounts
// can be harmless, but only a person can tell. What the owner has reviewed is
// taken as read, with all that it names.
func (a *auditor) text(name string, how int) {
	if a.read[name] >= how {
		return
	}
	a.read[name] = how
	data, err := a.Text(name)
	a.unread(name, err)
	if data == nil || a.reviewed(name, data) != nil {
		return
	}
	sum := sha256.Sum256(data)
	review := func(line int, why string) {
		a.add(codeReview, name, line, "Read this file, as "+why+", and change it or name it in reviewed with sha256 "+hex.EncodeToString(sum[:])+".")
	}
	all := string(data)
	if a.grants(name, all) {
		review(0, "it may allow a runner's account something")
	}
	table := name == "/etc/crontab" || strings.HasPrefix(name, "/etc/cron.d/")
	sets := setsRE.MatchString(all)
	for i, line := range strings.Split(all, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") && !(i == 0 && strings.HasPrefix(line, "#!")) {
			continue // a comment, not the program that runs a script
		}
		runs := how == asProgram
		if table {
			user := cronUser(line)
			if a.accounts[user] {
				a.add(codeOtherStart, name, i+1, "Remove this job, as it runs as a runner's account outside of its service.")
			}
			runs = user == "root"
		}
		if why := a.touches(line, runs && sets); why != "" {
			review(i+1, why)
		}
		if runs {
			a.programs(line)
		}
	}
}

// touches says what a line of root's has to do with these accounts. With sets,
// it is from a program that sets owners or modes.
func (a *auditor) touches(line string, sets bool) string {
	for _, m := range pathRE.FindAllStringSubmatch(line, -1) {
		if at := a.theirs(m[1]); at != "" {
			return "it names " + m[1] + " and a runner's account can change " + at
		}
		p := path.Clean(m[1])
		above := slices.ContainsFunc(a.places, func(place string) bool { return strings.HasPrefix(place, p+"/") })
		if sets && above && setsRE.MatchString(line) {
			return "it sets rights in " + p + ", where a runner's account has a folder"
		}
	}
	if strings.Contains(line, runnerService) {
		return "it names a runner's service"
	}
	for _, m := range a.named.FindAllStringSubmatch(line, -1) {
		switch {
		case m[1] == "~":
			return "it names the home of a runner's account"
		case sets:
			return "it sets rights and names a runner's account"
		}
	}
	return ""
}

// grants tells whether a rule of polkit or doas may be for these accounts: it
// names one or a group of theirs, or nobody.
func (a *auditor) grants(name, all string) bool {
	switch {
	case strings.Contains(name, "/polkit-1/") && (strings.HasSuffix(name, ".rules") || strings.HasSuffix(name, ".pkla")):
		someone := strings.Contains(all, "subject.") || strings.Contains(all, "unix-") && !strings.Contains(all, ":*")
		return yesRE.MatchString(all) && (!someone || a.granted.MatchString(all))
	case strings.HasPrefix(name, "/etc/doas"):
		return a.granted.MatchString(all)
	}
	return false
}

// cronUser is the account that a line of the system's crontab runs as.
func cronUser(line string) string {
	fields, at := strings.Fields(line), 5
	if strings.HasPrefix(strings.TrimSpace(line), "@") {
		at = 1
	}
	if len(fields) <= at || strings.Contains(fields[0], "=") {
		return ""
	}
	return fields[at]
}

// reviewed returns what the owner's file says of exactly this file, if anything.
func (a *auditor) reviewed(name string, data []byte) *reviewed {
	sum := sha256.Sum256(data)
	i := slices.IndexFunc(a.o.Reviewed, func(r reviewed) bool { return r.Path == name && r.SHA256 == hex.EncodeToString(sum[:]) })
	if i < 0 {
		return nil
	}
	return &a.o.Reviewed[i]
}

// links makes sure of what lets changes pass over folders such as /tmp: there,
// root follows no link and opens no file that somebody else has put in its way.
func (a *auditor) links() {
	for _, name := range []string{"/proc/sys/fs/protected_symlinks", "/proc/sys/fs/protected_hardlinks"} {
		data, err := a.Text(name)
		if err != nil || strings.TrimSpace(string(data)) != "1" {
			a.add(codeWritable, name, 0, "Set this to 1, as root's programs use folders that everybody can write to.")
		}
	}
}

var rootSocketRE = regexp.MustCompile(`docker|containerd|podman|crio|buildkit|lxd|incus`)

// sockets judges those behind which something works as root for whoever may
// open them. A container daemon of the account's own is none of these, nor is
// systemd's own socket: up to version 251 everybody may open it, and systemd
// hangs up on all but root.
func (a *auditor) sockets() {
	names, err := a.Sockets()
	a.unread("sockets", err)
	for _, name := range names {
		if name == dockerPort {
			a.add(codeSocket, name, 0, "Have Docker listen on its own socket only, as every account can use this port.")
		}
		if !rootSocketRE.MatchString(name) || !path.IsAbs(name) {
			continue
		}
		end, _, err := a.follow(name, func(node) bool { return false })
		a.unread(name, err)
		if err == nil && end.UID == 0 && a.may(end.node, 2) {
			a.add(codeSocket, name, 0, "Close this socket to the runners' accounts, as whoever can open it is as good as root.")
		}
	}
}

// agent makes sure that these accounts can't replace the agent or read its key,
// and that the agent itself can run one command as root and do nothing else.
func (a *auditor) agent() {
	if me := a.me; me != nil {
		if len(me.Rules) == 1 && ruleRE.MatchString(me.Rules[0]) {
			me.Sudo = false
		}
		for _, code := range me.tooMuch(account{UID: -1}) {
			a.add(code, a.o.AgentUser, 0, "Take this right away from the agent's account: all that it may do as root is to run "+Path+" without arguments.")
		}
	}
	program, home, err := a.Agent(a.o.AgentUser)
	if err != nil {
		a.add(codeAgent, a.o.AgentUser, 0, "Install the agent's service as agent_user: "+err.Error()+".")
		return
	}
	for _, name := range []string{program, home} {
		if at := a.theirs(name); at != "" {
			a.add(codeWritable, at, 0, "Take the right to change this away from the runners' accounts, as the agent uses "+name+".")
		}
	}
	end, _, err := a.follow(home, func(node) bool { return false })
	if err != nil || end.Mode.Perm()&0o077 != 0 {
		a.add(codeAgent, home, 0, "Close this folder to everybody but the agent (mode 0700), as its key is in it.")
	}
}

// metadata is about the credentials that a cloud gives to whoever asks its
// endpoint from the machine. Whether these accounts can ask is not to be seen
// without doing it, so the owner has to name the file that keeps them from it.
func (a *auditor) metadata() {
	if _, err := a.Lstat("/var/lib/waagent"); errors.Is(err, fs.ErrNotExist) {
		return
	}
	for _, r := range a.o.Reviewed {
		if !r.Metadata {
			continue
		}
		if data, err := a.Text(r.Path); err == nil && a.reviewed(r.Path, data) != nil {
			a.roots(r.Path)
			return
		}
	}
	a.add(codeUnknown, "metadata endpoint", 0, "Keep the runners' accounts from the cloud's metadata endpoint, and name the file that does it in reviewed, with metadata set to true.")
}
