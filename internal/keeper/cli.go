package keeper

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const usage = "usage: agentsmith keeper run [--watch-only] | check [--online] [--json]"

// path is the list. No flag or variable moves it: the account the keeper runs
// as must not choose what it may touch. Tests replace it.
var path = DefaultPath()

// Main is `agentsmith keeper` (SPEC.md §3.12, §8).
func Main(args []string, stdout, stderr io.Writer) error {
	if runtime.GOOS == "windows" {
		return cliutil.Usagef("the keeper runs on macOS or Linux")
	}
	if len(args) == 0 || args[0] != "check" && args[0] != "run" {
		return cliutil.Usagef("%s", usage)
	}
	flags := flag.NewFlagSet("agentsmith keeper "+args[0], flag.ContinueOnError)
	var asJSON, online, watchOnly bool
	if args[0] == "check" {
		flags.BoolVar(&asJSON, "json", false, "print the result as one JSON object")
		flags.BoolVar(&online, "online", false, "also read the server, GitHub and Azure; changes nothing")
	} else {
		flags.BoolVar(&watchOnly, "watch-only", false, "say what would be written, and write nothing")
	}
	if err := cliutil.Parse(flags, args[1:], stdout, stderr); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return cliutil.Usagef("%s", usage)
	}
	f, err := Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.NotConfigured, "there is no list of machines (%s): the keeper is off", path)
	}
	if err != nil {
		return cliutil.Errorf(cliutil.CheckFailed, "%w", err)
	}
	if args[0] == "run" {
		return run(f, watchOnly, stderr)
	}
	if online {
		k, err := newKeeper(f, false, slog.New(slog.DiscardHandler))
		if err != nil {
			return cliutil.Errorf(cliutil.CheckFailed, "%w", err)
		}
		problems, err := k.online(context.Background())
		if err != nil {
			return cliutil.Errorf(cliutil.Unreachable, "%w", err)
		}
		if len(problems) > 0 {
			return cliutil.Errorf(cliutil.CheckFailed, "%s", strings.Join(problems, "; "))
		}
	}
	runners := 0
	for _, m := range f.Machines {
		runners += len(m.Runners)
	}
	if asJSON {
		return cliutil.WriteJSON(stdout, struct {
			OK        bool   `json:"ok"`
			Machines  int    `json:"machines"`
			Runners   int    `json:"runners"`
			HoldLabel string `json:"hold_label"`
			MaxHeld   int    `json:"max_held"`
			LeadS     int    `json:"lead_s"`
		}{true, len(f.Machines), runners, f.HoldLabel, f.MaxHeld, f.LeadS})
	}
	_, err = fmt.Fprintf(stdout, "The list is valid: %d machines, %d runners, hold label %s, at most %d held at once.\n",
		len(f.Machines), runners, f.HoldLabel, f.MaxHeld)
	return err
}

// run is the program itself. Without `act` in the list only --watch-only runs.
func run(f File, watchOnly bool, stderr io.Writer) error {
	if os.Geteuid() == 0 {
		return cliutil.Usagef("the keeper does not run as root: root could change its list")
	}
	if !f.Act && !watchOnly {
		return cliutil.Errorf(cliutil.NotConfigured, "the keeper is switched off (act is false in the list); --watch-only shows what it would do")
	}
	log := slog.New(redact.NewHandler(slog.NewTextHandler(stderr, nil)))
	k, err := newKeeper(f, !watchOnly, log)
	if err != nil {
		return cliutil.Errorf(cliutil.NotConfigured, "%w", err)
	}
	if !watchOnly {
		held, err := lock(f.StateDir)
		if err != nil {
			return err
		}
		defer held.Close()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info("keeper started", "machines", len(f.Machines), "watch_only", watchOnly)
	k.run(ctx)
	return nil
}
