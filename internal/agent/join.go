package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/stats"
)

// Enrollment states printed by `agentsmith join --check` (SPEC.md §9.1).
const (
	EnrollNone       = "none"       // no agent.json, or one without a machine id and credential
	EnrollOther      = "other"      // agent.json names another server
	EnrollEnrolled   = "enrolled"   // the server confirmed this credential and machine id
	EnrollRevoked    = "revoked"    // the server answered 401
	EnrollUnverified = "unverified" // the server predates the credential check (404)
)

// FindHome locates the agent home for join and join --check. The command
// wiring points it at the installed agent service (its account and
// AGENTSMITH_HOME) so an installer run from another account cannot take an
// enrolled machine for a fresh one; by default it is AGENTSMITH_HOME or
// ~/.agentsmith.
var FindHome = config.Home

// windowsJoin selects the Windows help. On Windows an elevated `join URL (- |
// --join-token-file FILE)` never reaches this code: it runs `service enroll
// agent` (service.JoinWindowsAgent), whose join runs here as the agent
// account with the token on stdin (JoinService), writing the agent state
// through the verified handles of the Windows trust walk (#232). Otherwise
// this package serves join --check and the help on Windows; an elevated
// join --check is refused before the home is located (joinMain).
var windowsJoin = runtime.GOOS == "windows"

const windowsJoinHelp = "On Windows, run `join URL (- | --join-token-file FILE)` from an elevated PowerShell: it runs `service enroll agent`, which performs the join as the agent account. Run `join --check` as the agent account, not elevated (SPEC §3.6).\n  The join token comes from stdin (-) or --join-token-file (a file only you, SYSTEM and Administrators can access)"

// windowsJoinUsage lists only what the Windows join takes: an elevated
// join URL goes to service enroll agent (service.windowsJoinArgs), which
// refuses --name, --re-enroll, --json and a token both on stdin and in a file.
const windowsJoinUsage = "usage: agentsmith join <server-url> (- | --join-token-file FILE) [--allow-http] | agentsmith join --check <server-url> [--allow-http]"

const joinUsage = "usage: agentsmith join <server-url> [-] [--token-file FILE] [--allow-http] [--name NAME] [--re-enroll] [--json] | agentsmith join --check <server-url> [--allow-http]"

func JoinMain(args []string) error {
	return joinMain(args, config.ElevatedWindows)
}

func joinMain(args []string, elevation func() (bool, error)) error {
	if isHelp(args) {
		return join(context.Background(), "", args, osStreams())
	}
	elevated, err := elevation()
	if err != nil {
		return err
	}
	if elevated {
		return cliutil.Usagef("elevated, join cannot read the agent home, which belongs to the agent service account: run join --check as that account, not elevated")
	}
	home, err := FindHome()
	if err != nil {
		return err
	}
	return join(context.Background(), home, args, osStreams())
}

func join(ctx context.Context, home string, args []string, std streams) error {
	if isHelp(args) {
		if windowsJoin {
			fmt.Fprintln(std.stdout, windowsJoinUsage+"\n  "+windowsJoinHelp+".\n  --check prints none, other, enrolled, revoked or unverified and changes nothing.")
		} else {
			fmt.Fprintln(std.stdout, joinUsage+"\n  The join token comes from stdin (-), --token-file (mode 0600) or AGENTSMITH_JOIN_TOKEN.\n  --check prints none, other, enrolled, revoked or unverified and changes nothing.")
		}
		return flag.ErrHelp
	}
	check := len(args) > 0 && args[0] == "--check"
	if check {
		args = args[1:]
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cliutil.Usagef("%s", joinUsage)
	}
	serverURL := args[0]
	args = args[1:]
	token := ""
	if !check && len(args) > 0 && (args[0] == "-" || !strings.HasPrefix(args[0], "-")) {
		token, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	allowHTTP := flags.Bool("allow-http", false, "allow a plain http:// server on an encrypted overlay network")
	name := flags.String("name", "", "display name of this machine")
	tokenFile := flags.String("token-file", "", "read the join token from this file")
	asJSON := flags.Bool("json", false, "print one JSON object; logs go to stderr")
	reEnroll := flags.Bool("re-enroll", false, "enroll under a new identity even when already enrolled")
	if err := cliutil.Parse(flags, args, std.stdout, std.stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("unexpected extra argument; %s", joinUsage) // never echoed: it may be a token
	}
	if check && (*name != "" || *reEnroll || *tokenFile != "" || *asJSON) {
		return cliutil.Usagef("%s", joinUsage)
	}
	base, err := parseServerURL(serverURL, *allowHTTP)
	if err != nil {
		return cliutil.Wrap(cliutil.Usage, err)
	}
	if token != "" && *tokenFile != "" {
		return cliutil.Usagef("give the join token once: on stdin (-), with --token-file, or in AGENTSMITH_JOIN_TOKEN")
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c := newClient()

	if check {
		// Changes nothing: no lock file, no home directory, no write anywhere.
		state, _, err := classify(ctx, c, home, base)
		if err != nil {
			return err
		}
		fmt.Fprintln(std.stdout, state)
		return nil
	}

	log := std.stdout
	if *asJSON {
		log = std.stderr
	}
	if err := config.EnsureHome(home); err != nil {
		return err
	}
	// The join lock is held across the check and the enrollment, so two
	// concurrent joins enroll once.
	joinLock, err := config.Lock(home, "join", false)
	if err != nil {
		return fmt.Errorf("%w; another join is running for %s, wait for it to finish", err, home)
	}
	defer joinLock.Close()
	if !*reEnroll {
		state, cfg, err := classify(ctx, c, home, base)
		if err != nil {
			return err
		}
		switch state {
		case EnrollEnrolled:
			// The token is not read: nothing changes.
			if os.Geteuid() == 0 {
				fmt.Fprintln(log, "Already enrolled with this server; nothing changed.")
			} else {
				fmt.Fprintf(log, "Already enrolled with this server as %s; nothing changed.\n", cfg.MachineID)
			}
			if *asJSON {
				return cliutil.WriteJSON(std.stdout, api.JoinResult{ServerURL: base.String(), MachineID: cfg.MachineID, DisplayName: cfg.DisplayName})
			}
			return nil
		case EnrollUnverified:
			return errors.New("this machine is enrolled with this server, but the server cannot check its credential (it predates the check); nothing changed. To enroll again under a new identity, run join with --re-enroll")
		case EnrollOther:
			return fmt.Errorf("%w; nothing changed. To move it, run join with --re-enroll", service.ErrEnrolledElsewhere)
		}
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
	if protocolVersion > 2 {
		refused, err := preflight(ctx, c, base)
		if err != nil {
			return cliutil.Errorf(cliutil.Unreachable, "server info: %v", err)
		}
		if refused != nil {
			return fmt.Errorf("this agent speaks protocol %d, which the server (%s) cannot read; %s", protocolVersion, refused.ServerVersion, remedy(refused.Reason))
		}
	}

	var response api.EnrollResponse
	request := api.EnrollRequest{
		ProtocolVersion: protocolVersion, JoinToken: token,
		DisplayName: wireString(*name), Host: hostForWire(stats.Host(ctx)),
	}
	status, err := c.request(ctx, base, "/api/agent/v1/enroll", "", request, &response)
	var refused *upgradeRequiredError
	if errors.As(err, &refused) {
		return fmt.Errorf("enroll: the server (%s) refused this agent (%s); %s", refused.ServerVersion, refused.Reason, remedy(refused.Reason))
	}
	if err != nil {
		return enrollError(base.String(), status, err)
	}
	if response.MachineID == "" || response.AgentToken == "" {
		return errors.New("incomplete enrollment response; check that the URL points at an Agent Smith server")
	}
	err = config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.DisplayName = base.String(), *allowHTTP, *name
		cfg.MachineID, cfg.AgentToken = response.MachineID, response.AgentToken
		// A drain belonged to the old identity (#78).
		cfg.Drain = nil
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
		if std.observeOnly {
			runnerErr = service.ErrWindowsManagedRunnersDisabled
		} else if !p.ExpiresAt.IsZero() && time.Now().After(p.ExpiresAt) {
			runnerErr = errors.New("enrolled, but the runner registration token expired; add the runner with `agentsmith runner add --repo " + p.Repo + " --token -`")
		} else {
			result.Runners, runnerErr = runner.Add(ctx, home, p.RunnerSpec, nil, p.RegistrationToken, "", log)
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

// classify answers join --check for target (SPEC.md §9.1 "Detection"). Nothing
// is sent for none and other; the credential goes only to the server that
// issued it, and only as GET /api/agent/v1/credential, which writes nothing.
// Any answer it cannot classify is an error, never a guess.
func classify(ctx context.Context, c client, home string, target *url.URL) (string, config.Config, error) {
	cfg, err := loadEnrollment(home)
	if errors.Is(err, os.ErrNotExist) {
		return EnrollNone, cfg, nil
	}
	if err != nil {
		return "", cfg, err
	}
	if cfg.MachineID == "" || cfg.AgentToken == "" {
		return EnrollNone, cfg, nil
	}
	stored, err := url.Parse(cfg.ServerURL)
	if err != nil || !sameServer(stored, target) {
		return EnrollOther, cfg, nil
	}
	base, err := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	if err != nil {
		return "", cfg, errors.New("the enrolled server URL is not usable; run join with --re-enroll")
	}
	var answer api.CredentialCheck
	status, err := c.request(ctx, base, "/api/agent/v1/credential", cfg.AgentToken, nil, &answer)
	switch {
	case err == nil && answer.MachineID == cfg.MachineID:
		return EnrollEnrolled, cfg, nil
	case err == nil:
		return "", cfg, errors.New("the server answered the credential check for a different machine; nothing changed")
	case status == http.StatusUnauthorized:
		return EnrollRevoked, cfg, nil
	case status == http.StatusNotFound:
		return EnrollUnverified, cfg, nil
	default:
		return "", cfg, fmt.Errorf("could not check this machine's enrollment: %w", err)
	}
}

// loadEnrollment reads agent.json. As root it is untrusted input: the home must
// be a real directory (not a link) and agent.json, opened without following
// links or blocking, must be a regular file owned by the home's owner. Nothing
// read here is printed by a root process.
func loadEnrollment(home string) (config.Config, error) {
	homeInfo, err := os.Lstat(home)
	if err != nil {
		return config.Config{}, err
	}
	if os.Geteuid() == 0 && !homeInfo.IsDir() {
		return config.Config{}, errors.New("the agent home is not a directory; run as the agent's account")
	}
	cfg, info, err := config.LoadVersion(home)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	if err != nil {
		return config.Config{}, errors.New("the agent home cannot be read; run this as the account that runs the agent")
	}
	if os.Geteuid() == 0 {
		owner, okFile := platform.FileUID(info)
		dir, okDir := platform.FileUID(homeInfo)
		if !okFile || !okDir || owner != dir {
			return config.Config{}, errors.New("agent.json is not owned by the agent home's account")
		}
	}
	return cfg, nil
}
