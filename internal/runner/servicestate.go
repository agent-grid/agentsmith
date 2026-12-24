package runner

import (
	"context"
	"errors"
	"io"
	"log"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const (
	// serviceStateFor is how long one answer of the service manager is used.
	serviceStateFor = time.Minute
	// serviceStateBudget bounds all commands of one pass together.
	serviceStateBudget = 2 * time.Second
	// maxRunnerUnits caps the units asked about for one runner.
	maxRunnerUnits = 8
)

// ServiceStates reads whether the service of an observed runner without a
// listener is disabled (SPEC.md §3.2 "Stopped on purpose"). Read-only: it
// finds the service and asks launchd or systemd. The zero value is not usable; nil does nothing.
type ServiceStates struct {
	goos    string
	run     func(ctx context.Context, name string, args ...string) (string, error)
	units   func([]Local) map[string][]string // runnerUnits
	service func(root string) (name string, owner int, ok bool)
	// jobs reads all service definitions (runnerJobs), for a folder without a
	// service of its own name; nil finds none.
	jobs    func(context.Context) ([]folderJob, error)
	jobList *jobAnswer
	answers map[string]serviceAnswer
	warned  bool
	noJobs  bool // logged that jobs failed
}

type jobAnswer struct {
	jobs []folderJob // nil when they could not all be read
	at   time.Time
}

type serviceAnswer struct {
	out string // "" when the command failed
	at  time.Time
}

func NewServiceStates() *ServiceStates {
	return &ServiceStates{goos: runtime.GOOS, run: serviceQuery, units: runnerUnits, service: runnerServiceFile, jobs: runnerJobs}
}

// Fill sets ServiceState on the observed runners in local that have no
// listener. A listening runner is not asked about, so a healthy machine runs
// no command, and a managed one has no service: the keeper starts it. On
// Windows Snapshot already has the state from the service manager.
func (s *ServiceStates) Fill(ctx context.Context, now time.Time, local []Local) {
	if s == nil || s.goos != "darwin" && s.goos != "linux" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, serviceStateBudget)
	defer cancel()
	used := map[string]serviceAnswer{}
	var units map[string][]string
	looked := false
	jobsUsed := false
	folderJobsOf := func(i int) ([]folderJob, bool) {
		jobsUsed = true
		return jobsOfFolder(s.allJobs(ctx, now), local, i)
	}
	for i := range local {
		r := &local[i]
		if r.Managed || r.Listener || !KnownRoot(r.Root) {
			continue
		}
		if s.goos == "linux" {
			if !looked {
				units, looked = s.units(local), true
			}
			// The units whose own file runs from this root: only root writes
			// those, while a job can write .service.
			names := slices.Clone(units[r.RootHash])
			var own []string
			byFolder := len(names) == 0
			if byFolder {
				// A unit written by hand has any name.
				jobs, ok := folderJobsOf(i)
				if !ok {
					continue
				}
				for _, job := range jobs {
					own = append(own, job.name)
				}
				names = append(names, own...)
			}
			// The unit .service names is asked too: alone when the lookup has
			// nothing (as for a unit file it can't read), else it can only
			// keep the runner offline. Never one of another runner's root.
			if name, _, ok := s.service(r.Root); ok && !slices.Contains(names, name) && !unitListed(units, name) &&
				!(byFolder && s.unitOfOtherRunner(ctx, now, local, i, name)) {
				names = append(names, name)
			}
			r.ServiceState = s.systemdState(ctx, now, used, names, own)
			continue
		}
		// macOS: .service names the plist. Without one that can be read,
		// every job that runs from the folder.
		disabled := func(domain, label string) string {
			return parseLaunchdDisabled(s.ask(ctx, now, used, "/bin/launchctl", "print-disabled", domain), label)
		}
		if name, owner, ok := s.service(r.Root); ok {
			if domain, label := launchdRunnerJob(name, owner); label != "" {
				r.ServiceState = disabled(domain, label)
			}
		} else if jobs, ok := folderJobsOf(i); ok {
			for n, job := range jobs {
				if state := disabled(job.domain, job.name); n == 0 {
					r.ServiceState = state
				} else {
					r.ServiceState = mergeServiceState(r.ServiceState, state)
				}
			}
		}
	}
	// Answers nobody used this time are dropped, so a runner that ran since
	// is asked about afresh.
	s.answers = used
	if !jobsUsed {
		s.jobList = nil
	}
}

// unitOfOtherRunner: the unit name is one whose file names another known
// runner's root.
func (s *ServiceStates) unitOfOtherRunner(ctx context.Context, now time.Time, local []Local, i int, name string) bool {
	return slices.ContainsFunc(s.allJobs(ctx, now), func(job folderJob) bool {
		return job.name == name && namesOtherRunner(job, local, i)
	})
}

// allJobs is every service definition, read once a minute at most. When one
// can't be read there are none: it could be one more job of any folder.
func (s *ServiceStates) allJobs(ctx context.Context, now time.Time) []folderJob {
	if s.jobs == nil {
		return nil
	}
	if s.jobList != nil {
		if age := now.Sub(s.jobList.at); age >= 0 && age < serviceStateFor {
			return s.jobList.jobs
		}
	}
	jobs, err := s.jobs(ctx)
	if err != nil {
		jobs = nil
		if !s.noJobs {
			s.noJobs = true
			log.Printf("looking for runner services by folder: not every service file can be read, so none is used: %s", redact.String(err.Error()))
		}
	}
	s.jobList = &jobAnswer{jobs: jobs, at: now}
	return jobs
}

// systemdState asks about all units of one runner in one command. The runner
// is disabled only when every one of them is; one that can't be asked about,
// or gives no clear answer, leaves it not known. own are the units found by
// folder, which have any name.
func (s *ServiceStates) systemdState(ctx context.Context, now time.Time, used map[string]serviceAnswer, units []string, own []string) string {
	if len(units) == 0 || len(units) > maxRunnerUnits || slices.ContainsFunc(units, func(u string) bool {
		return systemdRunnerUnit(u) == "" && !(slices.Contains(own, u) && anySystemdUnit.MatchString(u))
	}) {
		return ""
	}
	args := append([]string{"show", "-p", "Id", "-p", "UnitFileState", "-p", "ActiveState"}, units...)
	return parseSystemdShow(s.ask(ctx, now, used, "/usr/bin/systemctl", args...), units)
}

func unitListed(units map[string][]string, name string) bool {
	for _, names := range units {
		if slices.Contains(names, name) {
			return true
		}
	}
	return false
}

func (s *ServiceStates) ask(ctx context.Context, now time.Time, used map[string]serviceAnswer, name string, args ...string) string {
	key := strings.Join(args, " ")
	if a, ok := used[key]; ok {
		return a.out
	}
	a, ok := s.answers[key]
	if age := now.Sub(a.at); !ok || age < 0 || age >= serviceStateFor {
		out, err := s.run(ctx, name, args...)
		if err != nil {
			out = ""
			if !s.warned {
				s.warned = true
				log.Printf("reading runner service state: %s", redact.String(err.Error()))
			}
		}
		a = serviceAnswer{out: out, at: now}
	}
	used[key] = a
	return a.out
}

// serviceQuery returns a command's stdout. An exit code alone is no error:
// the parsers take only the answers they know.
func serviceQuery(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin"}
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	var exit *exec.ExitError
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && !errors.As(err, &exit) {
		return "", err
	}
	return string(out), nil
}

// runnerServiceFile reads <root>/.service, which the runner's svc.sh writes:
// the unit's name on Linux, the plist's path on macOS. owner is the account
// that installed the service. A job of the runner could rewrite the file, so
// its content only ever picks which runner service is asked about.
func runnerServiceFile(root string) (name string, owner int, ok bool) {
	file, err := openRunnerIdentity(filepath.Join(root, ".service"))
	if err != nil {
		return "", 0, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<10 {
		return "", 0, false
	}
	data, err := io.ReadAll(io.LimitReader(file, 4<<10))
	if err != nil {
		return "", 0, false
	}
	owner, ok = fileOwner(info)
	return strings.TrimSpace(string(data)), owner, ok
}

var systemdUnitName = regexp.MustCompile(`^actions\.runner\.[A-Za-z0-9_.@:\\-]{1,220}\.service$`)

// systemdRunnerUnit is name when it is a runner's systemd unit, else "".
func systemdRunnerUnit(name string) string {
	if !systemdUnitName.MatchString(name) {
		return ""
	}
	return name
}

// launchdRunnerJob is the launchd domain and label of a runner's plist, ""
// when the path is not one. A LaunchAgent's disabled flag is kept per user;
// user/<uid> reads it also while that user is not logged in.
func launchdRunnerJob(plist string, owner int) (domain, label string) {
	if !path.IsAbs(plist) || path.Clean(plist) != plist {
		return "", ""
	}
	dir, file := path.Split(plist)
	label, ok := strings.CutSuffix(file, ".plist")
	if !ok || !strings.HasPrefix(label, runnerServicePrefix) {
		return "", ""
	}
	switch {
	case dir == "/Library/LaunchDaemons/":
		return "system", label
	case dir != "/Library/LaunchAgents/" && strings.HasSuffix(dir, "/Library/LaunchAgents/"):
		return "user/" + strconv.Itoa(owner), label
	}
	return "", ""
}

// parseSystemdShow reads `systemctl show -p Id -p UnitFileState -p
// ActiveState <units>`, one block per unit, and merges the units' states. A
// unit without a block of its own is not known.
func parseSystemdShow(out string, units []string) string {
	states := map[string]string{}
	for block := range strings.SplitSeq(out, "\n\n") {
		var id, file, active string
		for line := range strings.Lines(block) {
			switch key, value, _ := strings.Cut(strings.TrimSpace(line), "="); key {
			case "Id":
				id = value
			case "UnitFileState":
				file = value
			case "ActiveState":
				active = value
			}
		}
		states[id] = systemdUnitState(file, active)
	}
	merged := ""
	for i, unit := range units {
		if i == 0 {
			merged = states[unit]
		} else {
			merged = mergeServiceState(merged, states[unit])
		}
	}
	return merged
}

// systemdUnitState: a disabled unit counts only while it is inactive. One that
// failed went down by itself, and one still active is being restarted or
// updated. Any other state (masked, static, none for a missing unit …) is not
// known.
func systemdUnitState(file, active string) string {
	switch file {
	case "disabled":
		if active == "inactive" {
			return api.ServiceDisabled
		}
	case "enabled", "enabled-runtime":
		return api.ServiceEnabled
	}
	return ""
}

// parseLaunchdDisabled looks label up in `launchctl print-disabled <domain>`.
// The list holds what was ever enabled or disabled by hand, as disabled or
// enabled (true or false before macOS 13); a job not in it is enabled.
func parseLaunchdDisabled(out, label string) string {
	_, list, ok := strings.Cut(out, "disabled services = {")
	if !ok {
		return ""
	}
	list, _, ok = strings.Cut(list, "}")
	if !ok {
		return ""
	}
	for line := range strings.Lines(list) {
		name, value, ok := strings.Cut(strings.TrimSpace(line), " => ")
		if !ok || name != `"`+label+`"` {
			continue
		}
		switch value {
		case "disabled", "true":
			return api.ServiceDisabled
		case "enabled", "false":
			return api.ServiceEnabled
		}
		return ""
	}
	return api.ServiceEnabled
}

// mergeServiceState is the state of a runner with two services: disabled only
// when both are, so an old, disabled one never hides a fault of the other.
func mergeServiceState(a, b string) string {
	if a == b {
		return a
	}
	if a == api.ServiceEnabled || b == api.ServiceEnabled {
		return api.ServiceEnabled
	}
	return ""
}
