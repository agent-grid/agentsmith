// Package upgrade implements `agentsmith upgrade` (SPEC.md §9.1): make the
// agent binary on this machine the server's own build, then restart only the
// agent service. It never enrolls and never writes agent.json.
package upgrade

import (
	"fmt"
	"io"
)

// Exit codes (SPEC.md §9.1).
const (
	ExitOK          = 0 // upgraded, restarted or already up to date, and confirmed
	ExitRefused     = 1 // refused, or failed before anything changed
	ExitUsage       = 2
	ExitRestored    = 3 // the new binary did not start; the previous one is restored and confirmed
	ExitUnconfirmed = 4 // not confirmed and not restored, or the restore could not be confirmed
)

// Main runs `agentsmith upgrade` and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	fmt.Fprintln(stderr, "agentsmith upgrade: not built yet")
	return ExitRefused
}
