// Command agentsmith runs CI on your own hardware: a fleet dashboard
// (`agentsmith server`) and a per-machine agent that supervises GitHub Actions
// self-hosted runners (`agentsmith agent`). See SPEC.md.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/agent-grid/agentsmith/internal/agent"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/server"
	"github.com/agent-grid/agentsmith/internal/service"
)

const usage = `agentsmith — run CI on your own hardware

Usage:
  agentsmith server init [--tailscale | --listen ADDR] [--password-stdin | --password-file F] [--json]
  agentsmith server [run] [--listen ADDR] [--tls-cert F --tls-key F]
  agentsmith server passwd | token create [--json] | github set-token | doctor [--json]
  agentsmith join <server-url> [-] [--token-file F] [--json]   # token: stdin, file or AGENTSMITH_JOIN_TOKEN
  agentsmith agent [run]
  agentsmith runner list [--json] | add [--json] | remove | observe
  agentsmith service install|uninstall|status server|agent
  agentsmith status [--json]
  agentsmith doctor [--json]
  agentsmith version

Exit codes: 0 ok, 1 error, 2 usage, 3 not configured, 4 server unreachable,
5 auth refused, 6 doctor check failed. No command prompts; secrets go in on
stdin or by file.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(argv []string, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprint(stderr, usage)
		return cliutil.Usage
	}
	cmd, args := argv[0], argv[1:]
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
	case "doctor":
		err = agent.DoctorMain(args)
	case "runner", "runners":
		err = runner.Main(args)
	case "service":
		err = service.Main(args)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "agentsmith", api.Version)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
	default:
		err = cliutil.Usagef("unknown command %q; run `agentsmith help` for the list", cmd)
	}
	code := cliutil.Code(err)
	if code == cliutil.OK {
		return code
	}
	fmt.Fprintln(stderr, "agentsmith: error:", cliutil.Line(err))
	if cliutil.WantsJSON(args) && !cliutil.Reported(err) {
		_ = cliutil.WriteJSON(stdout, cliutil.NewErrorJSON(err))
	}
	return code
}
