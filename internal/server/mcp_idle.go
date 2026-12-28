package server

import (
	"context"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Since when a machine is idle, for a program that stops it (SPEC.md §5.5
// "Idle since"). It comes from the agents' reports alone, so it needs no
// request to GitHub and does not wait for its answers. Whatever is not known
// is unknown, with a reason, never idle.

// idleOrder is which reason a machine gives when its runners have several.
var idleOrder = []string{mcp.IdleBusy, mcp.IdleNoReport, mcp.IdleRunnerMissing, mcp.IdleNoListener, mcp.IdleNotProven}

// idleTimes is that for each machine of rows by id, and for each runner by
// machine id and root hash.
func (s *Server) idleTimes(ctx context.Context, rows []store.MachineRow, now time.Time) (map[string]mcp.Idle, map[[2]string]mcp.Idle, error) {
	reports, err := s.Store.RunnerReports(ctx)
	if err != nil {
		return nil, nil, err
	}
	gone, err := s.Store.GoneRunners(ctx) // after the reports
	if err != nil {
		return nil, nil, err
	}
	machines, runners := map[string]mcp.Idle{}, map[[2]string]mcp.Idle{}
	for _, m := range rows {
		current := m.Current(now)
		if !current {
			machines[m.ID] = mcp.Idle{Unknown: mcp.IdleNoReport}
		}
		var since, reported, boot time.Time
		if m.LastSeenAt != nil && m.Host.UptimeS > 0 {
			boot = time.Unix(m.LastSeenAt.Unix()-int64(min(m.Host.UptimeS, 1<<40)), 0)
		}
		why := map[string]bool{}
		for _, g := range gone { // it may have had a job until then
			if g.MachineID == m.ID {
				since = maxTime(since, g.At)
				if g.Missing(now) {
					why[mcp.IdleRunnerMissing] = true
				}
			}
		}
		found := false
		for _, r := range reports {
			if r.MachineID != m.ID {
				continue
			}
			found = true
			one := mcp.Idle{Unknown: runnerNotIdle(r, now)}
			if !current || r.SeenAt.Before(boot) { // a boot ends what was reported before it
				one.Unknown = mcp.IdleNoReport
			}
			if one.Unknown == "" {
				one = mcp.IdleFrom(r.IdleSince, r.SeenAt)
				if since = maxTime(since, r.IdleSince); reported.IsZero() || r.SeenAt.Before(reported) {
					reported = r.SeenAt
				}
			} else {
				why[one.Unknown] = true
			}
			runners[[2]string{m.ID, r.RootHash}] = one
		}
		if _, silent := machines[m.ID]; silent {
			continue
		}
		if i := slices.IndexFunc(idleOrder, func(w string) bool { return why[w] }); i >= 0 {
			machines[m.ID] = mcp.Idle{Unknown: idleOrder[i]}
		} else if !found {
			machines[m.ID] = mcp.Idle{Unknown: mcp.IdleNoRunners}
		} else {
			if since.After(reported) { // the clock was set back
				since = reported
			}
			machines[m.ID] = mcp.IdleFrom(since, reported)
		}
	}
	return machines, runners, nil
}

// runnerNotIdle is why r is not known to be idle, "" when it is.
func runnerNotIdle(r store.RunnerReport, now time.Time) string {
	switch {
	case store.ReadTooOld(r.SeenAt, now, store.OnlineAfter):
		return mcp.IdleNoReport
	case r.Busy:
		return mcp.IdleBusy
	case !r.Listener:
		return mcp.IdleNoListener
	case !r.Idle:
		return mcp.IdleNotProven
	}
	return ""
}
