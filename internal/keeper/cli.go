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

const usage = "usage: agentsmith keeper run [--watch-only] | check [--online] [--json] | watch [--once]"

// path is the list. No flag or variable moves it: the account the keeper runs
// as must not choose what it may touch. Tests replace it.
var path = DefaultPath()

// Main is `agentsmith keeper` (SPEC.md §3.12, §8).
func Main(args []string, stdout, stderr io.Writer) error {
	if runtime.GOOS == "windows" {
		return cliutil.Usagef("the keeper runs on macOS or Linux")
	}
	if len(args) > 0 && args[0] == "watch" {
		return watchMain(args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "check" && args[0] != "run" {
		return cliutil.Usagef("%s", usage)
	}
	flags := flag.NewFlagSet("agentsmith keeper "+args[0], flag.ContinueOnError)
	var asJSON, online, watchOnly bool
	if args[0] == "check" {
		flags.BoolVar(&asJSON, "json", false, "print the result as one JSON object")
		flags.BoolVar(&online, "online", false, "also ask the server, GitHub and Azure; changes nothing")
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
	if !online {
		return result(stdout, f, asJSON, nil)
	}
	k, err := newKeeper(f, false, slog.New(slog.DiscardHandler))
	if err != nil {
		return cliutil.Errorf(cliutil.CheckFailed, "%w", err)
	}
	seen, err := k.online(context.Background())
	if err != nil {
		return cliutil.Errorf(cliutil.Unreachable, "%w", err)
	}
	if len(seen.problems) > 0 {
		return cliutil.Errorf(cliutil.CheckFailed, "%s", problem(seen))
	}
	return result(stdout, f, asJSON, &seen)
}

// problem is one line. It never says that nothing is held: with a problem
// nobody may rely on that.
func problem(seen found) string {
	out := strings.Join(seen.problems, "; ")
	if len(seen.held) > 0 {
		out += ". Held now: " + strings.Join(seen.held, ", ")
	}
	if len(seen.asked) > 0 {
		out += ". Holds open for: " + strings.Join(seen.asked, ", ")
	}
	return out
}

func names(machines []string) string {
	if len(machines) == 0 {
		return "none"
	}
	return strings.Join(machines, ", ")
}

// result is what a check without a problem prints. seen is nil without --online.
func result(stdout io.Writer, f File, asJSON bool, seen *found) error {
	runners := 0
	for _, m := range f.Machines {
		runners += len(m.Runners)
	}
	if asJSON {
		type list struct {
			OK        bool   `json:"ok"`
			Machines  int    `json:"machines"`
			Runners   int    `json:"runners"`
			HoldLabel string `json:"hold_label"`
			MaxHeld   int    `json:"max_held"`
			LeadS     int    `json:"lead_s"`
		}
		own := list{true, len(f.Machines), runners, f.HoldLabel, f.MaxHeld, f.LeadS}
		if seen == nil {
			return cliutil.WriteJSON(stdout, own)
		}
		return cliutil.WriteJSON(stdout, struct {
			list
			Held     []string `json:"held"`
			Asked    []string `json:"open_holds"`
			Deciding bool     `json:"deciding"`
		}{own, seen.held, seen.asked, seen.deciding})
	}
	_, err := fmt.Fprintf(stdout, "The list is valid: %d machines, %d runners, hold label %s, at most %d held at once.\n",
		len(f.Machines), runners, f.HoldLabel, f.MaxHeld)
	if err != nil || seen == nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "It fits what GitHub, Azure and the server say. Held now: %s. Holds open for: %s.\n", names(seen.held), names(seen.asked))
	if err == nil && !seen.deciding {
		_, err = fmt.Fprintln(stdout, "The dashboard has decided nothing in the last 15 minutes: the keeper would move no shutdown time and send nothing to the outside alarm.")
	}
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
		held, err := lock(path)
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
