package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// heldLabels adds the labels from before their hold to those that p's runners
// have now, and returns the machines that are held, and all with a hold that is
// not closed: what waits for one, or needs it, is judged by the jobs that it is
// there for. Of the labels from now only
// stop-hold does not count: it is there for this stop. Once a hold is let go, or
// its stop is over, what GitHub says counts again.
func (s *Server) heldLabels(ctx context.Context, p waitPicture) (held, open map[string]bool, err error) {
	holds, err := s.Store.ScalerHolds(ctx)
	held, open = map[string]bool{}, map[string]bool{}
	for _, h := range holds {
		open[h.MachineID] = true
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
					if l.Labels != nil && isRunner(l, *r) {
						now := slices.DeleteFunc(slices.Clone(r.labels), func(x string) bool {
							return slices.ContainsFunc(append([]string{scaler.StopHoldLabel}, l.Labels...), func(y string) bool { return strings.EqualFold(x, y) })
						})
						r.labels, r.unknown = slices.Concat(l.Labels, now), ""
					}
				}
			}
		}
	}
	return held, open, err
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
			var at time.Time
			var holds []store.ScalerHold
			var decided int64
			// A phase that began since at makes the answer older than what it says, and
			// the keeper takes no such answer. So it is read again. After the clock was
			// set back that doesn't help, and the keeper is right to wait.
			for range 3 {
				var err error
				decided = s.scaler.decided.Load() // before at, so that it is not later either
				at = s.Now()
				if holds, err = s.Store.ScalerHolds(ctx); err != nil {
					return nil, 0, err
				}
				if !slices.ContainsFunc(holds, func(h store.ScalerHold) bool { return h.PhaseAt.After(at) }) {
					break
				}
			}
			out := &mcp.ScalerHolds{AsOf: mcp.Time(at), Complete: true, HoldLabel: scaler.StopHoldLabel, Holds: []mcp.ScalerHold{}}
			if decided != 0 {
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
