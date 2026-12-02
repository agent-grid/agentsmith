package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// PSLine is one process of the raw process list. Matching on Args is
// textual: nothing is signalled, started or opened because of a match.
type PSLine struct {
	PID, PPID int
	User      string
	Args      string
}

// Scan is one `ps` run: the runner processes (listeners and workers) and the
// raw list that drain reads for wrappers, launchers and visibility.
type Scan struct {
	Incomplete     bool
	windowsVisible bool
	Processes      []Process
	Lines          []PSLine
}

var psLine = regexp.MustCompile(`^[ \t]*([0-9]+)[ \t]+([0-9]+)[ \t]+(\S+)[ \t]+(.*)$`)

// ParseScan parses `ps -A -ww -o pid=,ppid=,user=,args=`.
func ParseScan(data []byte) Scan {
	scan := Scan{Processes: ParsePS(data)}
	for _, line := range bytes.Split(data, []byte("\n")) {
		m := psLine.FindSubmatch(line)
		if m == nil {
			continue
		}
		pid, err1 := strconv.Atoi(string(m[1]))
		ppid, err2 := strconv.Atoi(string(m[2]))
		if err1 != nil || err2 != nil {
			continue
		}
		scan.Lines = append(scan.Lines, PSLine{PID: pid, PPID: ppid, User: string(m[3]), Args: strings.TrimRight(string(m[4]), " \t\r")})
	}
	return scan
}

// ScanProcesses runs ps once for the whole tick.
func ScanProcesses(ctx context.Context) (Scan, error) {
	out, err := exec.CommandContext(ctx, "ps", "-A", "-ww", "-o", "pid=,ppid=,user=,args=").Output()
	if err != nil {
		return Scan{}, err
	}
	return ParseScan(out), nil
}

// Visible reports whether a successful process list can see the whole
// machine: it shows pid 1 and at least one process of another user, and on
// Linux /proc is mounted without hidepid (procHidden). me holds the names
// ps may print for this account.
func Visible(scan Scan, me map[string]bool, procHidden func() (bool, error)) bool {
	pid1, other := false, false
	for _, l := range scan.Lines {
		if l.PID == 1 {
			pid1 = true
		}
		if !me[l.User] {
			other = true
		}
	}
	if !pid1 || !other {
		return false
	}
	if procHidden != nil {
		hidden, err := procHidden()
		if err != nil || hidden {
			return false
		}
	}
	return true
}

// CurrentUserNames is what ps can print as this account's user column.
func CurrentUserNames() map[string]bool {
	names := map[string]bool{strconv.Itoa(os.Geteuid()): true}
	if u, err := user.Current(); err == nil {
		names[u.Username] = true
	}
	return names
}

// ParseProcMounts reports whether /proc is mounted with hidepid set to
// anything but 0 (or with the invisible / noaccess forms). ok is false when
// no proc mount at /proc is found.
func ParseProcMounts(data []byte) (hidden, ok bool) {
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "/proc" || f[2] != "proc" {
			continue
		}
		ok, hidden = true, false
		for _, opt := range strings.Split(f[3], ",") {
			if v, set := strings.CutPrefix(opt, "hidepid="); set && v != "0" && v != "off" {
				hidden = true
			}
		}
	}
	return hidden, ok
}

// Launchers is what can start a listener after a gap, found by command line.
type Launchers struct {
	Any   bool            // one runs anywhere on the machine
	Roots map[string]bool // physical roots they belong to, as far as known
	// Procs lists, per launcher process, the roots it may belong to; empty
	// when its root cannot be told (a relative path).
	Procs [][]string
	// Parallel to Procs: each launcher's pid and parent pid, and whether it
	// was started by a relative path, so its root may be one not listed.
	PIDs, PPIDs []int
	Unknown     []bool
}

// launcherSuffixes count wherever they run.
var launcherSuffixes = []string{"/run-helper.sh", "/runsvc.sh", "/_update.sh", "/bin/RunnerService.js"}

var binVersioned = regexp.MustCompile(`/bin\.[^/]+/RunnerService\.js$`)

// relativeLauncher is a launcher token that is not an absolute path.
var relativeLauncher = regexp.MustCompile(`^(?:\./)?(?:[^/\s]+/)*(?:run-helper\.sh|runsvc\.sh|_update\.sh|bin(?:\.[^/]+)?/RunnerService\.js)$`)

// FindLaunchers looks for run-helper.sh, runsvc.sh, bin/RunnerService.js and
// _update.sh anywhere, and run.sh only from a known root or from a directory
// that holds bin/Runner.Listener (isRunnerDir).
func FindLaunchers(lines []PSLine, known map[string]bool, isRunnerDir func(string) bool) Launchers {
	out := Launchers{Roots: map[string]bool{}}
	for _, l := range lines {
		var roots []string
		found, unknown := false, false
		add := func(root string) {
			found = true
			key := physicalRoot(root)
			out.Any, out.Roots[key] = true, true
			roots = append(roots, key)
		}
		for _, suffix := range launcherSuffixes {
			for _, path := range pathsEndingIn(l.Args, suffix) {
				root := filepath.Dir(path)
				if suffix == "/bin/RunnerService.js" {
					root = filepath.Dir(root)
				}
				add(root)
			}
		}
		for _, path := range pathsEndingIn(l.Args, "/RunnerService.js") {
			if binVersioned.MatchString(path) {
				add(filepath.Dir(filepath.Dir(path)))
			}
		}
		// A launcher started by a relative path, as the service host starts
		// node with ./bin/RunnerService.js from the runner root: counted
		// anywhere, its root unknown.
		for _, token := range strings.Fields(l.Args) {
			if relativeLauncher.MatchString(token) {
				found, unknown, out.Any = true, true, true
			}
		}
		for _, path := range pathsEndingIn(l.Args, "/run.sh") {
			dir := filepath.Dir(path)
			if known[physicalRoot(dir)] || (isRunnerDir != nil && isRunnerDir(dir)) {
				add(dir)
			}
		}
		if found {
			out.Procs = append(out.Procs, roots)
			out.PIDs, out.PPIDs, out.Unknown = append(out.PIDs, l.PID), append(out.PPIDs, l.PPID), append(out.Unknown, unknown)
		}
	}
	return out
}

// pathsEndingIn returns every absolute path in args that ends in suffix and
// is followed by a space or the end. Paths may contain spaces, so each "/"
// that starts the args or follows a blank is a candidate start.
func pathsEndingIn(args, suffix string) []string {
	var out []string
	for from := 0; ; {
		i := strings.Index(args[from:], suffix)
		if i < 0 {
			return out
		}
		end := from + i + len(suffix)
		from = from + i + 1
		if end < len(args) && args[end] != ' ' && args[end] != '\t' {
			continue
		}
		for start := 0; start < end-len(suffix)+1; start++ {
			if args[start] == '/' && (start == 0 || args[start-1] == ' ' || args[start-1] == '\t') {
				out = append(out, filepath.Clean(args[start:end]))
			}
		}
	}
}

// HoldsListener reports whether dir/bin/Runner.Listener exists. Only a stat.
func HoldsListener(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, "bin", "Runner.Listener"))
	return err == nil && !info.IsDir()
}

// BootHash is the first 12 hex digits of the SHA-256 of the kernel boot id,
// or "" without one. The boot id itself never leaves the machine.
func BootHash() string {
	id, err := bootID()
	id = strings.TrimSpace(id)
	if err != nil || id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:6])
}

func itoa(n int) string { return strconv.Itoa(n) }

// Observed reports whether launcher i belongs to a root in observed and to
// none in held. A path with spaces gives several candidate roots, only one
// of them real, so one observed candidate is enough unless another is held
// (a managed root). A launcher started by a relative path takes its parent
// launcher's roots (the service host starts node with ./bin/RunnerService.js
// from runsvc.sh); one whose root still cannot be told is never observed.
func (l Launchers) Observed(i int, observed, held map[string]bool) bool {
	roots, unknown := l.Procs[i], l.Unknown[i]
	if unknown {
		for j, pid := range l.PIDs {
			if j != i && pid == l.PPIDs[i] && !l.Unknown[j] && len(l.Procs[j]) > 0 {
				roots, unknown = append(append([]string{}, roots...), l.Procs[j]...), false
				break
			}
		}
	}
	if unknown {
		return false
	}
	any := false
	for _, r := range roots {
		if held[r] {
			return false
		}
		any = any || observed[r]
	}
	return any
}

// CanManage excludes partial SCM and process snapshots. An unported scanner
// also lacks native Windows visibility and cannot authorize a mutation.
func (s Scan) CanManage() bool {
	return !s.Incomplete && (runtime.GOOS != "windows" || s.windowsVisible)
}
func managementProcesses(ctx context.Context) ([]Process, error) {
	if runtime.GOOS != "windows" {
		return ListProcesses(ctx)
	}
	scan, err := ScanProcesses(ctx)
	if err != nil {
		return nil, err
	}
	if !scan.CanManage() {
		return nil, errors.New("incomplete Windows runner discovery")
	}
	return scan.Processes, nil
}
