package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// openHold is the hold under which the machine may be stopped, 0 for none. Who
// owns the machine's runners puts it on; AgentSmith changes none (SPEC.md §3.10
// "The hold before a stop").
func (s *Server) openHold(ctx context.Context, machine string) (int64, error) {
	holds, err := s.Store.ScalerHolds(ctx)
	for _, h := range holds {
		if h.MachineID == machine && h.Phase == store.HoldWanted {
			return h.ID, nil
		}
	}
	return 0, err
}

// heldLabels puts the labels from before their hold back on p's runners, and
// returns the machines that are held: what waits for one, or needs it, is judged
// by the jobs that it is there for. Once a hold is let go, or its stop is over,
// what GitHub says counts again.
func (s *Server) heldLabels(ctx context.Context, p waitPicture) (map[string]bool, error) {
	holds, err := s.Store.ScalerHolds(ctx)
	held := map[string]bool{}
	for _, h := range holds {
		if h.Phase == store.HoldRelease {
			continue
		}
		held[h.MachineID] = true
		for i := range p.machines {
			if p.machines[i].row.ID != h.MachineID {
				continue
			}
			for j := range p.machines[i].runners {
				r := &p.machines[i].runners[j]
				for _, l := range h.Roster {
					if l.Labels != nil && strings.EqualFold(l.Scope, r.scope) && (l.ID == r.githubID || r.githubID == 0 && strings.EqualFold(l.Name, r.name)) {
						r.labels, r.unknown = l.Labels, ""
					}
				}
			}
		}
	}
	return held, err
}

// onlyStopHold: it is held and there for no job, not even one without labels.
func onlyStopHold(labels []string) bool {
	return len(labels) == 1 && strings.EqualFold(labels[0], scaler.StopHoldLabel)
}

// mcpHoldsTool tells the program that changes the labels which machines are held
// (SPEC.md §5.5 "Holds before a stop"). All of them, or an error.
func (s *Server) mcpHoldsTool() mcp.Tool {
	return mcp.Tool{
		Access: mcp.ReadTool,
		Name:   "scaler_holds", Title: "Holds before a stop",
		Description: "The machines whose runners are held before the scaler stops them, by phase, with the labels that each runner gets back afterwards, and when the scaler last decided. " +
			"For the program that changes those labels; AgentSmith only reads them. The list is whole or the tool fails: a failure says nothing about any hold.",
		InputSchema: mcp.Obj(nil), OutputSchema: mcp.ScalerHoldsSchema,
		Call: func(ctx context.Context, _ json.RawMessage) (any, int, error) {
			at := s.Now()
			holds, err := s.Store.ScalerHolds(ctx)
			if err != nil {
				return nil, 0, err
			}
			out := &mcp.ScalerHolds{AsOf: mcp.Time(at), Complete: true, HoldLabel: scaler.StopHoldLabel, Holds: []mcp.ScalerHold{}}
			if decided := s.scaler.decided.Load(); decided != 0 {
				out.LastDecisionAt = mcp.TimePtr(new(time.Unix(decided, 0)))
			}
			for _, h := range holds {
				x := mcp.ScalerHold{ID: strconv.FormatInt(h.ID, 10), MachineID: h.MachineID, Phase: h.Phase, Since: mcp.Time(h.PhaseAt), Runners: []mcp.HeldRunner{}}
				for _, r := range h.Roster {
					if r.Labels == nil {
						return nil, 0, fmt.Errorf("hold %d doesn't have the labels of runner %d", h.ID, r.ID)
					}
					x.Runners = append(x.Runners, mcp.HeldRunner{GitHubID: r.ID, Name: r.Name, Scope: r.Scope, Labels: r.Labels})
				}
				out.Holds = append(out.Holds, x)
			}
			return out, len(out.Holds), nil
		},
	}
}
