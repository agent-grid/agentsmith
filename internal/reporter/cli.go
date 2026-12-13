// Package reporter implements the outbound-only Agent Smith Cloud client.
// It does not load, enroll or change a self-hosted agent or runner.
package reporter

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
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/runner"
)

const usage = `agentsmith report pair --origin https://example.com --alias build-1 --mode personal|ci
                       [--runner "acme/web:42=/srv/actions-runner" ...]
agentsmith report run
agentsmith report status
agentsmith report forget

Use a neutral alias. Only ci accepts --runner (repository:registration-ID=absolute-root).
Pair interactively, checking the match digits and workspace. Run under the same
unprivileged account. Status is local. Revoke in Cloud before forgetting locally.`

type cli struct {
	dir       string
	client    *http.Client
	in        io.Reader
	out       io.Writer
	now       func() time.Time
	wait      func(context.Context, time.Duration) error
	metrics   func(context.Context, string) (*float64, *float64, *float64)
	processes func(context.Context) ([]runner.Process, error)
}

func newCLI() *cli {
	return &cli{
		client: &http.Client{Transport: &http.Transport{
			DisableCompression: true, TLSHandshakeTimeout: 10 * time.Second,
			MaxResponseHeaderBytes: 16 << 10, IdleConnTimeout: 90 * time.Second,
		}},
		in: os.Stdin, out: os.Stdout, now: time.Now, wait: sleep,
		metrics: measure, processes: listProcesses,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Main accepts the arguments after "agentsmith report".
func Main(args []string) error {
	c := newCLI()
	if len(args) == 0 || help(args) {
		return c.execute(context.Background(), args)
	}
	dir, err := stateDirectory()
	if err != nil {
		return err
	}
	c.dir = dir
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	defer c.client.CloseIdleConnections()
	return c.execute(ctx, args)
}

func help(args []string) bool {
	if len(args) == 2 && args[0] == "pair" {
		args = args[1:]
	}
	return len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h")
}

func (c *cli) execute(ctx context.Context, args []string) error {
	if help(args) {
		_, err := fmt.Fprintln(c.out, usage)
		return err
	}
	if len(args) == 0 || (args[0] != "pair" && len(args) != 1) {
		return errors.New(usage)
	}
	var cfg config
	switch args[0] {
	case "pair":
		var err error
		cfg, err = parsePair(args[1:])
		if err != nil {
			return err
		}
	case "run", "status", "forget":
	default:
		return errors.New(usage)
	}
	store, err := openStore(c.dir, args[0] == "pair")
	if err != nil {
		if errors.Is(err, errUnpaired) && (args[0] == "status" || args[0] == "forget") {
			fmt.Fprintln(c.out, "Not paired.")
			return nil
		}
		return err
	}
	defer store.close()
	if args[0] != "status" {
		lock, err := store.lock()
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	if args[0] == "pair" {
		if err := store.available(); err != nil {
			return err
		}
		return c.pair(ctx, store, cfg)
	}
	if args[0] == "forget" {
		if err := store.forget(); err != nil {
			return err
		}
		fmt.Fprintln(c.out, "Removed local pairing. Revoke the device in Cloud if it is still listed.")
		return nil
	}
	cfg, err = store.load()
	if args[0] == "status" {
		if errors.Is(err, errUnpaired) {
			fmt.Fprintln(c.out, "Not paired.")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(c.out, "Paired locally with %s\nWorkspace ID: %s\nDevice ID: %s\nAlias: %s\nMode: %s\nSelected runners: %d\nCheck the dashboard for live status.\n",
			cfg.Origin, cfg.WorkspaceID, cfg.DeviceID, cfg.Alias, cfg.Mode, len(cfg.Runners))
		return nil
	}
	if err != nil {
		return err
	}
	return c.run(ctx, cfg)
}

var (
	aliasPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._-]{0,63}$`)
	secretLike   = regexp.MustCompile(`[a-zA-Z0-9_-]{43,}`)
	hostPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)
	idPattern    = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || raw != "https://"+u.Host || !hostPattern.MatchString(u.Hostname()) ||
		strings.Contains(u.Host, "..") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if s := u.Port(); s != "" {
		port, err := strconv.ParseUint(s, 10, 16)
		if err != nil || port == 0 || port == 443 || strconv.FormatUint(port, 10) != s {
			return false
		}
	}
	return true
}

type config struct {
	Origin      string      `json:"origin"`
	Alias       string      `json:"alias"`
	Mode        string      `json:"mode"`
	Runners     []selection `json:"selections,omitempty"`
	WorkspaceID string      `json:"workspace_id"`
	DeviceID    string      `json:"device_id"`
	Token       string      `json:"token"`
}

func (cfg config) validateOptions() error {
	if !validOrigin(cfg.Origin) {
		return errors.New("specify an HTTPS origin without credentials, path, trailing slash, query or fragment")
	}
	if !aliasPattern.MatchString(cfg.Alias) || strings.TrimSpace(cfg.Alias) != cfg.Alias || secretLike.MatchString(cfg.Alias) || redact.String(cfg.Alias) != cfg.Alias {
		return errors.New("choose a neutral alias of 1–64 letters, digits, spaces, dots, underscores or dashes, starting with a letter or digit")
	}
	if cfg.Mode != "ci" && cfg.Mode != "personal" {
		return errors.New("select --mode personal or --mode ci")
	}
	if cfg.Mode == "personal" && len(cfg.Runners) > 0 {
		return errors.New("personal mode does not observe runners")
	}
	return validateSelections(cfg.Runners)
}

func parsePair(args []string) (config, error) {
	var cfg config
	fs := flag.NewFlagSet("report pair", flag.ContinueOnError)
	// Never reflect an invalid argument, which could be a credential or local path.
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.Origin, "origin", "", "")
	fs.StringVar(&cfg.Mode, "mode", "", "")
	fs.StringVar(&cfg.Alias, "alias", "", "")
	fs.Func("runner", "", func(s string) error {
		entry, err := parseSelection(s)
		if err == nil {
			cfg.Runners = append(cfg.Runners, entry)
		}
		return err
	})
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return config{}, errors.New(usage)
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return config{}, errors.New("reporting requires amd64 or arm64")
	}
	return cfg, cfg.validateOptions()
}
