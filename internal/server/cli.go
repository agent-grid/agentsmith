package server

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const serverUsage = `Usage:
  agentsmith server init [--tailscale | --listen ADDR] [--public-url URL] [--insecure-http] [--data-dir DIR] [--force]
  agentsmith server [run] [--data-dir DIR] [--listen ADDR] [--tls-cert F --tls-key F] [--demo] [--debug]
  agentsmith server passwd [--data-dir DIR]                 # new password on stdin, or generated
  agentsmith server token create [--ttl 1h] [--uses 1] [--runner-repo o/r --runner-labels a,b --runner-count N --no-default-labels]
  agentsmith server github set-token [--provision]          # token on stdin
  agentsmith server watch add|remove|list [owner/repo]
`

// cli carries the process streams so commands can be tested.
type cli struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	// stdinTTY reports whether stdin is an interactive terminal.
	stdinTTY func() bool
	// tailscaleIP returns this machine's Tailscale IPv4 address.
	tailscaleIP func() (string, error)
	// writeConfig persists server.json (saveConfig; replaceable in tests).
	writeConfig func(Config) error
}

func osCLI() *cli {
	return &cli{
		stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		stdinTTY: func() bool {
			fi, err := os.Stdin.Stat()
			return err == nil && fi.Mode()&os.ModeCharDevice != 0
		},
		tailscaleIP: tailscaleIPv4,
		writeConfig: saveConfig,
	}
}

// Main handles `agentsmith server ...`.
func Main(args []string) error { return osCLI().main(args) }

func (c *cli) main(args []string) error {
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
			return errors.New("usage: agentsmith server token create [flags]")
		}
		return c.tokenCreate(args[2:])
	case "github":
		if len(args) < 2 || args[1] != "set-token" {
			return errors.New("usage: agentsmith server github set-token [--provision] < token")
		}
		return c.githubSetToken(args[2:])
	case "watch":
		return c.watch(args[1:])
	case "help", "-h", "--help":
		fmt.Fprint(c.stdout, serverUsage)
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		return c.run(args)
	}
	return fmt.Errorf("unknown server command %q\n\n%s", args[0], serverUsage)
}

func (c *cli) flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("agentsmith server "+name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	return fs
}

// parseInterspersed parses flags that may come after positional arguments
// and returns the positional ones.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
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
		return "", fmt.Errorf("input longer than %d bytes", limit)
	}
	return strings.TrimSpace(string(b)), nil
}
