// Command agentsmith runs CI on your own hardware: a fleet dashboard
// (`agentsmith server`) and a per-machine agent that supervises GitHub Actions
// self-hosted runners (`agentsmith agent`). See SPEC.md.
package main

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"strings"

	"github.com/agent-grid/agentsmith/internal/agent"
	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/keeper"
	"github.com/agent-grid/agentsmith/internal/mcpbridge"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/server"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/upgrade"
	"github.com/agent-grid/agentsmith/internal/version"
)

const usage = `agentsmith — run CI on your own hardware

Usage:
  agentsmith server init [--tailscale | --listen ADDR] [--password-stdin | --password-file F] [--json]
  agentsmith server [run] [--listen ADDR] [--tls-cert F --tls-key F]
  agentsmith server passwd | token create [--json] | github set-token | doctor [--json]
  agentsmith server api-token create --name NAME [--scope read|operate] [--tools TOOL,...] [--expires DAYS] | list | revoke ID
  agentsmith server mcp-operate on|off
  agentsmith server drain <machine> --until reboot|undrain [--wait] [--timeout 30m] | undrain <machine>
  agentsmith server update run [--check | --repaired] | status [--json]   # signed releases; this build only checks
  agentsmith keeper run [--watch-only] | check [--online] [--json]   # holds the runners of listed machines before a stop
  agentsmith keeper watch [--once]              # reads only: are listed Azure VMs on, and is their shutdown far enough away
  agentsmith join <server-url> [-] [--token-file F] [--json] [--re-enroll]   # token: stdin, file or AGENTSMITH_JOIN_TOKEN
  agentsmith join --check <server-url> [--allow-http]
  agentsmith mcp <dashboard-url> [--token-file F] [--allow-http]   # stdio bridge for an AI agent (read only)
  agentsmith mcp login <dashboard-url> [--allow-http]              # store a read-only API token for it
  agentsmith agent [run]
  agentsmith agent undrain                      # on the CI machine: back in service without the server
  agentsmith runner list [--json] | add [--json] | remove | observe | unobserve ROOT
  agentsmith service install|uninstall|status server|agent|keeper|watch
  agentsmith status [--json]
  agentsmith doctor [--json]
  agentsmith upgrade [--server URL [--allow-http]] [--check] [--allow-downgrade] [--sha256 HEX] | upgrade --rollback
  agentsmith version

Exit codes: 0 ok, 1 error, 2 usage, 3 not configured, 4 server unreachable,
5 auth refused, 6 a check of doctor or keeper failed. upgrade: 3 restored the old binary,
4 not confirmed (SPEC §9.1). server drain --wait: 3 still draining,
4 pending or stale, 5 idle, 6 gave up (SPEC §8). No command prompts; secrets go in on
stdin or by file.
`

func usageFor(goos string) string {
	if goos == "windows" {
		u := strings.Replace(usage, "agentsmith service install|uninstall|status server|agent|keeper|watch",
			"agentsmith service install|enroll|uninstall|status agent", 1)
		return strings.Replace(u, "agentsmith join <server-url> [-] [--token-file F] [--json] [--re-enroll]   # token: stdin, file or AGENTSMITH_JOIN_TOKEN",
			"agentsmith join <server-url> (- | --join-token-file F) [--allow-http]   # elevated: runs service enroll agent", 1)
	}
	return usage
}

// windowsWatchOnly is the one line the managed-runner commands print on
// Windows until managed runners exist there (SPEC.md §3.6, §8).
const windowsWatchOnly = "managed runners are not available on Windows yet: this machine is watch-only (see https://github.com/agent-grid/agentsmith/issues/227)"

// watchOnly refuses, on Windows, the commands that change the runner-order
// allowlist or create or remove a managed runner: a usage error (exit 2)
// with windowsWatchOnly, before anything is read or changed. `agent
// provision list` and every other command pass, as does every other OS.
func watchOnly(goos, cmd string, args []string) error {
	if goos != "windows" || len(args) == 0 {
		return nil
	}
	refused := false
	switch cmd {
	case "agent":
		refused = args[0] == "provision" && (len(args) < 2 || args[1] != "list")
	case "runner", "runners":
		refused = args[0] == "add" || args[0] == "remove"
	}
	if !refused {
		return nil
	}
	return cliutil.Usagef("%s", windowsWatchOnly)
}

func main() {
	agent.FindHome = agentHome
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(argv []string, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		fmt.Fprint(stderr, usageFor(runtime.GOOS))
		return cliutil.Usage
	}
	cmd, args := argv[0], argv[1:]
	var err error
	switch cmd {
	case "server":
		if runtime.GOOS == "windows" {
			err = cliutil.Usagef("run the dashboard on macOS or Linux; Windows supports the agent")
		} else {
			err = server.Main(args)
		}
	case "keeper":
		err = keeper.Main(args, stdout, stderr)
	case "join":
		err = joinAgent(args)
	case "mcp":
		err = mcpbridge.Main(args, mcpbridge.OSEnv())
	case "agent":
		if err = watchOnly(runtime.GOOS, cmd, args); err == nil {
			err = runAgent(args)
		}
	case "status":
		err = agent.StatusMain(args)
	case "doctor":
		err = agent.DoctorMain(args)
	case "runner", "runners":
		if err = watchOnly(runtime.GOOS, cmd, args); err == nil {
			err = runner.Main(args)
		}
	case "service":
		err = service.Main(args)
	case "upgrade":
		// upgrade has its own exit codes (SPEC §9.1): 3 restored, 4 not confirmed.
		return upgrade.Main(args, stdout, stderr)
	case "version", "--version", "-v":
		if len(args) == 1 && args[0] == "--features" {
			fmt.Fprintln(stdout, version.FeaturesLine())
			break
		}
		if len(args) == 1 && args[0] == "--protocol" {
			fmt.Fprintln(stdout, version.ProtocolLine(api.ProtocolMin, api.ProtocolVersion))
			break
		}
		fmt.Fprintln(stdout, "agentsmith", api.Version)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usageFor(runtime.GOOS))
	default:
		err = cliutil.Usagef("unknown command; run `agentsmith help` for the list")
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

// agentHome finds the agent home for join and join --check from the installed
// agent service first (SPEC §9.1 "Detection"): the system unit, else the
// caller's user unit, else AGENTSMITH_HOME or ~/.agentsmith. So an installer
// run from another account cannot take an enrolled machine for a fresh one.
// Two units, or a unit not in the form `service install` writes, stop.
func agentHome() (string, error) {
	var caller *user.User
	if os.Geteuid() == 0 {
		if name := os.Getenv("SUDO_USER"); name != "" {
			caller, _ = user.Lookup(name)
		}
	} else {
		caller, _ = user.LookupId(strconv.Itoa(os.Geteuid()))
	}
	unit, err := service.FindAgent(service.FindOptions{Caller: caller})
	if err != nil {
		return "", fmt.Errorf("find the installed agent service: %w", err)
	}
	if unit != nil && unit.Home != "" {
		return unit.Home, nil
	}
	return config.Home()
}
