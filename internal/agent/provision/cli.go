package provision

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

const usage = "usage: sudo agentsmith agent provision allow OWNER|OWNER/REPO [--labels ci,overflow-ci] | deny OWNER|OWNER/REPO, or agentsmith agent provision list"

// Command is `agentsmith agent provision allow|deny|list` (SPEC.md §3.5):
// the root-owned allowlist of repos, or whole owners, whose runner orders
// this machine accepts, and the role labels it accepts on them (ci unless
// --labels names others). allow and deny need root; list does not.
func Command(args []string, out io.Writer) error {
	if len(args) == 0 {
		return cliutil.Usagef("%s", usage)
	}
	if runtime.GOOS == "windows" && euid() != 0 {
		return cliutil.Errorf(cliutil.Failure, "%s", privilegeHint)
	}
	cur, err := loadFile()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if args[0] != "allow" && args[0] != "deny" {
			return cliutil.Errorf(cliutil.Failure, "provisioning allowlist: %v", err)
		}
		cur = file{} // allow and deny rewrite a bad file
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return cliutil.Usagef("usage: agentsmith agent provision list")
		}
		PrintPolicy(out, cur.Allow, Resolve(cur.Allow, cur.Roles))
		return nil
	case "allow", "deny":
	default:
		return cliutil.Usagef("%s", usage)
	}
	rest := args[1:]
	var labels []string
	labelsSet := false
	var positional []string
	var account string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case runtime.GOOS == "windows" && args[0] == "allow" && a == "--runner-user" && i+1 < len(rest):
			if account != "" || rest[i+1] == "" {
				return cliutil.Usagef("--runner-user requires one account name")
			}
			account = rest[i+1]
			i++
		case a == "--labels" && i+1 < len(rest):
			labels, labelsSet = splitList(rest[i+1]), true
			i++
		case strings.HasPrefix(a, "--labels="):
			labels, labelsSet = splitList(strings.TrimPrefix(a, "--labels=")), true
		case strings.HasPrefix(a, "-"):
			return cliutil.Usagef("%s", usage)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) != 1 || (labelsSet && args[0] != "allow") {
		return cliutil.Usagef("%s", usage)
	}
	entry := strings.ToLower(strings.TrimSpace(positional[0]))
	if !ValidEntry(entry) {
		return cliutil.Usagef("%q is not an owner or owner/repo", positional[0])
	}
	if labelsSet {
		if len(labels) == 0 {
			return cliutil.Usagef("--labels needs at least one role label, such as ci")
		}
		for _, l := range labels {
			if err := runnername.RoleLabel(l); err != nil {
				return cliutil.Usagef("--labels %s: %v", l, err)
			}
		}
	}
	next := slices.DeleteFunc(slices.Clone(cur.Allow), func(e string) bool { return e == entry })
	roles := map[string][]string{}
	for k, v := range cur.Roles {
		if k != entry {
			roles[k] = v
		}
	}
	if args[0] == "allow" {
		next = append(next, entry)
		switch {
		case labelsSet:
			roles[entry] = labels
		case cur.Roles[entry] != nil:
			roles[entry] = cur.Roles[entry] // allow again without --labels keeps its roles
		}
	}
	if args[0] == "allow" {
		if euid() != 0 {
			return cliutil.Errorf(cliutil.Failure, "%s", privilegeHint)
		}
		if _, err := normalize(next); err != nil {
			return err
		}
		if _, err := normalizeRoles(next, roles); err != nil {
			return err
		}
		if err := enableRunnerHost(account); err != nil {
			return err
		}
	}
	if err := Write(next, roles); errors.Is(err, ErrNotRoot) {
		return cliutil.Errorf(cliutil.Failure, "%v", err)
	} else if err != nil {
		return cliutil.Errorf(cliutil.Failure, "could not write %s: %v", Path, err)
	}
	if note := TrustNote(entry); args[0] == "allow" && note != "" {
		fmt.Fprintln(out, "note: "+note)
	}
	saved, err := loadFile()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.Failure, "%v", err)
	}
	PrintPolicy(out, saved.Allow, Resolve(saved.Allow, saved.Roles))
	return nil
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// PrintAllowlist is the one line the installer and status print.
func PrintAllowlist(out io.Writer, allow []string) {
	if len(allow) == 0 {
		fmt.Fprintln(out, "This machine accepts no runner orders (provisioning is off).")
		return
	}
	fmt.Fprintln(out, "This machine will accept runner orders for: "+strings.Join(allow, ", "))
}

// PrintPolicy is PrintAllowlist plus the role labels each entry accepts.
func PrintPolicy(out io.Writer, allow []string, roles map[string][]string) {
	PrintAllowlist(out, allow)
	for _, e := range allow {
		fmt.Fprintf(out, "  %s: roles %s\n", e, strings.Join(roles[e], ", "))
	}
}
