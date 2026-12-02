package runner

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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
)

func Main(args []string) error {
	usage := cliutil.Usagef("usage: agentsmith runner list|observe|add|remove; run `agentsmith help`")
	if len(args) == 0 {
		return usage
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println("usage: agentsmith runner list [--json] | add --repo o/r [--labels a,b] [--count N] [--no-default-labels] [--token - | --token-file F] [--json]")
		fmt.Println("       agentsmith runner remove NAME [--token - | --token-file F] [--force] | observe ROOT --name NAME [--repo o/r] [--id N]")
		return flag.ErrHelp
	}
	if len(args) == 1 && args[0] == "launch" {
		return launchRunner()
	}
	if len(args) == 1 && args[0] == "host" {
		return runHostService()
	}
	if args[0] == "managed-console" {
		return managedConsole(args[1:])
	}
	if args[0] == "console-break" {
		return consoleBreak(args[1:])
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
		if runtime.GOOS == "windows" {
			r, err := AdminCall(context.Background(), AdminRequest{Op: "list", JSON: *asJSON})
			if err == nil {
				fmt.Fprint(os.Stdout, r.Output)
			}
			return err
		}
		cfg, err := config.Load(home)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		processes, err := ListProcesses(context.Background())
		if err != nil {
			return errors.New("runner discovery failed: `ps` did not run; check that ps is on PATH")
		}
		local := Snapshot(home, cfg, processes)
		if *asJSON {
			return cliutil.WriteJSON(os.Stdout, api.List[api.LocalRunner]{Items: ToAPI(local)})
		}
		PrintTable(os.Stdout, home, local)
		return nil
	case "observe":
		return observe(home, args[1:])
	case "add":
		flags := quietFlags("runner add")
		repo := flags.String("repo", "", "GitHub repository owner/repo")
		labels := flags.String("labels", "", "one role label (default ci; e.g. overflow-ci) plus any as-<slug> rule labels, comma-separated (GitHub's self-hosted, OS and arch labels are always kept)")
		noDefault := flags.Bool("no-default-labels", false, "no longer supported: new runners keep GitHub's default labels")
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
		if runtime.GOOS != "windows" && runnerEUID() == 0 {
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
		var added []api.AddedRunner
		if runtime.GOOS == "windows" {
			var r AdminReply
			r, err = AdminCall(ctx, AdminRequest{Op: "add", Spec: spec, Token: token, Digest: *checksum})
			added = r.Added
			if err == nil && !*asJSON {
				for _, a := range added {
					fmt.Fprintf(out, "Managed runner added: %s\n", a.Name)
				}
			}
		} else {
			added, err = Add(ctx, home, spec, nil, token, *checksum, out)
		}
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
		if runtime.GOOS != "windows" && runnerEUID() == 0 {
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
		if runtime.GOOS == "windows" {
			_, err := AdminCall(ctx, AdminRequest{Op: "remove", Name: args[1], Token: token})
			return err
		}
		remove := removal{list: managementProcesses, stop: stopWrapper, unregister: unregisterRunner}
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
		out = append(out, api.LocalRunner{RunnerState: state, State: localState(r), Root: r.Root})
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

func observe(home string, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return cliutil.Usagef("usage: agentsmith runner observe ROOT --name NAME [--repo owner/repo] [--id GITHUB_RUNNER_ID]")
	}
	flags := quietFlags("observe")
	name := flags.String("name", "", "")
	repo := flags.String("repo", "", "")
	id := flags.Int64("id", 0, "")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || strings.TrimSpace(*name) == "" ||
		*id < 0 || len(*name) > 256 || (*repo != "" && !validRepo(*repo)) || len(*repo) > 256 {
		return cliutil.Usagef("observe requires --name NAME and an optional --repo owner/repo")
	}
	root, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	key := physicalRoot(root)
	record := config.Observed{Root: root, Name: *name, Repo: *repo, ID: *id}
	return config.Update(home, func(cfg *config.Config) error {
		for i := range cfg.Observe {
			if physicalRoot(cfg.Observe[i].Root) == key {
				cfg.Observe[i] = record
				return nil
			}
		}
		cfg.Observe = append(cfg.Observe, record)
		return nil
	})
}

func quietFlags(name string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

// PrintTable prints the local runners; KIND reads "managed (order)" for a
// runner a provision order created (SPEC.md §3.5).
func PrintTable(out io.Writer, home string, local []Local) {
	byOrder := map[string]bool{}
	if records, err := provision.ReadRecords(home); err == nil {
		for _, r := range records {
			if r.Kind == api.ProvisionAdd && r.State == api.ProvisionRegistered {
				for _, name := range r.RunnerNames {
					byOrder[name] = true
				}
			}
		}
	}
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSCOPE\tKIND\tSTATE\tROOT")
	for _, r := range local {
		name := r.Name
		if name == "" {
			name = "(unnamed runner)"
		}
		kind, state := "observed", localState(r)
		if r.Managed {
			kind = "managed"
			if byOrder[r.Name] {
				kind = "managed (order)"
			}
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", printable(name), printable(r.Scope), kind, state, printable(r.Root))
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
