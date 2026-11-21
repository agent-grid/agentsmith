// Command agentsmith runs CI on your own hardware: a fleet dashboard
// (`agentsmith server`) and a per-machine agent that supervises GitHub Actions
// self-hosted runners (`agentsmith agent`). See SPEC.md.
package main

import (
	"fmt"
	"os"

	"github.com/agent-grid/agentsmith/internal/agent"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/server"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/upgrade"
	"github.com/agent-grid/agentsmith/internal/version"
)

const usage = `agentsmith — run CI on your own hardware

Usage:
  agentsmith server init [--listen ADDR] [--data-dir DIR]
  agentsmith server [run] [--listen ADDR] [--tls-cert F --tls-key F]
  agentsmith server passwd | token create | github set-token
  agentsmith join <server-url> <join-token|-> | join --check <server-url>
  agentsmith agent [run]
  agentsmith runner list | add | remove | observe
  agentsmith service install|uninstall|status server|agent
  agentsmith status
  agentsmith upgrade [--server URL] [--check] | upgrade --rollback
  agentsmith version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "server":
		err = server.Main(args)
	case "join":
		err = agent.JoinMain(args)
	case "agent":
		err = agent.Main(args)
	case "status":
		err = agent.StatusMain(args)
	case "runner", "runners":
		err = runner.Main(args)
	case "service":
		err = service.Main(args)
	case "upgrade":
		os.Exit(upgrade.Main(args, os.Stdout, os.Stderr))
	case "version", "--version", "-v":
		if len(args) == 1 && args[0] == "--features" {
			fmt.Println(version.FeaturesLine())
			break
		}
		fmt.Println("agentsmith", api.Version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
