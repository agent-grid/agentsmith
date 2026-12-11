package main

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/agent"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/service"
)

func runAgent(args []string) error {
	if len(args) == 1 && args[0] == "run" {
		return service.RunAgentService(agent.Run, agent.JoinService, func(ctx context.Context) error {
			return runner.ServeAdminPipe(ctx, agent.DoctorService)
		})
	}
	return agent.Main(args)
}

func joinAgent(args []string) error {
	if len(args) != 0 {
		switch args[0] {
		case "--check", "-h", "--help", "help":
		default:
			return service.JoinWindowsAgent(args)
		}
	}
	return agent.JoinMain(args)
}
