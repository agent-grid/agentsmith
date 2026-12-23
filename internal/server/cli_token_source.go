package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

const tokenSourceUsage = "usage: agentsmith server github token-source set (--url URL [--credential-file FILE] | -- /path/to/program [ARG...]) | check | clear"

// tokenSourceCmd handles `server github token-source ...` (SPEC.md §4.1.1).
func (c *cli) tokenSourceCmd(args []string) error {
	if len(args) == 0 {
		return cliutil.Usagef("%s", tokenSourceUsage)
	}
	switch args[0] {
	case "set":
		return c.tokenSourceSet(args[1:])
	case "check":
		return c.tokenSourceCheck(args[1:])
	case "clear":
		return c.tokenSourceClear(args[1:])
	}
	return cliutil.Usagef("%s", tokenSourceUsage)
}

// openTokenSource is openAdmin for a command that writes server.json or runs
// what the server runs: as another account the file would become unreadable to
// the server, and the check would say nothing about it.
func openTokenSource(dataDir, command string) (Config, *store.Store, error) {
	dir, err := resolveDataDir(dataDir)
	if err != nil {
		return Config{}, nil, err
	}
	if err := refuseForeignRoot(dir, "server github token-source "+command); err != nil {
		return Config{}, nil, err
	}
	return openAdmin(dir)
}

func (c *cli) tokenSourceSet(args []string) error {
	fs := c.flagSet("github token-source set")
	dataDir := fs.String("data-dir", "", "data directory")
	address := fs.String("url", "", "https URL that answers with a token")
	credentialFile := fs.String("credential-file", "", "with --url: read the credential to call it with from this file instead of stdin")
	noCheck := fs.Bool("no-check", false, "save it without asking for a token first")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	src := tokenSourceConfig{Command: fs.Args(), URL: *address}
	switch {
	case !src.configured():
		return cliutil.Usagef("%s", tokenSourceUsage)
	case *address != "" && fs.NArg() > 0:
		return cliutil.Usagef("give either --url or a command, not both; the credential for the URL goes on stdin or in --credential-file, never in the arguments")
	case *address == "" && *credentialFile != "":
		return cliutil.Usagef("--credential-file goes with --url")
	}
	if err := src.validate(); err != nil {
		return cliutil.Wrap(cliutil.Usage, err)
	}
	var credential string
	if src.URL != "" {
		var err error
		if credential, err = c.tokenCredential(*credentialFile); err != nil {
			return err
		}
	} else if err := checkProgram(src.Command[0]); err != nil {
		return cliutil.Wrap(cliutil.Usage, err)
	}
	cfg, st, err := openTokenSource(*dataDir, "set")
	if err != nil {
		return err
	}
	defer st.Close()
	if !*noCheck {
		if err := c.tryTokenSource(src, credential); err != nil {
			return fmt.Errorf("%w; nothing was changed (--no-check saves it anyway)", err)
		}
	}
	ctx := context.Background()
	if src.URL != "" {
		if err := st.PutSecret(ctx, store.SecretGitHubTokenURL, credential); err != nil {
			return err
		}
	}
	cfg.GitHubTokenCommand, cfg.GitHubTokenURL = src.Command, src.URL
	if err := c.writeConfig(cfg); err != nil {
		return fmt.Errorf("writing %s: %w", configPath(cfg.DataDir), err)
	}
	if src.URL == "" {
		if err := st.DeleteSecret(ctx, store.SecretGitHubTokenURL); err != nil {
			return err
		}
	}
	fmt.Fprintf(c.stdout, "GitHub App token source saved in %s. Restart the server to use it.\n", configPath(cfg.DataDir))
	return nil
}

// tokenCredential reads the credential for the URL.
func (c *cli) tokenCredential(file string) (string, error) {
	var raw string
	var err error
	switch {
	case file != "":
		raw, err = cliutil.ReadSecretFile(file, maxTokenCredential)
	case c.stdinTTY():
		return "", cliutil.Usagef("refusing to read a credential from the terminal (it would echo); pipe it in, or use --credential-file FILE")
	default:
		raw, err = c.readSecretStdin(maxTokenCredential)
	}
	if err != nil {
		return "", err
	}
	if !validTokenCredential(raw) {
		return "", cliutil.Usagef("the credential for the URL is empty or has spaces or control characters; pipe it on stdin or give --credential-file FILE")
	}
	return raw, nil
}

// validTokenCredential: one printable ASCII word, as a header needs it.
func validTokenCredential(s string) bool {
	for _, r := range s {
		if r <= ' ' || r > '~' {
			return false
		}
	}
	return s != ""
}

// checkProgram says whether path is a program this account can start.
func checkProgram(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return errors.New("the token command's program does not exist or cannot be read")
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return errors.New("the token command's program is not an executable file")
	}
	return nil
}

// tryTokenSource gets one token, has GitHub accept it and forgets it. What the
// command writes to stderr is shown: it is the operator's own program.
func (c *cli) tryTokenSource(src tokenSourceConfig, credential string) error {
	ctx := context.Background()
	tok, err := src.fetchToken(ctx, credential, c.stderr, time.Now)
	if err != nil {
		return err
	}
	client, err := github.New(c.githubBase, tok.token, api.Version)
	if err != nil {
		return err
	}
	repos, err := client.CheckInstallation(ctx)
	if err != nil {
		return fmt.Errorf("the source gave a token, but GitHub did not accept it: %w", err)
	}
	fmt.Fprintf(c.stdout, "The token source works: GitHub accepts its token, which can read %d repositories and expires %s.\n",
		repos, tok.expiresAt.Format(time.RFC3339))
	return nil
}

func (c *cli) tokenSourceCheck(args []string) error {
	fs := c.flagSet("github token-source check")
	dataDir := fs.String("data-dir", "", "data directory")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("%s", tokenSourceUsage)
	}
	cfg, st, err := openTokenSource(*dataDir, "check")
	if err != nil {
		return err
	}
	defer st.Close()
	src := cfg.tokenSource()
	if !src.configured() {
		return cliutil.Errorf(cliutil.NotConfigured, "no GitHub App token source is configured; run `agentsmith server github token-source set`")
	}
	credential, _, err := st.GetSecret(context.Background(), store.SecretGitHubTokenURL)
	if err != nil {
		return err
	}
	return c.tryTokenSource(src, credential)
}

func (c *cli) tokenSourceClear(args []string) error {
	fs := c.flagSet("github token-source clear")
	dataDir := fs.String("data-dir", "", "data directory")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("%s", tokenSourceUsage)
	}
	cfg, st, err := openTokenSource(*dataDir, "clear")
	if err != nil {
		return err
	}
	defer st.Close()
	had := cfg.tokenSource().configured()
	if had {
		cfg.GitHubTokenCommand, cfg.GitHubTokenURL = nil, ""
		if err := c.writeConfig(cfg); err != nil {
			return fmt.Errorf("writing %s: %w", configPath(cfg.DataDir), err)
		}
	}
	if err := st.DeleteSecret(context.Background(), store.SecretGitHubTokenURL); err != nil {
		return err
	}
	if !had {
		fmt.Fprintln(c.stdout, "No GitHub App token source is configured.")
		return nil
	}
	fmt.Fprintln(c.stdout, "GitHub App token source removed. Restart the server: it then polls with the GitHub login, when there is one.")
	return nil
}

var appIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// appToken handles `server github app-token`, the reference signer: it signs
// with a GitHub App's private key and prints one installation token in the
// form a token source answers in. It opens no data dir and stores nothing.
func (c *cli) appToken(args []string) error {
	fs := c.flagSet("github app-token")
	appID := fs.String("app-id", "", "the App ID or Client ID of the GitHub App")
	installation := fs.Int64("installation-id", 0, "the App's installation to make a token for")
	keyFile := fs.String("key-file", "", "the App's private key (PEM), readable by this account only")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || !appIDRE.MatchString(*appID) || *installation <= 0 || *keyFile == "" {
		return cliutil.Usagef("usage: agentsmith server github app-token --app-id ID --installation-id ID --key-file FILE")
	}
	raw, err := cliutil.ReadSecretFile(*keyFile, 16<<10)
	if err != nil {
		return err
	}
	key, err := github.ParseAppKey([]byte(raw))
	if err != nil {
		return cliutil.Usagef("--key-file: %v; give the .pem file GitHub made for the App", err)
	}
	jwt, err := github.AppJWT(key, *appID, time.Now())
	if err != nil {
		return err
	}
	client, err := github.New(c.githubBase, jwt, api.Version)
	if err != nil {
		return err
	}
	tok, err := client.CreateInstallationToken(context.Background(), *installation)
	var he *github.HTTPError
	switch {
	case errors.As(err, &he) && he.Status == 401:
		return errors.New("GitHub refused the App's signature: check the App ID, that the key belongs to this App, and this machine's clock")
	case errors.As(err, &he) && he.Status == 404:
		return errors.New("GitHub knows no such installation of this App: check the installation ID")
	case err != nil:
		return fmt.Errorf("could not make an installation token: %w", err)
	}
	return json.NewEncoder(c.stdout).Encode(tok)
}
