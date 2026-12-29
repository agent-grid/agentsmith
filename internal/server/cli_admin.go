package server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/store"
)

// openAdmin loads server.json and the database for an admin command.
func openAdmin(dataDir string) (Config, *store.Store, error) {
	dir, err := resolveDataDir(dataDir)
	if err != nil {
		return Config{}, nil, err
	}
	if err := securePaths(dir); err != nil {
		return Config{}, nil, err
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		return cfg, nil, err
	}
	st, err := openStore(dir)
	return cfg, st, err
}

func (c *cli) passwd(args []string) error {
	fs := c.flagSet("passwd")
	dataDir := fs.String("data-dir", "", "data directory")
	pwStdin := fs.Bool("password-stdin", false, "read the new password (8-72 bytes) from stdin")
	pwFile := fs.String("password-file", "", "write the generated password to this file (mode 0600) instead of printing it")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		// Never echo the argument: it may be a password.
		return cliutil.Usagef("unexpected argument: the password goes on stdin with --password-stdin, never in the arguments")
	}
	if *pwFile != "" {
		if err := cliutil.CheckNewSecretPath(*pwFile); err != nil {
			return err
		}
	}
	pw, err := c.passwordInput(*pwStdin, *pwFile)
	if err != nil {
		return err
	}
	if *pwFile != "" {
		dir, err := resolveDataDir(*dataDir)
		if err != nil {
			return err
		}
		final, err := passwordFileOutside(*pwFile, dir)
		if err != nil {
			return err
		}
		*pwFile = final // write exactly the path that was checked
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	// Without flags, piped stdin still sets the password (the original
	// interface); an empty or terminal stdin generates one.
	if !*pwStdin && *pwFile == "" && !c.stdinTTY() {
		if pw, err = c.readSecretStdin(1024); err != nil {
			return err
		}
		if pw != "" && (len(pw) < 8 || len(pw) > 72) {
			return cliutil.Usagef("the password must be 8-72 bytes")
		}
	}
	generated := pw == ""
	if generated {
		if pw, err = generatePassword(); err != nil {
			return err
		}
	}
	if *pwFile != "" {
		if err := cliutil.WriteSecretFile(*pwFile, pw); err != nil {
			return fmt.Errorf("%w; the admin password was not changed", err)
		}
	}
	revoked, err := resetAdminPassword(context.Background(), st, pw)
	if err != nil {
		return err
	}
	switch {
	case *pwFile != "":
		fmt.Fprintf(c.stdout, "New admin password written to %s (mode 0600).\n", absOrEmpty(*pwFile))
	case generated:
		fmt.Fprintf(c.stdout, "New admin password: %s\n", pw)
	}
	fmt.Fprintln(c.stdout, "Admin password updated; existing sessions were logged out.")
	if revoked > 0 {
		fmt.Fprintf(c.stdout, "Revoked %d API token(s); create new ones under Settings → Connect an agent.\n", revoked)
	}
	return nil
}

func (c *cli) tokenCreate(args []string) error {
	fs := c.flagSet("token create")
	dataDir := fs.String("data-dir", "", "data directory")
	ttl := fs.Duration("ttl", time.Hour, "token lifetime (max 168h; max 1h with --runner-repo)")
	uses := fs.Int("uses", 1, "how many machines may join with it (max 50; must be 1 with --runner-repo)")
	repo := fs.String("runner-repo", "", "create managed runners for this owner/repo on join (must be watched)")
	labels := fs.String("runner-labels", "", "comma-separated as-<slug> rule labels plus at most one role label such as size-m")
	count := fs.Int("runner-count", 1, "runners per machine (1–8)")
	noDefault := fs.Bool("no-default-labels", false, "refused: works only with `agentsmith runner add` on the machine itself")
	short := fs.Bool("short", false, "a short join link instead: single use, 15m by default (max 1h); prints curl -fsS <url>/join/<code> | sh")
	asJSON := fs.Bool("json", false, "print one JSON object {id, token, expires_at, command, windows[, short_command, powershell_command, powershell_short_command]}")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	ttlSet := false
	fs.Visit(func(f *flag.Flag) { ttlSet = ttlSet || f.Name == "ttl" })
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server token create -h`")
	}
	if *noDefault {
		return cliutil.Usagef("%s", runnername.NoDefaultLabelsRefused)
	}
	req := api.JoinTokenRequest{TTLMinutes: int(math.Ceil(ttl.Minutes())), Uses: *uses}
	if *short {
		req.Kind = api.JoinKindShort
		if !ttlSet {
			req.TTLMinutes = shortTTLDefault
		}
	}
	if req.TTLMinutes < 1 {
		return cliutil.Usagef("--ttl must be at least 1m")
	}
	if *repo != "" {
		spec := api.RunnerSpec{Repo: *repo, Count: *count}
		for _, l := range strings.Split(*labels, ",") {
			if l = strings.TrimSpace(l); l != "" {
				spec.Labels = append(spec.Labels, l)
			}
		}
		req.Runner = &spec
	} else if *labels != "" {
		return cliutil.Usagef("--runner-labels needs --runner-repo")
	}
	// Flags are checked before the data dir is opened (and its modes
	// tightened).
	if _, _, err := checkJoinTokenRequest(req); err != nil {
		return asUsage(err)
	}
	cfg, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	srv, err := New(cfg, st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	out, err := srv.createJoinToken(context.Background(), req, store.ActorCLI, "")
	if err != nil {
		return asUsage(err)
	}
	if *asJSON {
		return cliutil.WriteJSON(c.stdout, out)
	}
	// stdout is for scripts: the token alone on line 1, the command on line 2
	// (with --short: the short command on line 2, the full one on line 3).
	if out.ShortCommand != "" {
		fmt.Fprintf(c.stderr, "Join link created; it works once and expires %s. Run the command below on the new machine (line 3 is the full form, for a dashboard behind a proxy that logs URLs).\n", out.ExpiresAt.Format(time.RFC3339))
		fmt.Fprintln(c.stdout, out.Token)
		fmt.Fprintln(c.stdout, out.ShortCommand)
		fmt.Fprintln(c.stdout, out.Command)
		return nil
	}
	fmt.Fprintf(c.stderr, "Join token created; it expires %s. Run the command below on the new machine.\n", out.ExpiresAt.Format(time.RFC3339))
	fmt.Fprintln(c.stdout, out.Token)
	fmt.Fprintln(c.stdout, out.Command)
	return nil
}

func (c *cli) githubSetToken(args []string) error {
	fs := c.flagSet("github set-token")
	dataDir := fs.String("data-dir", "", "data directory")
	provision := fs.Bool("provision", false, "set the optional provision token (runner registration only)")
	tokenFile := fs.String("token-file", "", "read the token from this file instead of stdin")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		// Never echo the argument: it may be the token itself.
		return cliutil.Usagef("unexpected argument: the token goes on stdin or in --token-file, never in the arguments")
	}
	// A terminal would echo the token into scrollback: accept piped input only.
	if *tokenFile == "" && c.stdinTTY() {
		return cliutil.Usagef("refusing to read a token from the terminal (it would echo); pipe it in, e.g. `pbpaste | agentsmith server github set-token`, or use --token-file FILE")
	}
	var raw string
	var err error
	if *tokenFile != "" {
		raw, err = cliutil.ReadSecretFile(*tokenFile, 4096)
	} else {
		raw, err = c.readSecretStdin(4096)
	}
	if err != nil {
		return err
	}
	tok, err := cleanGitHubToken(raw)
	if err != nil {
		return cliutil.Usagef("GitHub token: %v; pipe the token on stdin or give --token-file FILE", err)
	}
	// Only now, with a valid token, open the data dir (which tightens modes).
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	key, kind := store.SecretGitHubToken, "poll"
	if *provision {
		key, kind = store.SecretGitHubProvisionToken, "provision"
	}
	if err := st.PutSecret(context.Background(), key, tok); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "GitHub %s token saved. A running server uses it from its next poll cycle.\n", kind)
	return nil
}

// githubClearToken: `server github clear-token --poll|--provision` removes a
// stored GitHub token. The app connection is not touched.
func (c *cli) githubClearToken(args []string) error {
	fs := c.flagSet("github clear-token")
	dataDir := fs.String("data-dir", "", "data directory")
	poll := fs.Bool("poll", false, "remove the poll token")
	provision := fs.Bool("provision", false, "remove the provision token (the remembered runner token)")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || *poll == *provision {
		return cliutil.Usagef("usage: agentsmith server github clear-token --poll|--provision")
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	key, kind := store.SecretGitHubToken, "poll"
	if *provision {
		key, kind = store.SecretGitHubProvisionToken, "provision"
	}
	_, found, err := st.GetSecret(context.Background(), key)
	if err != nil {
		return err
	}
	if !found {
		fmt.Fprintf(c.stdout, "No GitHub %s token is stored.\n", kind)
		return nil
	}
	if err := st.DeleteSecret(context.Background(), key); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "GitHub %s token removed. A running server stops using it from its next request. To revoke it, delete it on GitHub too.\n", kind)
	return nil
}

func (c *cli) watch(args []string) error {
	if len(args) == 0 {
		return cliutil.Usagef("usage: agentsmith server watch add|remove|list [owner/repo]")
	}
	verb := args[0]
	if verb != "list" && verb != "add" && verb != "remove" {
		return cliutil.Usagef("unknown watch command (add, remove, list)")
	}
	fs := c.flagSet("watch")
	dataDir := fs.String("data-dir", "", "data directory")
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	switch {
	case verb != "list" && verb != "add" && verb != "remove":
		return cliutil.Usagef("unknown watch command (add, remove, list)")
	case verb == "list" && len(pos) != 0:
		return cliutil.Usagef("usage: agentsmith server watch list")
	case verb != "list" && len(pos) != 1:
		return cliutil.Usagef("usage: agentsmith server watch %s owner/repo", verb)
	case verb != "list" && !validRepo(strings.ToLower(strings.TrimSpace(pos[0]))):
		return cliutil.Usagef("the repo must be owner/repo")
	}
	dir, err := resolveDataDir(*dataDir)
	if err != nil {
		return err
	}
	// Like server drain: never as another user, so sudo cannot leave
	// root-owned database files behind (SPEC.md §3.4).
	if err := checkDataDirOwner(dir); err != nil {
		return err
	}
	_, st, err := openAdmin(dir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	switch verb {
	case "list":
		cur, err := st.Settings(ctx)
		if err != nil {
			return err
		}
		for _, r := range cur.WatchedRepos {
			fmt.Fprintln(c.stdout, r)
		}
		return nil
	case "add", "remove":
		if len(pos) != 1 {
			return cliutil.Usagef("usage: agentsmith server watch %s owner/repo", verb)
		}
		repo := strings.ToLower(strings.TrimSpace(pos[0]))
		if !validRepo(repo) {
			return cliutil.Usagef("the repo must be owner/repo")
		}
		// Only watched_repos is read and written, in one transaction.
		next, err := st.UpdateWatchedRepos(ctx, func(cur []string) ([]string, error) {
			if verb == "add" {
				cur = append(cur, repo)
			} else {
				if !slices.ContainsFunc(cur, func(r string) bool { return strings.EqualFold(r, repo) }) {
					return nil, fmt.Errorf("%s is not watched", repo)
				}
				cur = slices.DeleteFunc(cur, func(r string) bool { return strings.EqualFold(r, repo) })
			}
			n, err := normalizeSettings(api.Settings{WatchedRepos: cur, PollIntervalS: 60, BackfillHours: 72})
			return n.WatchedRepos, err
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "Watching %d repos.\n", len(next))
		return nil
	}
	return cliutil.Usagef("unknown watch command (add, remove, list)")
}

// asUsage turns an input validation error (the HTTP API's 400) into a usage
// error (exit 2): the flags asked for something the server refuses.
func asUsage(err error) error {
	var ie *inputError
	if errors.As(err, &ie) {
		return cliutil.Usagef("%s", ie.msg)
	}
	return err
}
