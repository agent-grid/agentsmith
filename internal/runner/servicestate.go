package runner

import (
	"context"
	"errors"
	"io"
	"log"
	"maps"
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
)

// ServiceStates reads whether the service of an observed runner without a
// listener is disabled (SPEC.md §3.2 "Stopped on purpose"). Read-only: it
// finds the service and asks launchd or systemd. The zero value is not usable; nil does nothing.
type ServiceStates struct {
	goos    string
	run     func(ctx context.Context, name string, args ...string) (string, error)
	units   func([]Local) map[string]string // SystemdUnits: RootHash to unit
	service func(root string) (name string, owner int, ok bool)
	answers map[string]serviceAnswer
	warned  bool
}

type serviceAnswer struct {
	out string // "" when the command failed
	at  time.Time
}

func NewServiceStates() *ServiceStates {
	return &ServiceStates{goos: runtime.GOOS, run: serviceQuery, units: SystemdUnits, service: runnerServiceFile}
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
	var units map[string]string
	looked := false
	for i := range local {
		r := &local[i]
		if r.Managed || r.Listener || !KnownRoot(r.Root) {
			continue
		}
		if s.goos == "linux" {
			if !looked {
				units, looked = s.units(local), true
			}
			// The unit whose own file runs from this root comes first: only
			// root writes unit files, while a job can write .service. That
			// file is the fallback, for a unit the lookup can't read (a
			// masked one is a link to /dev/null), and never names a unit
			// that runs from another runner's root.
			unit := units[r.RootHash]
			if unit == "" {
				if name, _, ok := s.service(r.Root); ok && !slices.Contains(slices.Collect(maps.Values(units)), name) {
					unit = name
				}
			}
			if unit = systemdRunnerUnit(unit); unit != "" {
				r.ServiceState = parseSystemdShow(s.ask(ctx, now, used, "/usr/bin/systemctl", "show", "-p", "UnitFileState", "-p", "ActiveState", unit))
			}
			continue
		}
		// macOS has only .service, which names the plist.
		name, owner, ok := s.service(r.Root)
		if !ok {
			continue
		}
		if domain, label := launchdRunnerJob(name, owner); label != "" {
			r.ServiceState = parseLaunchdDisabled(s.ask(ctx, now, used, "/bin/launchctl", "print-disabled", domain), label)
		}
	}
	// Answers nobody used this time are dropped, so a runner that ran since
	// is asked about afresh.
	s.answers = used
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

// parseSystemdShow reads `systemctl show -p UnitFileState -p ActiveState
// <unit>`. A disabled unit counts only while it is inactive: one that failed
// went down by itself, and one still active is being restarted or updated.
// Any other state (static, linked, none for a missing unit …) is not known.
func parseSystemdShow(out string) string {
	var file, active string
	for line := range strings.Lines(out) {
		switch key, value, _ := strings.Cut(strings.TrimSpace(line), "="); key {
		case "UnitFileState":
			file = value
		case "ActiveState":
			active = value
		}
	}
	switch file {
	case "disabled", "masked", "masked-runtime":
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
// when both are, so a second, enabled one never hides a fault.
func mergeServiceState(a, b string) string {
	if a == b {
		return a
	}
	if a == api.ServiceEnabled || b == api.ServiceEnabled {
		return api.ServiceEnabled
	}
	return ""
}
