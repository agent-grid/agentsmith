package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/agent/provision"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/stats"
	"github.com/agent-grid/agentsmith/internal/version"
)

// streams carries the process streams so commands can be tested.
type streams struct {
	stdin    io.Reader
	stdinTTY bool
	stdout   io.Writer
	stderr   io.Writer
}

func osStreams() streams {
	return streams{stdin: os.Stdin, stdinTTY: cliutil.IsTerminal(os.Stdin), stdout: os.Stdout, stderr: os.Stderr}
}

const joinHint = "run `agentsmith join <server-url> -` with a join token on stdin (create one with `agentsmith server token create`)"

// isHelp reports a bare help request (-h, --help, help).
func isHelp(args []string) bool {
	return len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help")
}

func Main(args []string) error {
	if isHelp(args) {
		fmt.Println("usage: agentsmith agent [run]   # run the agent in the foreground (the service does this)")
		fmt.Println("       agentsmith agent undrain # back in service without the server")
		fmt.Println("       sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO   # runner orders this machine accepts")
		fmt.Println("       agentsmith agent provision list")
		return flag.ErrHelp
	}
	if len(args) > 0 && args[0] == "provision" {
		return provision.Command(args[1:], os.Stdout)
	}
	if len(args) > 0 && args[0] == "undrain" {
		home, err := config.Home()
		if err != nil {
			return cliutil.Errorf(cliutil.Failure, "%v", err)
		}
		if runtime.GOOS == "windows" {
			if len(args) != 1 {
				return cliutil.Usagef("usage: agentsmith agent undrain")
			}
			r, err := runner.AdminCall(context.Background(), runner.AdminRequest{Op: "undrain"})
			if err == nil {
				fmt.Fprint(os.Stdout, r.Output)
			}
			return err
		}
		return undrain(home, args[1:], os.Stdout)
	}
	if len(args) != 0 && (len(args) != 1 || args[0] != "run") {
		return cliutil.Usagef("usage: agentsmith agent [run]")
	}
	home, err := config.Home()
	if err != nil {
		return err
	}
	if err := runner.ProtectAgentProcess(); err != nil {
		return fmt.Errorf("protect agent process: %w", err)
	}
	adminCtx, closeAdmin := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer closeAdmin()
	servingAdmin, err := runner.ServeAdmin(adminCtx, func(ctx context.Context, q runner.AdminRequest) (runner.AdminReply, error) {
		return dispatchAdmin(ctx, home, q)
	})
	if err != nil {
		return err
	}
	if servingAdmin {
		for {
			_, _, err := config.LoadVersion(home)
			if !errors.Is(err, os.ErrNotExist) {
				break
			}
			select {
			case <-adminCtx.Done():
				return nil
			case <-time.After(time.Second):
			}
		}
	}
	// Refuse agent state another account could change: the agent and its
	// keeper act on it with this process's privileges.
	if err := config.SystemTrust().CheckPath(home); errors.Is(err, os.ErrNotExist) {
		return errors.New("agent is not enrolled; run agentsmith join")
	} else if err != nil {
		return fmt.Errorf("unsafe agent home: %w", err)
	}
	cfg, cfgFile, err := config.LoadVersion(home)
	if err != nil {
		return loadError(home, err)
	}
	if err := checkEnrollment(cfg); err != nil {
		return err
	}
	lock, err := config.Lock(home, "agent", true)
	if err != nil {
		return fmt.Errorf("%w; another agent already runs for %s (check `agentsmith doctor`)", err, home)
	}
	defer lock.Close()

	// SIGTERM cancels ctx. A keeper pass in flight still finishes: once a
	// wrapper has started, its pid record is written whatever ctx says, and the
	// loop returns only between ticks.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	now := time.Now()
	loop := agentLoop{
		home: home, cfg: cfg, cfgFile: cfgFile, sample: stats.New(ctx, home).Sample, list: runner.ListProcesses,
		scan: runner.ScanProcesses, keeper: runner.NewKeeper(), drainer: runner.NewDrainer(), boot: runner.BootHash(),
		client: newClient(), started: now, loadAllow: provision.Load,
	}
	if !runner.Privileged() {
		// A root agent only watches runners (SPEC.md §4); it takes no orders.
		exec, err := provision.NewExecutor(ctx, provision.Machine{
			Home: home, Add: func(ctx context.Context, home string, spec api.RunnerSpec, indexes []int, token string, out io.Writer) ([]api.AddedRunner, error) {
				return runner.Add(ctx, home, spec, indexes, token, "", out)
			},
			Remove: runner.RemoveIdle, Busy: runner.ErrRunnerBusy, RunnerID: runner.RegisteredID,
			Managed: func() int {
				cfg, err := config.Load(home)
				if err != nil {
					return provision.MaxManaged // unknown: refuse adds
				}
				return len(cfg.Managed)
			},
			Draining: func() bool {
				cfg, err := config.Load(home)
				return err != nil || cfg.Draining()
			},
			Root:  runner.Privileged,
			Allow: provision.Load,
			Roles: provision.LoadRoles,
			Now:   time.Now,
		})
		if err != nil {
			log.Printf("provision orders disabled: %v", err)
		} else {
			loop.prov = exec
		}
	}
	// agent.state is written at start, before the first heartbeat.
	loop.setState(now, config.ServerState{State: config.StateStarting})
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		loop.tick(ctx, time.Now())
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// loadError explains an agent.json load failure with an exit code.
func loadError(home string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.NotConfigured, "this machine is not enrolled (no agent.json in %s); %s", home, joinHint)
	}
	return fmt.Errorf("%s/agent.json: %w; fix it with `chmod 600 %s/agent.json`, or re-enroll", home, err, home)
}

// enrollError maps an enroll failure to an exit code and a next step.
func enrollError(server string, status int, err error) error {
	switch {
	case status == 0:
		return cliutil.Errorf(cliutil.Unreachable, "cannot reach the server at %s: check the URL, that the server runs, and that this machine can reach it", server)
	case status == http.StatusUnauthorized:
		return cliutil.Errorf(cliutil.AuthRefused, "the server refused the join token (invalid, expired or used up); create a new one with `agentsmith server token create`")
	case status == http.StatusForbidden:
		return cliutil.Errorf(cliutil.AuthRefused, "the server refused this join token (HTTP 403); create a new one with `agentsmith server token create`")
	case status == http.StatusBadGateway:
		return errors.New("the server could not get a runner registration token from GitHub (HTTP 502); check the server's GitHub token and retry, the join token was not used")
	}
	return fmt.Errorf("enroll: %w", err)
}

func StatusMain(args []string) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	return status(context.Background(), home, args, osStreams(), newClient(), runner.ListProcesses)
}

func status(ctx context.Context, home string, args []string, std streams, c client, list func(context.Context) ([]runner.Process, error)) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print one JSON object")
	if err := cliutil.Parse(flags, args, std.stdout, std.stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("usage: agentsmith status [--json]")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return loadError(home, err)
	}
	if err := checkEnrollment(cfg); err != nil {
		return err
	}
	base, _ := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	result := api.StatusResult{ServerURL: base.String(), MachineID: cfg.MachineID, DisplayName: cfg.DisplayName, Runners: []api.LocalRunner{}}
	_, healthErr := c.request(ctx, base, "/healthz", "", nil, nil)
	result.ServerReachable = healthErr == nil
	processes, listErr := list(ctx)
	var local []runner.Local
	if listErr == nil {
		result.RunnersOK = true
		local = runner.Snapshot(home, cfg, processes)
		result.Runners = runner.ToAPI(local)
	}

	var failure error
	switch {
	case healthErr != nil:
		failure = cliutil.Errorf(cliutil.Unreachable, "cannot reach the server at %s: check that it runs and is reachable from this machine (`agentsmith doctor` shows more)", base)
	case listErr != nil:
		failure = errors.New("runner discovery failed: `ps` did not run; check that ps is on PATH")
	}
	if *asJSON {
		if err := cliutil.WriteJSON(std.stdout, result); err != nil {
			return err
		}
		return cliutil.MarkReported(failure)
	}
	fmt.Fprintf(std.stdout, "Server: %s\nMachine: %s\n", base, cfg.MachineID)
	printState(std.stdout, home)
	printProvision(std.stdout, home)
	if healthErr != nil {
		fmt.Fprintln(std.stdout, "Health: unreachable")
	} else {
		fmt.Fprintln(std.stdout, "Health: reachable")
	}
	if listErr == nil {
		runner.PrintTable(std.stdout, home, local)
	}
	return failure
}

// printProvision shows the allowlist and the last 10 provision orders
// (SPEC.md §3.5). Order records hold validated repos and fixed states only.
func printProvision(out io.Writer, home string) {
	allow, err := provision.Load()
	switch {
	case err == nil, errors.Is(err, os.ErrNotExist):
		provision.PrintAllowlist(out, allow)
	default:
		fmt.Fprintf(out, "Runner orders: off (%s)\n", cliutil.Line(err))
	}
	records, err := provision.ReadRecords(home)
	if err != nil || len(records) == 0 {
		return
	}
	fmt.Fprintln(out, "Recent runner orders:")
	for i := len(records) - 1; i >= 0 && i >= len(records)-10; i-- {
		r := records[i]
		if !provision.ValidRepo(r.Repo) || (r.Kind != api.ProvisionAdd && r.Kind != api.ProvisionRemove) {
			continue
		}
		fmt.Fprintf(out, "  %s  %s  %s %s ×%d  %s\n", r.At.UTC().Format(time.RFC3339), r.ID[:min(8, len(r.ID))], r.Kind, r.Repo, max(r.Count, 1), r.State)
	}
}

// printState shows agent.state. Its strings pass the untrusted-version check
// again on the way out, since the file lives in an account CI jobs share.
func printState(out io.Writer, home string) {
	state, _, err := config.ReadState(home)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(out, "Agent: no agent.state (the agent has not started, or predates it)")
		return
	}
	if err != nil {
		fmt.Fprintln(out, "Agent: agent.state is unreadable")
		return
	}
	fmt.Fprintf(out, "Agent: pid %d, %s, protocol %d, started %s\n", state.PID, version.Untrusted(state.Version),
		state.ProtocolVersion, state.StartedAt.UTC().Format(time.RFC3339))
	server := state.Server
	switch server.State {
	case config.StateStarting, config.StateOK, config.StateUnreachable, config.StateRevoked:
		fmt.Fprintf(out, "Server state: %s since %s", server.State, server.Since.UTC().Format(time.RFC3339))
		if server.Version != "" {
			fmt.Fprintf(out, " (server %s, protocol %d-%d)", version.Untrusted(server.Version), server.ProtocolMin, server.ProtocolMax)
		}
		fmt.Fprintln(out)
	case config.StateUpgradeRequired:
		reason := "unknown"
		if server.Reason == api.ReasonAgentTooOld || server.Reason == api.ReasonAgentTooNew {
			reason = server.Reason
		}
		fmt.Fprintf(out, "Server state: upgrade required (%s) since %s, server %s; run: %s\n",
			reason, server.Since.UTC().Format(time.RFC3339), version.Untrusted(server.Version), remedy(reason))
	default:
		fmt.Fprintln(out, "Server state: unknown")
	}
}

func checkEnrollment(cfg config.Config) error {
	if cfg.MachineID == "" || cfg.AgentToken == "" {
		return cliutil.Errorf(cliutil.NotConfigured, "this machine is not enrolled; %s", joinHint)
	}
	if _, err := parseServerURL(cfg.ServerURL, cfg.AllowHTTP); err != nil {
		return cliutil.Errorf(cliutil.NotConfigured, "agent.json has an invalid server URL (%v); re-enroll with `agentsmith join`", err)
	}
	return nil
}

// undrain is `agentsmith agent undrain` (SPEC.md §3.4 "Local undrain"): it
// sets override on the stored instruction under the config lock. The running
// agent sees the changed file on its next tick and the keeper runs again.
// The server keeps its intent; a different instruction ends the override.
// Exit 0 when the machine now serves or already did, 1 when it is not
// enrolled or agent.json cannot be written, 2 for a usage error.
func undrain(home string, args []string, out io.Writer) error {
	if len(args) != 0 {
		return cliutil.Usagef("usage: agentsmith agent undrain")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return cliutil.Errorf(cliutil.Failure, "%s", cliutil.Line(loadError(home, err)))
	}
	if checkEnrollment(cfg) != nil {
		return cliutil.Errorf(cliutil.Failure, "this machine is not enrolled; %s", joinHint)
	}
	result := "serving: no drain held"
	err = config.Locked(home, func(tx *config.Tx) error {
		cfg, err := tx.Load()
		if err != nil {
			return err
		}
		held, ok, err := cfg.DrainState()
		if err != nil {
			// Unreadable: replace it with an override of an unknown drain,
			// so the keeper runs again.
			held, ok = config.DrainState{Desired: config.DesiredDrain}, true
		}
		if !ok || !held.Holds() {
			return nil
		}
		held.Override = true
		if err := cfg.SetDrainState(held); err != nil {
			return err
		}
		result = "serving: undrained on this machine; the agent starts its runners on its next tick"
		return tx.Save(cfg)
	})
	if err != nil {
		return cliutil.Errorf(cliutil.Failure, "could not write %s/agent.json: %v", home, err)
	}
	fmt.Fprintln(out, result)
	return nil
}
