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
	"strings"
	"syscall"
	"text/tabwriter"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

func Main(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: agentsmith runner list|observe|add|remove")
	}
	home, err := config.Home()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("usage: agentsmith runner list")
		}
		cfg, err := config.Load(home)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		processes, err := ListProcesses(context.Background())
		if err != nil {
			return errors.New("runner discovery failed")
		}
		PrintTable(os.Stdout, Snapshot(home, cfg, processes))
		return nil
	case "observe":
		return observe(home, args[1:])
	case "add":
		flags := quietFlags("add")
		repo := flags.String("repo", "", "")
		labels := flags.String("labels", "", "")
		noDefault := flags.Bool("no-default-labels", false, "")
		count := flags.Int("count", 1, "")
		stdin := flags.String("token", "", "")
		checksum := flags.String("sha256", "", "")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || (*stdin != "" && *stdin != "-") {
			return errors.New("invalid runner add options; use --token - to read from stdin")
		}
		spec := api.RunnerSpec{Repo: *repo, NoDefaultLabels: *noDefault, Count: *count}
		if *count < 1 {
			return errors.New("runner count must be between 1 and 8")
		}
		spec.Labels = splitLabels(*labels)
		if err := validateLabels(spec); err != nil {
			return err
		}
		if os.Geteuid() == 0 {
			return errors.New("runner add must run as the runner's non-root user")
		}
		token := strings.TrimSpace(os.Getenv("AGENTSMITH_RUNNER_TOKEN"))
		if *stdin == "-" {
			token, err = config.ReadToken(os.Stdin)
			if err != nil {
				return err
			}
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return Add(ctx, home, spec, token, *checksum, os.Stdout)
	case "remove":
		if len(args) < 2 {
			return errors.New("usage: agentsmith runner remove NAME [--token -] [--force]")
		}
		flags := quietFlags("remove")
		stdin := flags.String("token", "", "")
		force := flags.Bool("force", false, "")
		if flags.Parse(args[2:]) != nil || flags.NArg() != 0 || (*stdin != "" && *stdin != "-") {
			return errors.New("invalid runner remove options; use --token - to read from stdin")
		}
		if os.Geteuid() == 0 {
			return errors.New("runner remove must run as the runner's non-root user")
		}
		var token string
		if *stdin == "-" {
			token, err = config.ReadToken(os.Stdin)
			if err != nil {
				return err
			}
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		remove := removal{list: ListProcesses, stop: stopWrapper, unregister: unregisterRunner}
		return remove.run(ctx, home, args[1], token, *force, os.Stdout)
	default:
		return errors.New("usage: agentsmith runner list|observe|add|remove")
	}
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
		return errors.New("usage: agentsmith runner observe ROOT --name NAME [--repo owner/repo] [--id GITHUB_RUNNER_ID]")
	}
	flags := quietFlags("observe")
	name := flags.String("name", "", "")
	repo := flags.String("repo", "", "")
	id := flags.Int64("id", 0, "")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || strings.TrimSpace(*name) == "" ||
		*id < 0 || len(*name) > 256 || (*repo != "" && !validRepo(*repo)) || len(*repo) > 256 {
		return errors.New("observe requires --name NAME and an optional --repo owner/repo")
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

func PrintTable(out io.Writer, local []Local) {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSCOPE\tKIND\tSTATE\tROOT")
	for _, r := range local {
		name := r.Name
		if name == "" {
			name = "(unnamed runner)"
		}
		kind, state := "observed", "offline"
		if r.Managed {
			kind = "managed"
		}
		switch {
		case r.Removing:
			state = "removing"
		case r.Busy:
			state = "busy"
		case r.Listener:
			state = "online"
		case r.Failing:
			state = "failing"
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
