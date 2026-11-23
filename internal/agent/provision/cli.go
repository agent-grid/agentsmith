package provision

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// Command is `agentsmith agent provision allow|deny|list` (SPEC.md §3.5):
// the root-owned allowlist of repos, or whole owners, whose runner orders
// this machine accepts. allow and deny need root; list does not.
func Command(args []string, out io.Writer) error {
	if len(args) == 0 {
		return cliutil.Usagef("usage: sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO, or agentsmith agent provision list")
	}
	current, err := Load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if args[0] != "allow" && args[0] != "deny" {
			return cliutil.Errorf(cliutil.Failure, "provisioning allowlist: %v", err)
		}
		current = nil // allow and deny rewrite a bad file
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return cliutil.Usagef("usage: agentsmith agent provision list")
		}
		PrintAllowlist(out, current)
		return nil
	case "allow", "deny":
	default:
		return cliutil.Usagef("usage: sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO")
	}
	if len(args) != 2 {
		return cliutil.Usagef("usage: sudo agentsmith agent provision %s OWNER|OWNER/REPO", args[0])
	}
	entry := strings.ToLower(strings.TrimSpace(args[1]))
	if !ValidEntry(entry) {
		return cliutil.Usagef("%q is not an owner or owner/repo", args[1])
	}
	next := slices.DeleteFunc(slices.Clone(current), func(e string) bool { return e == entry })
	if args[0] == "allow" {
		next = append(next, entry)
	}
	if err := Write(next); errors.Is(err, ErrNotRoot) {
		return cliutil.Errorf(cliutil.Failure, "%v", err)
	} else if err != nil {
		return cliutil.Errorf(cliutil.Failure, "could not write %s: %v", Path, err)
	}
	if note := TrustNote(entry); args[0] == "allow" && note != "" {
		fmt.Fprintln(out, "note: "+note)
	}
	saved, err := Load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.Failure, "%v", err)
	}
	PrintAllowlist(out, saved)
	return nil
}

// PrintAllowlist is the one line the CLI, the installer and status print.
func PrintAllowlist(out io.Writer, allow []string) {
	if len(allow) == 0 {
		fmt.Fprintln(out, "This machine accepts no runner orders (provisioning is off).")
		return
	}
	fmt.Fprintln(out, "This machine will accept runner orders for: "+strings.Join(allow, ", "))
}
