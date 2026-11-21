package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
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

const joinUsage = "usage: agentsmith join <url> [token|-] [--allow-http] [--name N] [--re-enroll] | agentsmith join --check <url> [--allow-http]"

func JoinMain(args []string) error {
	home, err := FindHome()
	if err != nil {
		return err
	}
	return join(context.Background(), home, args, os.Stdin, os.Stdout)
}

func join(ctx context.Context, home string, args []string, stdin io.Reader, out io.Writer) error {
	check := len(args) > 0 && args[0] == "--check"
	if check {
		args = args[1:]
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New(joinUsage)
	}
	serverURL := args[0]
	args = args[1:]
	token := ""
	if !check && len(args) > 0 && (args[0] == "-" || !strings.HasPrefix(args[0], "-")) {
		token, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	allowHTTP := flags.Bool("allow-http", false, "")
	name := flags.String("name", "", "")
	reEnroll := flags.Bool("re-enroll", false, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || (check && (*name != "" || *reEnroll)) {
		return errors.New(joinUsage)
	}
	base, err := parseServerURL(serverURL, *allowHTTP)
	if err != nil {
		return err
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
		fmt.Fprintln(out, state)
		return nil
	}

	if err := config.EnsureHome(home); err != nil {
		return err
	}
	// The join lock is held across the check and the enrollment, so two
	// concurrent joins enroll once.
	joinLock, err := config.Lock(home, "join", false)
	if err != nil {
		return err
	}
	defer joinLock.Close()
	if !*reEnroll {
		state, cfg, err := classify(ctx, c, home, base)
		if err != nil {
			return err
		}
		switch state {
		case EnrollEnrolled:
			if os.Geteuid() == 0 {
				fmt.Fprintln(out, "Already enrolled with this server; nothing changed.")
			} else {
				fmt.Fprintf(out, "Already enrolled with this server as %s; nothing changed.\n", cfg.MachineID)
			}
			return nil
		case EnrollUnverified:
			return errors.New("this machine is enrolled with this server, but the server cannot check its credential (it predates the check); nothing changed. To enroll again under a new identity, run join with --re-enroll")
		case EnrollOther:
			return errors.New("this machine is enrolled with another server; nothing changed. To move it, run join with --re-enroll")
		}
	}

	switch token {
	case "-":
		token, err = config.ReadToken(stdin)
		if err != nil {
			return err
		}
	case "":
		token = strings.TrimSpace(os.Getenv("AGENTSMITH_JOIN_TOKEN"))
	}
	if token == "" {
		return errors.New("join token required")
	}
	if protocolVersion > 2 {
		refused, err := preflight(ctx, c, base)
		if err != nil {
			return fmt.Errorf("server info: %w", err)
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
	_, err = c.request(ctx, base, "/api/agent/v1/enroll", "", request, &response)
	var refused *upgradeRequiredError
	if errors.As(err, &refused) {
		return fmt.Errorf("enroll: the server (%s) refused this agent (%s); %s", refused.ServerVersion, refused.Reason, remedy(refused.Reason))
	}
	if err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if response.MachineID == "" || response.AgentToken == "" {
		return errors.New("incomplete enrollment response")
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
	fmt.Fprintln(out, "Enrollment saved.")
	if response.Provision != nil {
		p := response.Provision
		if !p.ExpiresAt.IsZero() && time.Now().After(p.ExpiresAt) {
			return errors.New("enrolled, but runner provisioning token expired")
		}
		if err := runner.Add(ctx, home, p.RunnerSpec, p.RegistrationToken, "", out); err != nil {
			return fmt.Errorf("enrolled, but runner provisioning failed: %w", err)
		}
	}
	return nil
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
		owner, okFile := info.Sys().(*syscall.Stat_t)
		dir, okDir := homeInfo.Sys().(*syscall.Stat_t)
		if !okFile || !okDir || owner.Uid != dir.Uid {
			return config.Config{}, errors.New("agent.json is not owned by the agent home's account")
		}
	}
	return cfg, nil
}
