package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

var errWindowsJoinUnavailable = errors.New("Windows installer unavailable")

func (s *Server) mcpJoinTools() []mcp.Tool {
	byID := mcp.Obj(map[string]mcp.Schema{
		"id": mcp.Int("Exact invitation id from create_join_command.").With("minimum", 1),
	}, "id")
	return []mcp.Tool{
		{
			Access:      mcp.OperateWriteTool,
			Name:        "create_join_command",
			Title:       "Create join command",
			Description: "Create a single-use invitation for one machine without a runner. The commands contain a secret. Never paste them into chat or logs. Only run on the machine the user requested.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"os":          mcp.Enum("Target OS. Omit for POSIX with a Windows alternative when available.", "linux", "darwin", "windows"),
				"ttl_minutes": mcp.Int("Lifetime in minutes. Defaults to 15.").With("minimum", 1, "maximum", shortTTLMax),
			}),
			OutputSchema: mcp.JoinCommandSchema,
			Call:         s.toolCreateJoinCommand,
		},
		{
			Access:      mcp.OperateReadTool,
			Name:        "get_join_command",
			Title:       "Check join command",
			Description: "Check whether a short invitation was used and which machine joined. Never returns the command.",
			InputSchema: byID, OutputSchema: mcp.JoinStatusSchema,
			Call: s.toolGetJoinCommand,
		},
		{
			Access:      mcp.OperateWriteTool,
			Name:        "revoke_join_command",
			Title:       "Revoke join command",
			Description: "Revoke an unused short invitation. A machine that already joined is unaffected.",
			InputSchema: byID, OutputSchema: mcp.JoinRevocationSchema,
			Call: s.toolRevokeJoinCommand,
		},
	}
}

func (s *Server) toolCreateJoinCommand(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var args struct {
		OS  string `json:"os"`
		TTL int    `json:"ttl_minutes"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, 0, err
	}
	actor, tokenID := mcp.OperateActor(ctx)
	if tokenID == "" {
		return nil, 0, errJoinActor
	}
	// The short shell form uses the canonical public URL directly. Even a
	// server built without the CLI config loader must obey the same rules.
	if u, err := normalizePublicURL(s.Cfg.PublicURL); err != nil || u != s.Cfg.PublicURL {
		return nil, 0, &mcp.ToolError{Refusal: "join_url", Msg: "ask the admin to check the dashboard public URL"}
	}
	req := api.JoinTokenRequest{Kind: api.JoinKindShort, Uses: 1, TTLMinutes: args.TTL}
	j, err := s.createJoinToken(ctx, req, actor, args.OS)
	if err != nil {
		return nil, 0, mcpJoinError(err)
	}
	out := mcp.JoinCommand{
		AsOf: mcp.Time(s.mcpNow()), ID: j.ID, Kind: api.JoinKindShort, Uses: 1,
		ExpiresAt: mcp.Time(j.ExpiresAt), Command: j.ShortCommand, FullCommand: j.Command,
	}
	switch args.OS {
	case "windows":
		out.Command, out.FullCommand = j.PowerShellShortCommand, j.PowerShellCommand
	case "":
		out.PowerShellCommand = j.PowerShellShortCommand
	}
	return out, 1, nil
}

var errJoinActor = &mcp.ToolError{Refusal: "missing_actor", Msg: "operate token required"}

func joinCommandTarget(ctx context.Context, raw json.RawMessage) (int64, string, error) {
	var args struct {
		ID int64 `json:"id"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return 0, "", err
	}
	actor, tokenID := mcp.OperateActor(ctx)
	if tokenID == "" {
		return 0, "", errJoinActor
	}
	return args.ID, actor, nil
}

func (s *Server) toolGetJoinCommand(ctx context.Context, raw json.RawMessage) (any, int, error) {
	id, actor, err := joinCommandTarget(ctx, raw)
	if err != nil {
		return nil, 0, err
	}
	j, err := s.joinCodeStatus(ctx, id, actor)
	if err != nil {
		return nil, 0, mcpJoinError(err)
	}
	out := mcp.JoinStatus{AsOf: mcp.Time(s.mcpNow()), ID: j.ID, State: j.State, ExpiresAt: mcp.Time(j.ExpiresAt), UsedAt: mcp.TimePtr(j.UsedAt)}
	if j.MachineID != "" {
		out.Machine = &mcp.MachineRef{ID: j.MachineID, Name: mcp.Clean(j.Machine)}
	}
	return out, 1, nil
}

func (s *Server) toolRevokeJoinCommand(ctx context.Context, raw json.RawMessage) (any, int, error) {
	id, actor, err := joinCommandTarget(ctx, raw)
	if err != nil {
		return nil, 0, err
	}
	st, _, err := s.revokeJoinCode(ctx, id, actor)
	if err != nil {
		return nil, 0, mcpJoinError(err)
	}
	now := s.mcpNow()
	return mcp.JoinRevocation{AsOf: mcp.Time(now), ID: id, State: st.State(now)}, 1, nil
}

func mcpJoinError(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &mcp.ToolError{Refusal: "unknown_join", Msg: "unknown join command id. Check the invitation id"}
	case errors.Is(err, store.ErrJoinUnusedLimit):
		return &mcp.ToolError{Refusal: "join_unused_limit", Msg: fmt.Sprintf("%d unused MCP join commands already exist. Revoke one or wait for expiry", store.MCPUnusedJoinLimit)}
	case errors.Is(err, store.ErrJoinDailyLimit):
		return &mcp.ToolError{Refusal: "join_daily_limit", Msg: fmt.Sprintf("limit of %d join commands per token in 24 hours reached. Try again later", store.MCPJoinsPerDay)}
	case errors.Is(err, errInstallerOutdated):
		return &mcp.ToolError{Refusal: "join_installer", Msg: "ask the admin to update the dashboard installer"}
	case errors.Is(err, errWindowsJoinUnavailable):
		return &mcp.ToolError{Refusal: "join_windows", Msg: "ask the admin to install the verified Windows installer and binaries"}
	case errors.Is(err, errPlainHTTP):
		return &mcp.ToolError{Refusal: "join_transport", Msg: "plain HTTP is not approved. Ask the admin to configure HTTPS"}
	}
	// Never propagate a storage or installer error containing local details.
	return &mcp.ToolError{Refusal: "join_failed", Msg: "join command request failed. Check the dashboard before retrying"}
}
