package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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

func Main(args []string) error {
	if len(args) != 0 && (len(args) != 1 || args[0] != "run") {
		return errors.New("usage: agentsmith agent [run]")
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
		return err
	}
	if err := checkEnrollment(cfg); err != nil {
		return err
	}
	lock, err := config.Lock(home, "agent", true)
	if err != nil {
		return err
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

func JoinMain(args []string) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	return join(context.Background(), home, args, os.Stdin, os.Stdout)
}

func join(ctx context.Context, home string, args []string, stdin io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: agentsmith join <url> [token|-] [--allow-http] [--name N]")
	}
	serverURL := args[0]
	args = args[1:]
	token := ""
	if len(args) > 0 && (args[0] == "-" || !strings.HasPrefix(args[0], "-")) {
		token, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	allowHTTP := flags.Bool("allow-http", false, "")
	name := flags.String("name", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return errors.New("invalid join options")
	}
	base, err := parseServerURL(serverURL, *allowHTTP)
	if err != nil {
		return err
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
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := config.EnsureHome(home); err != nil {
		return err
	}
	joinLock, err := config.Lock(home, "join", true)
	if err != nil {
		return err
	}
	defer joinLock.Close()
	if _, err := config.Load(home); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var response api.EnrollResponse
	request := api.EnrollRequest{JoinToken: token, DisplayName: wireString(*name), Host: hostForWire(stats.Host(ctx))}
	_, err = newClient().request(ctx, base, "/api/agent/v1/enroll", "", request, &response)
	if err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if response.MachineID == "" || response.AgentToken == "" {
		return errors.New("incomplete enrollment response")
	}
	err = config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.DisplayName = base.String(), *allowHTTP, *name
		cfg.MachineID, cfg.AgentToken = response.MachineID, response.AgentToken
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

func StatusMain(args []string) error {
	if len(args) != 0 {
		return errors.New("usage: agentsmith status")
	}
	home, err := config.Home()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home)
	if err != nil {
		return err
	}
	if err := checkEnrollment(cfg); err != nil {
		return err
	}
	base, _ := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	fmt.Printf("Server: %s\nMachine: %s\n", base, cfg.MachineID)
	ctx := context.Background()
	_, healthErr := newClient().request(ctx, base, "/healthz", "", nil, nil)
	if healthErr != nil {
		fmt.Printf("Health: unavailable (%s)\n", healthErr)
	} else {
		fmt.Println("Health: reachable")
	}
	processes, err := runner.ListProcesses(ctx)
	if err != nil {
		return errors.New("runner discovery failed")
	}
	runner.PrintTable(os.Stdout, runner.Snapshot(home, cfg, processes))
	return healthErr
}

func checkEnrollment(cfg config.Config) error {
	if cfg.MachineID == "" || cfg.AgentToken == "" {
		return errors.New("agent is not enrolled; run agentsmith join")
	}
	_, err := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	return err
}
