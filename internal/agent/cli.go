package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/stats"
	"github.com/agent-grid/agentsmith/internal/version"
)

func Main(args []string) error {
	if len(args) != 0 && (len(args) != 1 || args[0] != "run") {
		return errors.New("usage: agentsmith agent [run]")
	}
	home, err := config.Home()
	if err != nil {
		return err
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

	// SIGTERM cancels ctx. A keeper pass in flight still finishes: once a
	// wrapper has started, its pid record is written whatever ctx says, and the
	// loop returns only between ticks.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	now := time.Now()
	loop := agentLoop{
		home: home, cfg: cfg, cfgFile: cfgFile, sample: stats.New(ctx, home).Sample, list: runner.ListProcesses,
		keeper: runner.NewKeeper(), client: newClient(), started: now,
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
	printState(os.Stdout, home)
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
		return errors.New("agent is not enrolled; run agentsmith join")
	}
	_, err := parseServerURL(cfg.ServerURL, cfg.AllowHTTP)
	return err
}
