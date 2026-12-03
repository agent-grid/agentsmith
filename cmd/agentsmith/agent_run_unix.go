//go:build !windows

package main

import "github.com/agent-grid/agentsmith/internal/agent"

func runAgent(args []string) error { return agent.Main(args) }

func joinAgent(args []string) error { return agent.JoinMain(args) }
