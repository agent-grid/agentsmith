package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

const apiTokenUsage = "usage: agentsmith server api-token create --name NAME [--scope read|operate] [--tools TOOL,...] [--expires DAYS] [--json] | list [--json] | revoke ID"

// apiTokenCmd handles `agentsmith server api-token …` (SPEC.md §5.5), for a
// headless dashboard host. It runs as the dashboard's account with direct
// access to the database, so it needs no password.
func (c *cli) apiTokenCmd(args []string) error {
	if len(args) == 0 {
		return cliutil.Usagef(apiTokenUsage)
	}
	switch args[0] {
	case "create":
		return c.apiTokenCreate(args[1:])
	case "list":
		return c.apiTokenList(args[1:])
	case "revoke":
		return c.apiTokenRevoke(args[1:])
	}
	return cliutil.Usagef(apiTokenUsage)
}

// apiTokenJSON is the CLI's JSON form of a token row.
type apiTokenJSON struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`
	Tools      []string   `json:"tools,omitempty"`
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Token      string     `json:"token,omitempty"` // create only
	MCPURL     string     `json:"mcp_url,omitempty"`
}

func apiTokenOut(t store.APITokenRow, now time.Time) apiTokenJSON {
	return apiTokenJSON{ID: t.ID, Name: t.Name, Scope: t.Scope, Tools: t.Tools, State: apiTokenState(t, now),
		CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt}
}

func parseExpiresDays(v string) (int, error) {
	switch strings.TrimSpace(v) {
	case "30d":
		return 30, nil
	case "":
		return 0, nil
	case "7d":
		return 7, nil
	case "90d":
		return 90, nil
	case "365d", "1y":
		return 365, nil
	}
	return 0, cliutil.Usagef("--expires must be 30d, 90d or 365d for a read token, or 7d or 30d for an operate token")
}

func (c *cli) apiTokenCreate(args []string) error {
	fs := c.flagSet("api-token create")
	dataDir := fs.String("data-dir", "", "data directory")
	name := fs.String("name", "", "a label for the token, such as the agent that will use it")
	scope := fs.String("scope", store.APIScopeRead, "read or operate")
	tools := fs.String("tools", "", "comma-separated operate tool names")
	expires := fs.String("expires", "", "read: 30d, 90d (default), 365d; operate: 7d (default), 30d")
	asJSON := fs.Bool("json", false, "print one JSON object {id, token, mcp_url, …}")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server help`")
	}
	days, err := parseExpiresDays(*expires)
	if err != nil {
		return err
	}
	if _, err := checkAPITokenName(*name); err != nil {
		return cliutil.Usagef("--name: %s", err.Error())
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
	req := api.APITokenCreate{Name: *name, Scope: *scope, ExpiresDays: days}
	if *tools != "" {
		req.Tools = strings.Split(*tools, ",")
		for i := range req.Tools {
			req.Tools[i] = strings.TrimSpace(req.Tools[i])
		}
	}
	row, tok, err := srv.createAPIToken(context.Background(), req, store.ActorCLI, "")
	switch {
	case errors.Is(err, store.ErrMCPOperateDisabled):
		return cliutil.Usagef("MCP operate is disabled; run `agentsmith server mcp-operate on` on the dashboard host")
	case errors.Is(err, store.ErrTooManyAPITokens):
		return cliutil.Usagef("%d API tokens are active; revoke one first", store.MaxActiveAPITokens)
	case errors.Is(err, store.ErrAPITokenRate):
		return cliutil.Usagef("%d API tokens were created in the last hour; try again later", store.MaxAPITokensPerHour)
	case err != nil:
		var ie *apiTokenInputError
		if errors.As(err, &ie) {
			return cliutil.Usagef("%s", ie.msg)
		}
		return err
	}
	mcpURL := strings.TrimRight(cfg.PublicURL, "/") + "/mcp"
	if *asJSON {
		out := apiTokenOut(row, srv.Now())
		out.Token, out.MCPURL = tok, mcpURL
		return cliutil.WriteJSON(c.stdout, out)
	}
	scopeLabel := "Read-only"
	if row.Scope == store.APIScopeOperate {
		scopeLabel = "Operate"
	}
	fmt.Fprintf(c.stderr, "%s API token %s created; it expires %s. It is shown once: store it like a password.\n"+
		"Save it where the agent runs with `agentsmith mcp login %s`, then add `agentsmith mcp %s` to the agent's MCP client (MCP URL: %s).\n",
		scopeLabel, row.ID, row.ExpiresAt.Format(time.RFC3339), cfg.PublicURL, cfg.PublicURL, mcpURL)
	fmt.Fprintln(c.stdout, tok)
	return nil
}

func (c *cli) apiTokenList(args []string) error {
	fs := c.flagSet("api-token list")
	dataDir := fs.String("data-dir", "", "data directory")
	asJSON := fs.Bool("json", false, "print a JSON array")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return cliutil.Usagef("unexpected argument; run `agentsmith server help`")
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := st.ListAPITokens(context.Background())
	if err != nil {
		return err
	}
	now := time.Now()
	out := make([]apiTokenJSON, 0, len(rows))
	for _, r := range rows {
		out = append(out, apiTokenOut(r, now))
	}
	if *asJSON {
		return cliutil.WriteJSON(c.stdout, out)
	}
	if len(out) == 0 {
		fmt.Fprintln(c.stdout, "No API tokens.")
		return nil
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSCOPE\tSTATE\tCREATED\tEXPIRES\tLAST USED")
	for _, t := range out {
		used := "never"
		if t.LastUsedAt != nil {
			used = t.LastUsedAt.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Scope, t.State,
			t.CreatedAt.Format(time.RFC3339), t.ExpiresAt.Format(time.RFC3339), used)
	}
	return tw.Flush()
}

func (c *cli) apiTokenRevoke(args []string) error {
	fs := c.flagSet("api-token revoke")
	dataDir := fs.String("data-dir", "", "data directory")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !strings.HasPrefix(fs.Arg(0), "tk_") {
		return cliutil.Usagef("usage: agentsmith server api-token revoke ID (tk_…, from `api-token list`)")
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.RevokeAPIToken(context.Background(), fs.Arg(0), time.Now(), store.ActorCLI); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "API token %s revoked; its next request gets 401.\n", fs.Arg(0))
	return nil
}

// mcpOperateCmd changes the opt-in as the dashboard's data-directory owner.
func (c *cli) mcpOperateCmd(args []string) error {
	fs := c.flagSet("mcp-operate")
	dataDir := fs.String("data-dir", "", "data directory")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || (pos[0] != "on" && pos[0] != "off") {
		return cliutil.Usagef("usage: agentsmith server mcp-operate on|off [--data-dir DIR]")
	}
	_, st, err := openAdmin(*dataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.SetMCPOperate(context.Background(), pos[0] == "on", store.ActorCLI, "", time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "MCP operate is %s.\n", pos[0])
	return nil
}
