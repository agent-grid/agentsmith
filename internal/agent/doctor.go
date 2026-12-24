package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/stats"
)

// githubProbeURL answers without a token and does not count against the
// anonymous rate limit.
const githubProbeURL = "https://api.github.com/rate_limit"

// doctor holds every input of `agentsmith doctor`, so tests can fake them.
// The Windows service path is read-only and uses the credential GET.
// The existing Unix path sends a heartbeat with host facts, no samples and
// runners_ok=false, so the server keeps the runner set it has.
type doctor struct {
	skipAgentState bool
	home           string
	executable     func() (string, error)
	lookPath       func(string) (string, error)
	service        func(context.Context) service.Probe
	agentRunning   func(home string) bool
	client         client
	host           func(context.Context) api.Host
	list           func(context.Context) ([]runner.Process, error)
	alive          func(context.Context, string) (bool, error)
	github         func(context.Context) (int, error)
	now            func() time.Time
	services       serviceStates // nil asks nothing (on Windows discovery has it)

	remoteAgentChecks func() (api.DoctorReport, error)
	readOnlyServer    bool
}

func DoctorMain(args []string) error {
	elevated, err := config.ElevatedWindows()
	if err != nil {
		return err
	}
	var home string
	if !elevated {
		home, err = config.Home()
		if err != nil {
			return err
		}
	}
	d := doctor{
		home: home, skipAgentState: elevated, executable: os.Executable, lookPath: exec.LookPath,
		service:      func(ctx context.Context) service.Probe { return service.ProbeService(ctx, "agent") },
		agentRunning: agentLockHeld, client: newClient(), host: stats.Host,
		list: runner.ListProcesses, alive: runner.ManagedAlive, github: probeGitHub, now: time.Now, services: runner.NewServiceStates(),
	}
	if elevated {
		d.remoteAgentChecks = runner.DoctorViaAdminPipe
	}
	return d.main(context.Background(), args, osStreams())
}

func (d doctor) main(ctx context.Context, args []string, std streams) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print one JSON object")
	if err := cliutil.Parse(flags, args, std.stdout, std.stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("usage: agentsmith doctor [--json]")
	}
	report := d.run(ctx)
	if *asJSON {
		if err := cliutil.WriteJSON(std.stdout, report); err != nil {
			return err
		}
	} else {
		PrintReport(std.stdout, report)
	}
	return ReportError(report)
}

// ReportError is the exit status of a doctor report: exit 6 when a check
// failed. The report itself is already on stdout.
func ReportError(report api.DoctorReport) error {
	failed := 0
	for _, c := range report.Checks {
		if c.Status == api.CheckFail {
			failed++
		}
	}
	if failed == 0 {
		return nil
	}
	return cliutil.MarkReported(cliutil.Errorf(cliutil.CheckFailed, "doctor: %d check(s) failed; apply the fix lines above, then run doctor again", failed))
}

// PrintReport writes a doctor report as an aligned table with fix lines.
func PrintReport(w io.Writer, report api.DoctorReport) {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, c := range report.Checks {
		fmt.Fprintf(table, "%s\t%s\t%s\n", c.Status, c.Name, c.Message)
		if c.Fix != "" {
			fmt.Fprintf(table, "\t\tfix: %s\n", c.Fix)
		}
	}
	_ = table.Flush()
}

type checks []api.DoctorCheck

func (c *checks) add(name, status, message, fix string) {
	if status == api.CheckOK {
		fix = ""
	}
	*c = append(*c, api.DoctorCheck{Name: name, Status: status, Message: message, Fix: fix})
}

func (d doctor) add(out *checks, name, status, message, fix string) {
	if d.readOnlyServer || runtime.GOOS == "windows" {
		if fixed, allowed := runner.DoctorFixForOperator(name, status); allowed {
			fix = fixed
		} else if d.readOnlyServer {
			fix = ""
		}
	}
	out.add(name, status, message, fix)
}

func (d doctor) run(ctx context.Context) api.DoctorReport {
	var out checks
	d.checkBinary(&out)
	if d.skipAgentState {
		d.checkService(ctx, &out)
		if d.remoteAgentChecks == nil {
			d.add(&out, "agent.pipe", api.CheckFail, "agent doctor checks are unavailable", "start the agentsmith-agent service and retry from a local elevated prompt")
		} else if report, err := d.remoteAgentChecks(); err != nil {
			d.add(&out, "agent.pipe", api.CheckFail, err.Error(), "start the agentsmith-agent service and retry from a local elevated prompt")
		} else {
			trusted, err := runner.DoctorReportForOperator(report)
			if err != nil {
				d.add(&out, "agent.pipe", api.CheckFail, "invalid agent doctor report", "check the agent service and client versions")
			} else {
				out = append(out, trusted.Checks...)
			}
		}
	} else {
		cfg, enrolled := d.checkInstall(&out)
		d.checkService(ctx, &out)
		if enrolled {
			d.checkServer(ctx, &out, cfg)
		}
		d.checkRunners(ctx, &out, cfg)
	}
	d.checkGitHub(ctx, &out)
	report := api.DoctorReport{OK: true, Checks: out}
	for _, c := range out {
		if c.Status == api.CheckFail {
			report.OK = false
		}
	}
	return report
}

func (d doctor) checkBinary(out *checks) {
	const name = "install.binary"
	self, err := d.executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		installer := "install.sh"
		if runtime.GOOS == "windows" {
			installer = "install.ps1"
		}
		d.add(out, name, api.CheckWarn, "agentsmith "+api.Version+"; cannot resolve this binary's path", "reinstall with "+installer)
		return
	}
	msg := fmt.Sprintf("agentsmith %s at %s", api.Version, self)
	onPath, err := d.lookPath("agentsmith")
	if err != nil {
		d.add(out, name, api.CheckWarn, msg+"; agentsmith is not on PATH", pathFix(runtime.GOOS, filepath.Dir(self)))
		return
	}
	if resolved, err := filepath.EvalSymlinks(onPath); err == nil && resolved != self {
		d.add(out, name, api.CheckWarn, msg+"; PATH runs "+resolved+" instead",
			"remove the other copy, or run "+pathFix(runtime.GOOS, filepath.Dir(self)))
		return
	}
	d.add(out, name, api.CheckOK, msg, "")
}

func pathFix(goos, dir string) string {
	if goos == "windows" {
		return "$env:Path = " + powerShellQuote(dir+";") + " + $env:Path"
	}
	return "export PATH=" + cliutil.ShellQuote(dir) + `:"$PATH"`
}

func powerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// checkInstall checks the agent home and agent.json modes and enrollment.
func (d doctor) checkInstall(out *checks) (config.Config, bool) {
	fi, err := os.Lstat(d.home)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d.add(out, "install.home", api.CheckFail, d.home+" does not exist; this machine is not enrolled", joinHintFix)
		d.add(out, "install.config", api.CheckFail, "no agent.json", joinHintFix)
		return config.Config{}, false
	case err != nil:
		d.add(out, "install.home", api.CheckFail, "cannot read "+d.home+": "+errors.Unwrap(err).Error(), "check the permissions of "+filepath.Dir(d.home))
		return config.Config{}, false
	case !fi.IsDir():
		d.add(out, "install.home", api.CheckFail, d.home+" is not a directory", "move it aside, then enroll again with `agentsmith join`")
		return config.Config{}, false
	case runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700:
		d.add(out, "install.home", api.CheckFail, fmt.Sprintf("%s has mode %04o, want 0700", d.home, fi.Mode().Perm()), "chmod 700 "+cliutil.ShellQuote(d.home))
	default:
		message := d.home + " (0700)"
		if runtime.GOOS == "windows" {
			message = d.home + " (Windows protection checked when loading agent config)"
		}
		d.add(out, "install.home", api.CheckOK, message, "")
	}

	cfg, err := config.Load(d.home)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d.add(out, "install.config", api.CheckFail, "no agent.json; this machine is not enrolled", joinHintFix)
		return cfg, false
	case err != nil:
		file := filepath.Join(d.home, "agent.json")
		if d.readOnlyServer {
			d.add(out, "install.config", api.CheckFail, "agent config is unreadable or invalid", "check agent state protection or enroll again")
			return config.Config{}, false
		}
		d.add(out, "install.config", api.CheckFail, file+": "+err.Error(), "chmod 600 "+cliutil.ShellQuote(file)+" (or enroll again with `agentsmith join`)")
		return cfg, false
	}
	if err := checkEnrollment(cfg); err != nil {
		d.add(out, "install.config", api.CheckFail, cliutil.Line(err), joinHintFix)
		return cfg, false
	}
	d.add(out, "install.config", api.CheckOK, "enrolled as machine "+cfg.MachineID+" with "+cfg.ServerURL, "")
	return cfg, true
}

const joinHintFix = "create a join token on the server (`agentsmith server token create`), then pipe it to `agentsmith join <server-url> -`"

func (d doctor) checkService(ctx context.Context, out *checks) {
	const name = "service"
	p := d.service(ctx)
	running := !d.skipAgentState && d.agentRunning(d.home)
	install := "agentsmith service install agent (with sudo for a system service)"
	if p.Manager == "scm" {
		install = "run agentsmith service install agent in an elevated PowerShell"
	}
	switch {
	case p.Manager == "":
		if running {
			d.add(out, name, api.CheckWarn, "an agent is running; service management is not supported on this OS", "keep the agent running with your own supervisor")
		} else {
			d.add(out, name, api.CheckFail, "no agent is running; service management is not supported on this OS", "run `agentsmith agent run` under your own supervisor")
		}
	case !p.Installed && running:
		d.add(out, name, api.CheckWarn, "an agent is running, but no "+p.Manager+" service "+p.Name+" is installed; it stops at logout or reboot", install)
	case !p.Installed:
		d.add(out, name, api.CheckFail, "no "+p.Manager+" service "+p.Name+" is installed and no agent is running", install)
	case p.Running || running:
		d.add(out, name, api.CheckOK, fmt.Sprintf("%s %s service %s is running", p.Manager, scopeName(p), p.Name), "")
	default:
		msg := fmt.Sprintf("%s %s service %s is installed but not running", p.Manager, scopeName(p), p.Name)
		if p.Detail != "" {
			msg += " (" + p.Detail + ")"
		}
		d.add(out, name, api.CheckFail, msg, p.RestartHint()+"; logs: "+logHint(p, d.home))
	}
}

func scopeName(p service.Probe) string {
	if p.System {
		return "system"
	}
	return "user"
}

func (d doctor) checkServer(ctx context.Context, out *checks, cfg config.Config) {
	base, err := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	if err != nil {
		return
	}
	if _, err := d.client.request(ctx, base, "/healthz", "", nil, nil); err != nil {
		d.add(out, "server.health", api.CheckFail, "cannot reach "+base.String()+"/healthz",
			"check that the server runs (`agentsmith service status server` on its host) and that this machine can reach "+base.Host)
		return
	}
	d.add(out, "server.health", api.CheckOK, base.String()+" is reachable", "")

	// The service uses the read-only credential endpoint; the existing direct
	// path retains its heartbeat diagnostic with no samples or runner snapshot.
	var status int
	requestName := "heartbeat"
	if d.readOnlyServer {
		requestName = "credential check"
		status, err = d.client.request(ctx, base, "/api/agent/v1/credential", cfg.AgentToken, nil, nil)
	} else {
		beat := api.Heartbeat{SentAt: d.now().UTC(), Host: hostForWire(d.host(ctx)), Samples: []api.Sample{}, Runners: []api.RunnerState{}}
		var reply api.HeartbeatResponse
		status, err = d.client.request(ctx, base, "/api/agent/v1/heartbeat", cfg.AgentToken, beat, &reply)
	}
	switch {
	case err == nil:
		d.add(out, "server.auth", api.CheckOK, "the server accepted this machine's credential (machine "+cfg.MachineID+")", "")
	case status == http.StatusUnauthorized:
		d.add(out, "server.auth", api.CheckFail, "the server refused this machine's credential (revoked or unknown)", joinHintFix)
	case status == 0:
		d.add(out, "server.auth", api.CheckFail, "the "+requestName+" did not reach the server", "check the network path to "+base.Host+" and retry")
	default:
		d.add(out, "server.auth", api.CheckFail, fmt.Sprintf("the server answered the %s with HTTP %d", requestName, status), "check the server log on its host")
	}
}

func (d doctor) checkRunners(ctx context.Context, out *checks, cfg config.Config) {
	processes, err := d.list(ctx)
	if errors.Is(err, platform.ErrNotOnWindows) {
		if d.readOnlyServer || runtime.GOOS == "windows" {
			d.add(out, "runners.discovery", api.CheckFail, "runner discovery is unavailable", "")
			return
		}
		d.add(out, "runners.discovery", api.CheckFail, "runner discovery is not supported on Windows yet", "")
		return
	}
	if err != nil {
		if d.readOnlyServer || runtime.GOOS == "windows" {
			d.add(out, "runners.discovery", api.CheckFail, "runner process or service discovery failed, is busy or timed out", "")
			return
		}
		d.add(out, "runners.discovery", api.CheckFail, "runner discovery failed: `ps` did not run", "make sure ps is on PATH for this user")
		return
	}
	local := runner.Snapshot(d.home, cfg, processes)
	if d.services != nil {
		d.services.Fill(ctx, d.now(), local)
	}
	managed := 0
	for _, r := range local {
		if r.Managed {
			managed++
		}
	}
	msg := fmt.Sprintf("%d runner(s): %d managed, %d observed", len(local), managed, len(local)-managed)
	d.add(out, "runners.discovery", api.CheckOK, msg, "")
	for _, r := range local {
		if !r.Managed {
			name := r.Name
			if name == "" {
				name = r.RootHash
			}
			d.observedRunner(out, "runner:"+printableName(name), r)
			continue
		}
		// The configured name, which is also the directory under runners/
		// (validated by runner.ManagedRoot), not the .runner file's name:
		// a job can rewrite that file.
		name := filepath.Base(r.Root)
		d.managedRunner(ctx, out, "runner:"+name, name, r)
	}
}

// observedRunner reports a runner the agent did not create. Never touches it.
func (d doctor) observedRunner(out *checks, check string, r runner.Local) {
	state := runner.ToAPI([]runner.Local{r})[0].State
	if r.StoppedOnPurpose() {
		state = "stopped on purpose (service disabled)"
	}
	if !runner.KnownRoot(r.Root) {
		d.add(out, check, api.CheckWarn, "flagged observed runner (read-only), "+state+", root unknown",
			"inspect runner services and processes on this machine; restore a readable runner image path or service configuration")
		return
	}
	if r.Name == "" {
		d.add(out, check, api.CheckWarn, "observed (read-only), "+state+", name unknown",
			"map it: agentsmith runner observe "+cliutil.ShellQuote(r.Root)+" --name NAME [--repo owner/repo]")
		return
	}
	d.add(out, check, api.CheckOK, "observed (read-only), "+state+scopeSuffix(r), "")
}

func (d doctor) managedRunner(ctx context.Context, out *checks, check, name string, r runner.Local) {
	switch {
	case r.Removing:
		d.add(out, check, api.CheckWarn, "managed, marked for removal", "finish it: agentsmith runner remove "+cliutil.ShellQuote(name))
		return
	case r.Listener:
		state := "online"
		if r.Busy {
			state = "busy"
		}
		d.add(out, check, api.CheckOK, "managed, "+state+scopeSuffix(r), "")
		return
	}
	if fi, err := os.Lstat(r.Root); err != nil || !fi.IsDir() {
		d.add(out, check, api.CheckFail, "managed, but its directory "+r.Root+" is missing",
			"drop the entry: agentsmith runner remove "+cliutil.ShellQuote(name)+" --force, then add a new runner")
		return
	}
	alive, err := d.alive(ctx, r.Root)
	log := filepath.Join(r.Root, "agentsmith-run.log")
	switch {
	case err != nil:
		d.add(out, check, api.CheckFail, "managed, offline; its recorded process could not be verified", "see "+cliutil.ShellQuote(log))
	case alive:
		message := "managed, run.sh is running but the listener is not connected yet"
		if d.readOnlyServer || runtime.GOOS == "windows" {
			message = "managed, runner process is running but the listener is not connected yet"
		}
		d.add(out, check, api.CheckWarn, message,
			"wait a minute (the runner retries and self-updates); if it persists see "+cliutil.ShellQuote(log))
	default:
		d.add(out, check, api.CheckFail, "managed, offline",
			"make sure the agent service runs (it restarts managed runners within 10 s); see "+cliutil.ShellQuote(log))
	}
}

func scopeSuffix(r runner.Local) string {
	if r.Scope == "" {
		return ""
	}
	return " for " + printableName(r.Scope)
}

func printableName(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}

func (d doctor) checkGitHub(ctx context.Context, out *checks) {
	const name = "github.api"
	status, err := d.github(ctx)
	switch {
	case err != nil:
		d.add(out, name, api.CheckFail, "cannot reach api.github.com over HTTPS",
			"allow outbound HTTPS to api.github.com and github.com (behind a proxy, set HTTPS_PROXY)")
	case status >= 500:
		d.add(out, name, api.CheckWarn, fmt.Sprintf("api.github.com answered HTTP %d", status), "retry later; see https://www.githubstatus.com")
	default:
		d.add(out, name, api.CheckOK, "api.github.com is reachable over HTTPS", "")
	}
}

// probeGitHub makes one anonymous HTTPS request to the GitHub API.
func probeGitHub(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubProbeURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// agentLockHeld reports whether a running agent holds <home>/.agent.lock.
// It opens the lock read-only and never creates it; a shared probe lock is
// released at once.
func agentLockHeld(home string) bool {
	f, err := platform.OpenNoFollow(filepath.Join(home, ".agent.lock"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := platform.Lock(f, true, true); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	_ = platform.Unlock(f)
	return false
}

// logHint is where the service logs, quoted when it is a path.
func logHint(p service.Probe, home string) string {
	if p.Manager == "scm" {
		return powerShellQuote(p.LogHint(home))
	}
	if p.Manager == "launchd" {
		return cliutil.ShellQuote(p.LogHint(home))
	}
	return p.LogHint(home)
}
