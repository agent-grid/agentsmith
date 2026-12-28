package server

import (
	"context"
	"slices"
	"strings"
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
	gone, err := s.Store.GoneRunners(ctx, now) // after the reports
	if err != nil {
		return nil, nil, err
	}
	missing, err := s.missingRunners(ctx, gone, reports, now)
	if err != nil {
		return nil, nil, err
	}
	machines, runners := map[string]mcp.Idle{}, map[[2]string]mcp.Idle{}
	for _, m := range rows {
		if m.LastSeenAt == nil || store.ReadTooOld(*m.LastSeenAt, now, store.OnlineAfter) {
			machines[m.ID] = mcp.Idle{Unknown: mcp.IdleNoReport}
		}
		var since, reported time.Time
		if m.LastSeenAt != nil && m.Host.UptimeS > 0 { // no job is from before the boot
			since = time.Unix(m.LastSeenAt.Unix()-int64(min(m.Host.UptimeS, 1<<40)), 0)
		}
		boot := since
		why := map[string]bool{}
		for _, g := range gone { // it may have had a job until then
			if g.MachineID == m.ID {
				since = maxTime(since, g.At)
			}
		}
		if missing[m.ID] {
			why[mcp.IdleRunnerMissing] = true
		}
		found := false
		for _, r := range reports {
			if r.MachineID != m.ID {
				continue
			}
			found = true
			one := mcp.Idle{Unknown: runnerNotIdle(r, now)}
			if one.Unknown == "" {
				from := maxTime(r.IdleSince, boot)
				one = mcp.IdleFrom(from, r.SeenAt)
				if since = maxTime(since, from); reported.IsZero() || r.SeenAt.Before(reported) {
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

// missingRunners is the machines that a runner went missing from: their agent
// reported it before, does not now, and nothing says that it was removed. It
// was when an agent reports it again, when GitHub's list of runners, read
// since, no longer has it, or after store.GoneRunnerFor, when no list can say.
func (s *Server) missingRunners(ctx context.Context, gone []store.GoneRunner, reports []store.RunnerReport, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	var groups *runnerGroupsInventory
	for _, g := range gone {
		if out[g.MachineID] || slices.ContainsFunc(reports, func(r store.RunnerReport) bool {
			return r.MachineID == g.MachineID && r.RootHash == g.RootHash || g.ID != 0 && r.ID == g.ID && strings.EqualFold(r.Scope, g.Scope)
		}) {
			continue
		}
		if groups == nil {
			inventory, err := s.runnerGroupInventory(ctx, now)
			if err != nil { // then only the 24 hours end it
				s.Log.Warn("runner group inventory unavailable; a missing runner stays missing", "err", err)
				inventory = runnerGroupsInventory{}
			}
			groups = &inventory
		}
		removed, err := s.removedAtGitHub(ctx, g, *groups)
		if err != nil {
			return nil, err
		}
		out[g.MachineID] = !removed
	}
	return out, nil
}

// removedAtGitHub reports whether every list that could have g was read after it
// went missing and does not have it. An agent can report an organization's
// runner under a repository, so the owner's list counts too when it is known.
func (s *Server) removedAtGitHub(ctx context.Context, g store.GoneRunner, groups runnerGroupsInventory) (bool, error) {
	scope := strings.ToLower(g.Scope)
	if scope == "" || g.Name == "" && g.ID == 0 {
		return false, nil
	}
	same := func(id int64, name string) bool {
		return g.ID != 0 && id == g.ID || g.Name != "" && strings.EqualFold(name, g.Name)
	}
	owner, _, repo := strings.Cut(scope, "/")
	members, known := groups.members[owner]
	if known || !repo {
		if list := groups.read[owner]; !known || !list.at.After(g.At) {
			return false, nil
		}
		for id, m := range members {
			if m.name == "" && g.ID == 0 || same(id, m.name) {
				return false, nil
			}
		}
	}
	if !repo {
		return true, nil
	}
	var last runnerPollStatus
	if found, err := s.Store.GetState(ctx, runnerPollStatusKey+scope, &last); err != nil || !found || last.Error != "" || !last.CheckedAt.After(g.At) {
		return false, err
	}
	listed, err := s.Store.GitHubRunners(ctx, scope)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(listed, func(r store.GitHubRunnerRow) bool { return same(r.ID, r.Name) }), nil
}
