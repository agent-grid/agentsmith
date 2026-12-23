package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (s *Server) mcpDrainTools() []mcp.Tool {
	id := mcp.Str("Exact machine id from list_machines. Display names are refused.").With("maxLength", 256)
	return []mcp.Tool{
		{
			Access: mcp.OperateWriteTool, Name: "drain_machine", Title: "Drain machine",
			Description: "Request a drain of managed runners. Runners AgentSmith only watches are left alone. A request does not mean the machine is safe to reboot.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"machine": id, "until": mcp.Enum("Default undrain. Choose reboot for automatic return after a confirmed reboot.", api.UntilUndrain, api.UntilReboot),
			}, "machine"),
			OutputSchema: mcp.DrainResultSchema,
			Call:         s.toolDrainMachine,
		},
		{
			Access: mcp.OperateWriteTool, Name: "undrain_machine", Title: "Undrain machine",
			Description:  "End an MCP-started drain and return managed runners to service.",
			InputSchema:  mcp.Obj(map[string]mcp.Schema{"machine": id}, "machine"),
			OutputSchema: mcp.DrainResultSchema,
			Call:         s.toolUndrainMachine,
		},
	}
}

func (s *Server) toolDrainMachine(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Machine string `json:"machine"`
		Until   string `json:"until"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	if a.Until == "" {
		a.Until = api.UntilUndrain
	}
	return s.mcpChangeDrain(ctx, a.Machine, a.Until)
}

func (s *Server) toolUndrainMachine(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Machine string `json:"machine"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	return s.mcpChangeDrain(ctx, a.Machine, "")
}

// Use the exact primary key throughout, including on the demo's fake fleet.
// Never use the read tools' display-name fallback for a write.
func (s *Server) mcpChangeDrain(ctx context.Context, id, until string) (any, int, error) {
	actor, tokenID := mcp.OperateActor(ctx)
	if tokenID == "" {
		return nil, 0, &mcp.ToolError{Refusal: "missing_actor", Msg: "operate token required"}
	}
	by := store.DrainActor{Actor: actor}
	var change store.DrainChange
	var err error
	if until == "" {
		change, err = s.undrain(ctx, id, by)
	} else {
		change, err = s.startDrain(ctx, id, until, by)
	}
	if err != nil {
		return nil, 0, mcpDrainError(err)
	}

	now := s.mcpNow()
	row, err := s.Store.GetMachine(ctx, id)
	if err != nil {
		return nil, 0, mcpDrainError(err)
	}
	counts, err := s.Store.RunnerCountsByMachine(ctx)
	if err != nil {
		return nil, 0, err
	}
	m, err := s.buildMachine(ctx, row, counts[id], now)
	if err != nil {
		return nil, 0, err
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := &mcp.DrainResult{
		JobsFrozenSince: frozen,
		AsOf:            mcp.Time(now), Changed: change.Action != "",
		Machine: mcp.DrainMachine{ID: m.ID, Name: mcp.Clean(m.DisplayName), Status: m.Status},
	}
	if d := m.Drain; d != nil {
		view := &mcp.DrainView{
			State: d.State, Reason: d.Reason, Until: d.Until, Rev: d.Rev,
			RequestedAt: mcp.Time(d.RequestedAt), ReportedAt: mcp.TimePtr(d.ReportedAt), DrainedAt: mcp.TimePtr(d.DrainedAt),
			Stale: d.Stale, JobsStartedSince: d.JobsStartedSince, ObservedJobs: d.ObservedJobs,
			Runners: []mcp.DrainRunner{},
		}
		for _, r := range d.Runners {
			view.Runners = append(view.Runners, mcp.DrainRunner{
				Name: mcp.Clean(r.Name), Managed: r.Managed, State: r.State,
				SignalledAt: mcp.TimePtr(r.SignalledAt), Interrupted: r.Interrupted, TimeUncertain: r.TimeUncertain,
			})
		}
		out.Machine.Drain = view
	}
	return out, 1, nil
}

func mcpDrainError(err error) error {
	var limited *store.RateLimitError
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &mcp.ToolError{Refusal: "unknown_machine", Msg: "unknown machine id; call list_machines"}
	case errors.Is(err, store.ErrDrainOwner):
		return &mcp.ToolError{Refusal: "drain_owner", Msg: "this drain was started outside MCP; ask the admin to change or end it"}
	case errors.Is(err, store.ErrDrainCap):
		return &mcp.ToolError{Refusal: "drain_cap", Msg: fmt.Sprintf("%d machines are already draining; undrain one or ask the admin", store.MCPDrainCap)}
	case errors.Is(err, store.ErrLastServing):
		return &mcp.ToolError{Refusal: "last_serving", Msg: "no other machine is serving in this OS and architecture pool; ask the admin"}
	case errors.As(err, &limited):
		return &mcp.ToolError{Refusal: "drain_limit", Msg: fmt.Sprintf("machine drain limit reached; try again in %s", retryWords(int(math.Ceil(limited.RetryAfter.Seconds()))))}
	}
	return err
}
