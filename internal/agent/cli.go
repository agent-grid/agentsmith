package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/stats"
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
		return flag.ErrHelp
	}
	if len(args) != 0 && (len(args) != 1 || args[0] != "run") {
		return cliutil.Usagef("usage: agentsmith agent [run]")
	}
	home, err := config.Home()
	if err != nil {
		return err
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

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	loop := agentLoop{
		home: home, cfg: cfg, cfgFile: cfgFile, sample: stats.New(ctx, home).Sample, list: runner.ListProcesses,
		keeper: runner.NewKeeper(), client: newClient(),
	}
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

func JoinMain(args []string) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	return join(context.Background(), home, args, osStreams())
}

func join(ctx context.Context, home string, args []string, std streams) error {
	const usage = "usage: agentsmith join <server-url> [-] [--token-file FILE] [--allow-http] [--name NAME] [--json]"
	if isHelp(args) {
		fmt.Fprintln(std.stdout, usage+"\n  The join token comes from stdin (-), --token-file (mode 0600) or AGENTSMITH_JOIN_TOKEN.")
		return flag.ErrHelp
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cliutil.Usagef("%s", usage)
	}
	serverURL := args[0]
	args = args[1:]
	token := ""
	if len(args) > 0 && (args[0] == "-" || !strings.HasPrefix(args[0], "-")) {
		token, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	allowHTTP := flags.Bool("allow-http", false, "allow a plain http:// server on an encrypted overlay network")
	name := flags.String("name", "", "display name of this machine")
	tokenFile := flags.String("token-file", "", "read the join token from this file")
	asJSON := flags.Bool("json", false, "print one JSON object; logs go to stderr")
	if err := cliutil.Parse(flags, args, std.stdout, std.stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("unexpected extra argument; %s", usage) // never echoed: it may be a token
	}
	base, err := parseServerURL(serverURL, *allowHTTP)
	if err != nil {
		return cliutil.Wrap(cliutil.Usage, err)
	}
	if token != "" && *tokenFile != "" {
		return cliutil.Usagef("give the join token once: on stdin (-), with --token-file, or in AGENTSMITH_JOIN_TOKEN")
	}
	switch {
	case token == "-":
		if std.stdinTTY {
			return cliutil.Usagef("`join URL -` reads the token from stdin, which is a terminal; pipe it in, or use --token-file FILE or AGENTSMITH_JOIN_TOKEN")
		}
		token, err = config.ReadToken(std.stdin)
		if err != nil {
			return cliutil.Wrap(cliutil.Usage, err)
		}
	case token != "":
		fmt.Fprintln(std.stderr, "agentsmith: warning: a join token in the arguments lands in shell history and the process list; pipe it to `join URL -` or use --token-file next time")
	case *tokenFile != "":
		if token, err = cliutil.ReadSecretFile(*tokenFile, 4096); err != nil {
			return err
		}
	default:
		token = strings.TrimSpace(os.Getenv("AGENTSMITH_JOIN_TOKEN"))
	}
	if token == "" {
		return cliutil.Usagef("join token required: pipe it to `agentsmith join URL -`, pass --token-file FILE, or set AGENTSMITH_JOIN_TOKEN (create one with `agentsmith server token create`)")
	}
	log := std.stdout
	if *asJSON {
		log = std.stderr
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := config.EnsureHome(home); err != nil {
		return err
	}
	joinLock, err := config.Lock(home, "join", true)
	if err != nil {
		return fmt.Errorf("%w; another join is running for %s, wait for it to finish", err, home)
	}
	defer joinLock.Close()
	if _, err := config.Load(home); err != nil && !errors.Is(err, os.ErrNotExist) {
		return loadError(home, err)
	}

	var response api.EnrollResponse
	request := api.EnrollRequest{JoinToken: token, DisplayName: wireString(*name), Host: hostForWire(stats.Host(ctx))}
	status, err := newClient().request(ctx, base, "/api/agent/v1/enroll", "", request, &response)
	if err != nil {
		return enrollError(base.String(), status, err)
	}
	if response.MachineID == "" || response.AgentToken == "" {
		return errors.New("incomplete enrollment response; check that the URL points at an Agent Smith server")
	}
	err = config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.DisplayName = base.String(), *allowHTTP, *name
		cfg.MachineID, cfg.AgentToken = response.MachineID, response.AgentToken
		return nil
	})
	if err != nil {
		return fmt.Errorf("save enrollment: %w", err)
	}
	fmt.Fprintln(log, "Enrollment saved.")
	result := api.JoinResult{ServerURL: base.String(), MachineID: response.MachineID, DisplayName: *name}
	var runnerErr error
	if response.Provision != nil {
		p := response.Provision
		if !p.ExpiresAt.IsZero() && time.Now().After(p.ExpiresAt) {
			runnerErr = errors.New("enrolled, but the runner registration token expired; add the runner with `agentsmith runner add --repo " + p.Repo + " --token -`")
		} else {
			result.Runners, runnerErr = runner.Add(ctx, home, p.RunnerSpec, p.RegistrationToken, "", log)
			if runnerErr != nil {
				// %v, not %w: the machine did enroll, so this is exit 1 whatever
				// code the runner error carried.
				runnerErr = cliutil.Errorf(cliutil.Failure, "enrolled, but runner provisioning failed: %v; retry with `agentsmith runner add --repo %s --token -`", runnerErr, p.Repo)
			}
		}
	}
	if runnerErr != nil {
		result.RunnerError = cliutil.Line(runnerErr)
	}
	if *asJSON {
		if err := cliutil.WriteJSON(std.stdout, result); err != nil {
			return err
		}
		return cliutil.MarkReported(runnerErr)
	}
	return runnerErr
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
	if healthErr != nil {
		fmt.Fprintln(std.stdout, "Health: unreachable")
	} else {
		fmt.Fprintln(std.stdout, "Health: reachable")
	}
	if listErr == nil {
		runner.PrintTable(std.stdout, local)
	}
	return failure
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
