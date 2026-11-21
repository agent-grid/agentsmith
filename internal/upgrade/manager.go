package upgrade

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/service"
)

// Manager is the agent's service manager as loaded, not only as written.
type Manager interface {
	// Preflight checks the loaded service (design review F3): it must run this
	// binary as `agent run`, as the expected account with the expected
	// AGENTSMITH_HOME and HOME, stop with SIGTERM, leave children alone, and be
	// restarted by the manager. Any mismatch stops before a byte is replaced.
	Preflight(ctx context.Context) error
	// MainPID is the agent's main pid, 0 when not running.
	MainPID(ctx context.Context) (int, error)
	// Restart stops the agent gracefully and lets the manager start it again.
	// forced reports a stop the manager had to force.
	Restart(ctx context.Context, oldPID int) (forced bool, err error)
}

type control func(ctx context.Context, args ...string) ([]byte, error)

func command(binary string, prefix ...string) control {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, append(append([]string(nil), prefix...), args...)...)
		cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("%s %s failed", binary, strings.Join(args[:min(1, len(args))], " "))
		}
		return out, nil
	}
}

func fixHint(u *service.AgentUnit) string {
	if u.System {
		return fmt.Sprintf("sudo agentsmith service install agent --user %s", u.Account)
	}
	return "agentsmith service install agent"
}

// ---------------------------------------------------------------------------
// systemd

type systemdManager struct {
	unit *service.AgentUnit
	ctl  control
	// TimeoutStop is recorded at preflight: systemd forces a stop after it.
	TimeoutStop string
}

func newSystemd(u *service.AgentUnit, euid int) *systemdManager {
	var prefix []string
	switch {
	case u.System:
	case euid == 0:
		prefix = []string{"--user", "--machine=" + u.Account + "@"}
	default:
		prefix = []string{"--user"}
	}
	return &systemdManager{unit: u, ctl: command("/usr/bin/systemctl", prefix...)}
}

var systemdProps = []string{"LoadState", "KillMode", "ExecStart", "User", "ExecStop", "ExecStopPost", "NeedDaemonReload", "Environment", "KillSignal", "Restart", "TimeoutStopUSec", "MainPID", "EnvironmentFiles", "UnsetEnvironment"}

func (m *systemdManager) show(ctx context.Context, props ...string) (map[string]string, error) {
	args := []string{"show", m.unit.UnitName()}
	for _, p := range props {
		args = append(args, "-p", p)
	}
	out, err := m.ctl(ctx, args...)
	if err != nil {
		return nil, errors.New("could not read the agent service from systemd")
	}
	return parseShow(string(out)), nil
}

func parseShow(out string) map[string]string {
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			props[k] = v
		}
	}
	return props
}

// execArgv reads argv[]= from a systemctl show ExecStart value.
func execArgv(v string) []string {
	_, rest, ok := strings.Cut(v, "argv[]=")
	if !ok {
		return nil
	}
	rest, _, _ = strings.Cut(rest, " ;")
	return splitQuoted(rest)
}

// splitQuoted splits systemd's space-separated, optionally double-quoted
// words (Environment=, argv[]=).
func splitQuoted(s string) []string {
	var out []string
	var b strings.Builder
	inWord, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			i++
			b.WriteByte(s[i])
			inWord = true
		case c == '"':
			quoted = !quoted
			inWord = true
		case c == ' ' && !quoted:
			if inWord {
				out = append(out, b.String())
				b.Reset()
				inWord = false
			}
		default:
			b.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, b.String())
	}
	return out
}

func (m *systemdManager) Preflight(ctx context.Context) error {
	p, err := m.show(ctx, systemdProps...)
	if err != nil {
		return err
	}
	return checkSystemd(p, m.unit, &m.TimeoutStop)
}

func checkSystemd(p map[string]string, u *service.AgentUnit, timeout *string) error {
	fail := func(what string) error {
		return fmt.Errorf("the loaded agent service %s; run %s, then upgrade again", what, fixHint(u))
	}
	if p["LoadState"] != "loaded" {
		return fail("is not loaded")
	}
	if p["NeedDaemonReload"] != "no" {
		return fail("has a pending daemon-reload")
	}
	if p["KillMode"] != "process" {
		return fail("does not use KillMode=process, so a restart would stop runners")
	}
	if argv := execArgv(p["ExecStart"]); len(argv) != 3 || argv[0] != u.Binary || argv[1] != "agent" || argv[2] != "run" {
		return fail("does not run this binary as `agent run`")
	}
	if strings.TrimSpace(p["ExecStop"]) != "" || strings.TrimSpace(p["ExecStopPost"]) != "" {
		return fail("has an ExecStop or ExecStopPost")
	}
	if u.System && p["User"] != u.Account {
		return fail("runs as another account")
	}
	if !u.System && p["User"] != "" {
		return fail("sets User= in a user unit")
	}
	// An EnvironmentFile or UnsetEnvironment can change the effective
	// AGENTSMITH_HOME or HOME without changing Environment=, and systemctl
	// show does not resolve them. The unit `service install` writes has
	// neither, so any is refused (design review R2).
	if strings.TrimSpace(p["EnvironmentFiles"]) != "" || strings.TrimSpace(p["UnsetEnvironment"]) != "" {
		return fail("has an EnvironmentFile or UnsetEnvironment (from a drop-in), so its effective AGENTSMITH_HOME and HOME cannot be verified")
	}
	env := map[string]string{}
	for _, kv := range splitQuoted(p["Environment"]) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	if env["AGENTSMITH_HOME"] != u.Home || env["HOME"] != u.AccountHome {
		return fail("has a different AGENTSMITH_HOME or HOME")
	}
	if sig := p["KillSignal"]; sig != "15" && sig != "SIGTERM" {
		return fail("does not stop with SIGTERM")
	}
	if p["Restart"] != "always" {
		return fail("is not restarted by systemd (Restart=always)")
	}
	if timeout != nil {
		*timeout = p["TimeoutStopUSec"]
	}
	return nil
}

func (m *systemdManager) MainPID(ctx context.Context) (int, error) {
	p, err := m.show(ctx, "MainPID")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(p["MainPID"]))
}

func (m *systemdManager) Restart(ctx context.Context, oldPID int) (bool, error) {
	if _, err := m.ctl(ctx, "restart", m.unit.UnitName()); err != nil {
		return false, errors.New("systemctl restart failed")
	}
	return false, nil
}

// ---------------------------------------------------------------------------
// launchd

type launchdManager struct {
	unit        *service.AgentUnit
	ctl         control
	alive       func(pid int) bool
	sleep       func(time.Duration)
	stopTimeout time.Duration
}

func newLaunchd(u *service.AgentUnit, alive func(int) bool) *launchdManager {
	return &launchdManager{unit: u, ctl: command("/bin/launchctl"), alive: alive, sleep: time.Sleep, stopTimeout: 20 * time.Second}
}

func (m *launchdManager) target() string { return m.unit.Domain() + "/" + m.unit.Label() }

// launchdJob is what `launchctl print` shows of a loaded job.
type launchdJob struct {
	program    string
	arguments  []string
	username   string
	env        map[string]string
	properties []string
	pid        int
}

// parseLaunchctlPrint reads the top level of `launchctl print`. Only the
// block named exactly "environment" counts; "inherited environment" and
// "default environment" do not.
func parseLaunchctlPrint(out string) launchdJob {
	job := launchdJob{env: map[string]string{}}
	block := ""
	for _, raw := range strings.Split(out, "\n") {
		depth := len(raw) - len(strings.TrimLeft(raw, "\t"))
		line := strings.TrimSpace(raw)
		if block != "" {
			if line == "}" && depth == 1 {
				block = ""
				continue
			}
			if depth != 2 {
				continue
			}
			switch block {
			case "arguments":
				job.arguments = append(job.arguments, line)
			case "environment":
				if k, v, ok := strings.Cut(line, " => "); ok {
					job.env[k] = v
				}
			}
			continue
		}
		if depth != 1 {
			continue
		}
		k, v, ok := strings.Cut(line, " = ")
		if !ok {
			continue
		}
		switch k {
		case "program":
			job.program = v
		case "username":
			job.username = v
		case "pid":
			job.pid, _ = strconv.Atoi(v)
		case "properties":
			for _, p := range strings.Split(v, "|") {
				job.properties = append(job.properties, strings.TrimSpace(p))
			}
		case "arguments", "environment":
			if v == "{" {
				block = k
			}
		default:
			if v == "{" {
				block = "skip"
			}
		}
	}
	return job
}

func (m *launchdManager) print(ctx context.Context) (launchdJob, error) {
	out, err := m.ctl(ctx, "print", m.target())
	if err != nil {
		return launchdJob{}, errors.New("the agent service is not loaded in launchd")
	}
	return parseLaunchctlPrint(string(out)), nil
}

func (m *launchdManager) Preflight(ctx context.Context) error {
	job, err := m.print(ctx)
	if err != nil {
		return fmt.Errorf("%w; run %s, then upgrade again", err, fixHint(m.unit))
	}
	return checkLaunchd(job, m.unit)
}

func checkLaunchd(job launchdJob, u *service.AgentUnit) error {
	fail := func(what string) error {
		return fmt.Errorf("the loaded agent job %s; run %s, then upgrade again", what, fixHint(u))
	}
	want := u.Args()
	if job.program != "" && job.program != want[0] {
		return fail("runs another program")
	}
	if len(job.arguments) != len(want) {
		return fail("has other arguments")
	}
	for i := range want {
		if job.arguments[i] != want[i] {
			return fail("has other arguments")
		}
	}
	if u.System && job.username != u.Account {
		return fail("runs as another account")
	}
	if job.env["AGENTSMITH_HOME"] != u.Home || job.env["HOME"] != u.AccountHome {
		return fail("has a different AGENTSMITH_HOME or HOME")
	}
	keep, abandon := false, false
	for _, p := range job.properties {
		keep = keep || p == "keepalive"
		abandon = abandon || p == "abandon process group"
	}
	if !keep {
		return fail("is not kept alive by launchd")
	}
	// The plist on disk is not what launchd loaded: the loaded job itself
	// must leave the runners' process groups alone on a stop.
	if !abandon {
		return fail("does not abandon its process group, so a stop would kill runners")
	}
	return nil
}

func (m *launchdManager) MainPID(ctx context.Context) (int, error) {
	job, err := m.print(ctx)
	if err != nil {
		return 0, err
	}
	return job.pid, nil
}

// Restart sends SIGTERM and lets KeepAlive start the agent again. If the old
// process is still there after the stop timeout, kickstart -k forces it, and
// the caller reports the forced stop.
func (m *launchdManager) Restart(ctx context.Context, oldPID int) (bool, error) {
	if oldPID > 0 {
		if _, err := m.ctl(ctx, "kill", "SIGTERM", m.target()); err != nil {
			return false, errors.New("launchctl kill failed")
		}
		for waited := time.Duration(0); waited < m.stopTimeout; waited += 250 * time.Millisecond {
			if !m.alive(oldPID) {
				return false, nil
			}
			m.sleep(250 * time.Millisecond)
		}
	}
	if _, err := m.ctl(ctx, "kickstart", "-k", m.target()); err != nil {
		return oldPID > 0, errors.New("launchctl kickstart failed")
	}
	return oldPID > 0, nil
}
