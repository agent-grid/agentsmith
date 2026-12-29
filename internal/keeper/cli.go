package keeper

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

const usage = "usage: agentsmith keeper check [--json]"

// path is the list. No flag or variable moves it: the account the keeper runs
// as must not choose what it may touch. Tests replace it.
var path = DefaultPath()

// Main is `agentsmith keeper` (SPEC.md §3.12, §8).
func Main(args []string, stdout, stderr io.Writer) error {
	if runtime.GOOS == "windows" {
		return cliutil.Usagef("the keeper runs on macOS or Linux")
	}
	if len(args) == 0 || args[0] != "check" {
		return cliutil.Usagef("%s", usage)
	}
	flags := flag.NewFlagSet("agentsmith keeper check", flag.ContinueOnError)
	asJSON := flags.Bool("json", false, "print the result as one JSON object")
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
	runners := 0
	for _, m := range f.Machines {
		runners += len(m.Runners)
	}
	if *asJSON {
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
