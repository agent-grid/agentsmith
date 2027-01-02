package server

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/serverupdate"
)

const serverUsage = `Usage:
  agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--insecure-http] [--data-dir DIR] [--force]
                         [--password-stdin | --password-file FILE] [--json]
  agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--demo] [--debug]
  agentsmith server passwd [--data-dir DIR] [--password-stdin | --password-file FILE]
  agentsmith server token create [--short] [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels size-s --runner-count N] [--json]
  agentsmith server api-token create --name NAME [--scope read|operate] [--tools TOOL,...] [--expires DAYS] [--json] | list [--json] | revoke ID
  agentsmith server mcp-operate on|off [--data-dir DIR]
  agentsmith server github set-token [--provision] [--token-file FILE]   # else the token on stdin
  agentsmith server burst set-credential|clear-credential azure|github [--data-dir DIR]   # set: the credential on stdin
  agentsmith server scaler set [--data-dir DIR] < settings.json   # start and stop of existing machines: changes the fields sent
  agentsmith server scaler handsoff show [--data-dir DIR]
  agentsmith server scaler handsoff release [--apply] [--data-dir DIR] < release.json
  agentsmith server scaler handsoff break-glass [--apply] [--data-dir DIR] < emergency.json
  agentsmith server scaler handsoff repair --version N [--acknowledge-rollback] [--apply] [--data-dir DIR]
  agentsmith server scaler handsoff settle-start --request-id ID --confirm-failed [--apply] [--data-dir DIR]
  agentsmith server scaler handsoff set [--data-dir DIR] [--apply] [--allow-drop] [--withdraw-shutdown] [--wait DURATION] < inventory.json
  agentsmith server scaler handsoff verify-history [--data-dir DIR] [--apply] < history.json
  agentsmith server github token-source set (--url URL [--credential-file FILE] | -- PROGRAM [ARG...]) [--no-check] | check | clear
  agentsmith server github app-token --app-id ID --installation-id ID --key-file FILE   # prints a GitHub App's installation token
  agentsmith server watch add|remove|list [owner/repo]
  agentsmith server doctor [--data-dir DIR] [--json]
  agentsmith server drain <machine> --until reboot|undrain [--wait] [--timeout 30m] [--data-dir DIR]
  agentsmith server undrain <machine> [--data-dir DIR]
  agentsmith server update run [--check | --repaired] | status [--json]   # signed releases; this build only checks
`

// cli carries the process streams so commands can be tested.
type cli struct {
	historyPower func(api.ScalerAzure) (machinePower, error) // nil uses the configured Azure client
	stdin        io.Reader
	stdout       io.Writer
	stderr       io.Writer
	// stdinTTY reports whether stdin is an interactive terminal.
	stdinTTY func() bool
	// tailscaleIP returns this machine's Tailscale IPv4 address.
	tailscaleIP func() (string, error)
	// writeConfig persists server.json (saveConfig; replaceable in tests).
	writeConfig func(Config) error
	// health replaces server doctor's GET /healthz in tests (nil: real).
	health func(ctx context.Context, publicURL string) (healthInfo, error)
	// githubBase replaces GitHub's API address in tests (empty: the real one).
	githubBase string
	// now and sleep drive server drain --wait in tests (nil: real time).
	now   func() time.Time
	sleep func(time.Duration)
	// listen replaces server run's net.Listen in tests (nil: real), so a test
	// can hand over a listener it already holds.
	listen func(network, address string) (net.Listener, error)
}

func osCLI() *cli {
	return &cli{
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		stdinTTY:    func() bool { return cliutil.IsTerminal(os.Stdin) },
		tailscaleIP: tailscaleIPv4,
		writeConfig: saveConfig,
	}
}

// Main handles `agentsmith server ...`.
func Main(args []string) error { return osCLI().main(args) }

func (c *cli) main(args []string) error {
	if runtime.GOOS == "windows" {
		return cliutil.Usagef("server role: %w", platform.ErrNotOnWindows)
	}
	if len(args) == 0 {
		return c.run(nil)
	}
	switch args[0] {
	case "init":
		return c.init(args[1:])
	case "run":
		return c.run(args[1:])
	case "passwd":
		return c.passwd(args[1:])
	case "token":
		if len(args) < 2 || args[1] != "create" {
			return cliutil.Usagef("usage: agentsmith server token create [flags]; run `agentsmith server help`")
		}
		return c.tokenCreate(args[2:])
	case "api-token":
		return c.apiTokenCmd(args[1:])
	case "mcp-operate":
		return c.mcpOperateCmd(args[1:])
	case "github":
		if len(args) >= 2 && args[1] == "clear-token" {
			return c.githubClearToken(args[2:])
		}
		if len(args) >= 2 && args[1] == "token-source" {
			return c.tokenSourceCmd(args[2:])
		}
		if len(args) >= 2 && args[1] == "app-token" {
			return c.appToken(args[2:])
		}
		if len(args) < 2 || args[1] != "set-token" {
			return cliutil.Usagef("usage: agentsmith server github set-token [--provision] [--token-file FILE] < token | clear-token --poll|--provision | token-source set|check|clear | app-token")
		}
		return c.githubSetToken(args[2:])
	case "burst":
		return c.burst(args[1:])
	case "scaler":
		return c.scaler(args[1:])
	case "watch":
		return c.watch(args[1:])
	case "doctor":
		return c.doctor(args[1:])
	case "drain":
		return c.drain(args[1:])
	case "undrain":
		return c.undrain(args[1:])
	case "update":
		return serverupdate.Main(args[1:], c.stdout, c.stderr, resolveDataDir)
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, serverUsage)
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		return c.run(args)
	}
	return cliutil.Usagef("unknown server command; run `agentsmith server help`")
}

func (c *cli) flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("agentsmith server "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parse parses flags quietly: a bad flag is a one-line usage error (exit 2),
// -h prints the flags to stdout.
func (c *cli) parse(fs *flag.FlagSet, args []string) error {
	return cliutil.Parse(fs, args, c.stdout, c.stderr)
}

// parseInterspersed parses flags that may come after positional arguments
// and returns the positional ones.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := cliutil.Parse(fs, args, io.Discard, io.Discard); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// readSecretStdin reads up to limit bytes from stdin and trims whitespace.
func (c *cli) readSecretStdin(limit int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(c.stdin, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > limit {
		return "", cliutil.Usagef("input on stdin is longer than %d bytes", limit)
	}
	return strings.TrimSpace(string(b)), nil
}
