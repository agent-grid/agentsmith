package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

const burstCredentialUsage = "usage: agentsmith server burst set-credential azure|github < credential | clear-credential azure|github"

// burst: `server burst set-credential|clear-credential azure|github`, the two
// credentials of on-demand VMs (SPEC.md §3.8). They are set only here.
func (c *cli) burst(args []string) error {
	// Never echo an argument: it may be the credential.
	if len(args) == 0 || args[0] != "set-credential" && args[0] != "clear-credential" {
		return cliutil.Usagef(burstCredentialUsage)
	}
	verb := args[0]
	fs := c.flagSet("burst " + verb)
	dataDir := fs.String("data-dir", "", "data directory")
	if len(args) == 2 && (args[1] == "-h" || args[1] == "--help") {
		return c.parse(fs, args[1:])
	}
	pos, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return cliutil.Usagef(burstCredentialUsage)
	}
	var key, what string
	switch pos[0] {
	case "azure":
		key, what = store.SecretBurstAzure, "Azure client secret"
	case "github":
		key, what = store.SecretBurstGitHub, "GitHub token for on-demand runners"
	default:
		return cliutil.Usagef(burstCredentialUsage)
	}
	if verb == "clear-credential" {
		return c.burstClearCredential(*dataDir, key, what)
	}
	// A terminal would echo it into scrollback: accept piped input only.
	if c.stdinTTY() {
		return cliutil.Usagef("refusing to read a credential from the terminal (it would echo); pipe it in, e.g. `pbpaste | agentsmith server burst set-credential %s`", pos[0])
	}
	raw, err := c.readSecretStdin(4096)
	if err != nil {
		return err
	}
	value, err := cleanBurstCredential(raw)
	if err != nil {
		return cliutil.Usagef("%s: %v; pipe it on stdin", what, err)
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetBurstCredential(context.Background(), key, value, store.ActorCLI, time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s saved.\n", what)
	return nil
}

func (c *cli) burstClearCredential(dataDir, key, what string) error {
	_, st, err := openAdmin(dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	found, err := st.ClearBurstCredential(context.Background(), key, store.ActorCLI, time.Now())
	switch {
	case errors.Is(err, store.ErrBurstVMsExist):
		return fmt.Errorf("%w, and deleting them needs this credential: the %s stays", err, what)
	case err != nil:
		return fmt.Errorf("the %s stays: %w", what, err)
	case !found:
		fmt.Fprintf(c.stdout, "No %s is stored.\n", what)
	default:
		fmt.Fprintf(c.stdout, "%s removed. To revoke it, delete it where it was created too.\n", what)
	}
	return nil
}

// cleanBurstCredential trims and bounds a credential. It goes into a request
// header or a form, so it is one line of printable ASCII without spaces. An
// error never holds the value.
func cleanBurstCredential(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		return "", errors.New("it is empty")
	case len(v) > maxGitHubTokenLen:
		return "", fmt.Errorf("it is longer than %d bytes", maxGitHubTokenLen)
	case strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r > '~' }):
		return "", errors.New("it has a line break, a space or another character that a credential can't have")
	}
	return v, nil
}
