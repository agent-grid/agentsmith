package runner

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/agent/provision"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runnername"
)

func Main(args []string) error {
	usage := cliutil.Usagef("usage: agentsmith runner list|observe|unobserve|add|remove; run `agentsmith help`")
	if len(args) == 0 {
		return usage
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println("usage: agentsmith runner list [--json] | add --repo o/r [--labels size-s] [--count N] [--no-default-labels] [--token - | --token-file F] [--json]")
		fmt.Println("       agentsmith runner remove NAME [--token - | --token-file F] [--force] | observe ROOT --name NAME [--repo o/r | --repo o] [--id N]")
		fmt.Println("       observe: give --repo (owner/repo or owner) for the runner's jobs to be attributed to this machine; --id alone is not enough")
		fmt.Println("       agentsmith runner unobserve ROOT")
		fmt.Println("       unobserve: " + unobserveNotice)
		return flag.ErrHelp
	}
	home, err := config.Home()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		flags := quietFlags("runner list")
		asJSON := flags.Bool("json", false, "print one JSON object")
		if err := cliutil.Parse(flags, args[1:], os.Stdout, os.Stderr); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return cliutil.Usagef("usage: agentsmith runner list [--json]")
		}
		var listed runnerList
		if routed, err := adminRoute(); err != nil {
			return err
		} else if routed {
			reply, err := callAdminService(adminRequest{Op: adminList})
			if err != nil {
				return err
			}
			// The agent read orders.json; this elevated process reads nothing
			// from the agent home (SPEC §3.6).
			listed = runnerList{Runners: reply.Runners, Local: fromAPI(reply.Runners), NoDiscovery: reply.NoDiscovery, Orders: reply.Orders}
		} else if listed, err = localRunners(context.Background(), home, ListProcesses); err != nil {
			return err
		}
		if listed.NoDiscovery {
			fmt.Fprintln(os.Stderr, noDiscoveryNote)
		}
		if *asJSON {
			return cliutil.WriteJSON(os.Stdout, api.List[api.LocalRunner]{Items: listed.Runners})
		}
		printTable(os.Stdout, listed.Local, listed.Orders)
		return nil
	case "observe":
		return observe(home, args[1:])
	case "unobserve":
		return unobserve(home, args[1:])
	case "add":
		flags := quietFlags("runner add")
		repo := flags.String("repo", "", "GitHub repository owner/repo")
		labels := flags.String("labels", "", "one role label (e.g. size-s or size-m; defaults to ci) plus any as-<slug> rule labels, comma-separated; GitHub's self-hosted, OS and arch labels are added unless --no-default-labels is given")
		noDefault := flags.Bool("no-default-labels", false, "register without GitHub's self-hosted, OS and arch labels: the runner has only the labels in --labels, which must name its role")
		count := flags.Int("count", 1, "runners to create (1-8)")
		stdin := flags.String("token", "", "\"-\" reads the registration token from stdin")
		tokenFile := flags.String("token-file", "", "read the registration token from this file")
		checksum := flags.String("sha256", "", "trusted SHA-256 of the runner archive when the release has no digest")
		asJSON := flags.Bool("json", false, "print one JSON object; runner output goes to stderr")
		if err := cliutil.Parse(flags, args[1:], os.Stdout, os.Stderr); err != nil {
			return err
		}
		if flags.NArg() != 0 || (*stdin != "" && *stdin != "-") {
			return cliutil.Usagef("invalid runner add options; pass the registration token with --token - (stdin) or --token-file FILE, never as an argument")
		}
		if *stdin != "" && *tokenFile != "" {
			return cliutil.Usagef("use either --token - or --token-file, not both")
		}
		spec := api.RunnerSpec{Repo: *repo, NoDefaultLabels: *noDefault, Count: *count}
		if *count < 1 || *count > 8 {
			return cliutil.Usagef("--count must be between 1 and 8")
		}
		spec.Labels = splitLabels(*labels)
		if err := validateLabels(spec); err != nil {
			return cliutil.Wrap(cliutil.Usage, err)
		}
		if os.Geteuid() == 0 {
			return errors.New("runner add must run as the runner's non-root user, not root; rerun it as that user")
		}
		token, err := readRunnerToken(*stdin, *tokenFile)
		if err != nil {
			return err
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		var out io.Writer = os.Stdout
		if *asJSON {
			out = os.Stderr
		}
		added, err := addLocal(ctx, home, spec, nil, token, *checksum, out)
		if *asJSON && (err == nil || len(added) > 0) {
			if added == nil {
				added = []api.AddedRunner{}
			}
			if werr := cliutil.WriteJSON(os.Stdout, api.RunnerAddResult{Runners: added}); werr != nil {
				return werr
			}
			if err != nil {
				return cliutil.MarkReported(err)
			}
		}
		return err
	case "remove":
		if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
			fmt.Println("usage: agentsmith runner remove NAME [--token - | --token-file FILE] [--force]")
			return flag.ErrHelp
		}
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return cliutil.Usagef("usage: agentsmith runner remove NAME [--token - | --token-file FILE] [--force]")
		}
		flags := quietFlags("runner remove")
		stdin := flags.String("token", "", "\"-\" reads a removal token from stdin")
		tokenFile := flags.String("token-file", "", "read the removal token from this file")
		force := flags.Bool("force", false, "remove even while the runner is busy")
		if err := cliutil.Parse(flags, args[2:], os.Stdout, os.Stderr); err != nil {
			return err
		}
		if flags.NArg() != 0 || (*stdin != "" && *stdin != "-") || (*stdin != "" && *tokenFile != "") {
			return cliutil.Usagef("invalid runner remove options; pass the removal token with --token - (stdin) or --token-file FILE")
		}
		if os.Geteuid() == 0 {
			return errors.New("runner remove must run as the runner's non-root user, not root; rerun it as that user")
		}
		var token string
		if *stdin != "" || *tokenFile != "" {
			if token, err = readRunnerToken(*stdin, *tokenFile); err != nil {
				return err
			}
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		remove := removal{list: ListProcesses, stop: stopWrapper, unregister: unregisterRunner}
		return remove.run(ctx, home, args[1], token, *force, os.Stdout)
	default:
		return usage
	}
}

// readRunnerToken reads a GitHub runner token from stdin ("-"), a file, or
// AGENTSMITH_RUNNER_TOKEN, in that order.
func readRunnerToken(stdin, file string) (string, error) {
	switch {
	case stdin == "-":
		if cliutil.IsTerminal(os.Stdin) {
			return "", cliutil.Usagef("--token - reads stdin, which is a terminal; pipe the token in or use --token-file FILE")
		}
		token, err := config.ReadToken(os.Stdin)
		return token, cliutil.Wrap(cliutil.Usage, err)
	case file != "":
		return cliutil.ReadSecretFile(file, 4096)
	}
	return strings.TrimSpace(os.Getenv("AGENTSMITH_RUNNER_TOKEN")), nil
}

// ToAPI converts local runners to their --json form.
func ToAPI(local []Local) []api.LocalRunner {
	out := make([]api.LocalRunner, 0, len(local))
	for _, r := range local {
		state := r.RunnerState
		state.Name, state.Scope = printable(state.Name), printable(state.Scope)
		root := r.Root
		if !KnownRoot(root) {
			root = ""
		}
		out = append(out, api.LocalRunner{RunnerState: state, State: localState(r), Root: root})
	}
	return out
}

func localState(r Local) string {
	switch {
	case r.Removing:
		return api.LocalRemoving
	case r.Busy:
		return api.LocalBusy
	case r.Listener:
		return api.LocalOnline
	case r.Failing:
		return api.LocalFailing
	}
	return api.LocalOffline
}

func splitLabels(raw string) []string {
	var labels []string
	if raw != "" {
		for label := range strings.SplitSeq(raw, ",") {
			labels = append(labels, strings.TrimSpace(label))
		}
	}
	return labels
}

const unobserveNotice = "removing the entry makes AgentSmith stop treating that folder as an observed runner and can reopen managed admission; remove the runner's folder first and keep the entry while the folder exists"

func unobserve(home string, args []string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println("usage: agentsmith runner unobserve ROOT")
		fmt.Println(unobserveNotice)
		return flag.ErrHelp
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return cliutil.Usagef("usage: agentsmith runner unobserve ROOT")
	}
	root, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	if err := validateObserveRoot("", root); err != nil {
		return err
	}
	routed, err := adminRoute()
	if err != nil {
		return err
	}
	fmt.Println(unobserveNotice)
	if routed {
		reply, err := callAdminService(adminRequest{Op: adminUnobserve, Root: root})
		if err == nil && reply.Removed != nil {
			fmt.Printf("observe entry removed: name %q id %d\n", printable(reply.Removed.Name), reply.Removed.ID)
		}
		return err
	}
	removed, err := applyUnobserve(home, root)
	if err == nil {
		log.Printf("observe entry removed: name %q id %d", printable(removed.Name), removed.ID)
	}
	return err
}

func observe(home string, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cliutil.Usagef("usage: agentsmith runner observe ROOT --name NAME [--repo owner/repo | --repo owner] [--id GITHUB_RUNNER_ID]; give --repo for the runner's jobs to be attributed to this machine, --id alone is not enough")
	}
	flags := quietFlags("observe")
	name := flags.String("name", "", "")
	repo := flags.String("repo", "", "")
	id := flags.Int64("id", 0, "")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
		return cliutil.Usagef("observe requires --name NAME, an optional --id GITHUB_RUNNER_ID (0 or more) and an optional --repo owner/repo | --repo owner (needed for the runner's jobs to be attributed to this machine)")
	}
	root, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	// The same validator runs here and, on the admin path, in the agent.
	entry := config.Observed{Root: root, Name: *name, Repo: *repo, ID: *id}
	if err := validateObserve(home, entry); err != nil {
		return err
	}
	if routed, err := adminRoute(); err != nil {
		return err
	} else if routed {
		if _, err := callAdminService(adminRequest{Op: adminObserve, Observe: &entry}); err != nil {
			return err
		}
		fmt.Println("the agentsmith-agent service stored the observe entry in agent.json; the agent's runner discovery picks it up on its next tick")
		return nil
	}
	return applyObserve(home, entry)
}

// validObserveScope accepts no scope, a repository runner's owner/repo, or an
// organization (or user) runner's owner alone (SPEC.md §3.2).
func validObserveScope(scope string) bool {
	return scope == "" || (len(scope) <= 256 && (validRepo(scope) || repoPart.MatchString(scope)))
}

func quietFlags(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

// PrintTable prints the local runners; KIND reads "managed (order)" for a
// runner a provision order created (SPEC.md §3.5).
func PrintTable(out io.Writer, home string, local []Local) {
	printTable(out, local, orderRunners(home))
}

// orderRunners names the runners a registered provision order created.
func orderRunners(home string) []string {
	var names []string
	if records, err := provision.ReadRecords(home); err == nil {
		for _, r := range records {
			if r.Kind == api.ProvisionAdd && r.State == api.ProvisionRegistered {
				names = append(names, r.RunnerNames...)
			}
		}
	}
	return names
}

func printTable(out io.Writer, local []Local, orders []string) {
	byOrder := map[string]bool{}
	for _, name := range orders {
		byOrder[name] = true
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSCOPE\tKIND\tSTATE\tLABELS\tROOT")
	for _, r := range local {
		name := r.Name
		if name == "" {
			name = "(unnamed runner)"
		}
		// Only a runner that AgentSmith registered has labels known here.
		kind, state, labels := "observed", localState(r), []string{"-"}
		if r.Managed {
			kind, labels = "managed", registeredLabels(r)
			if byOrder[r.Name] {
				kind = "managed (order)"
			}
		}
		root := r.Root
		if !KnownRoot(root) {
			root = "(unknown root)"
			kind = "observed (flagged)"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", printable(name), printable(r.Scope), kind, state, printable(strings.Join(labels, ",")), printable(root))
	}
	_ = table.Flush()
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// registeredLabels are all labels a managed runner was registered with:
// GitHub's defaults for this machine, unless it was added without them, and
// the ones it was given.
func registeredLabels(r Local) []string {
	if r.NoDefaultLabels {
		return r.Labels
	}
	return append(runnername.GitHubLabels(runtime.GOOS, runtime.GOARCH), r.Labels...)
}
