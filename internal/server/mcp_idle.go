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
	gone, err := s.Store.GoneRunners(ctx) // after the reports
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

// goneRunnerFor is how long a runner that went missing counts as missing when
// no list of GitHub's that was read since can say whether it still exists.
const goneRunnerFor = 24 * time.Hour

// missingRunners is the machines that a runner went missing from: their agent
// reported it before, does not now, and nothing says that it was removed. It
// was when an agent reports it again, when GitHub's list of runners, read
// since, no longer has it, or after goneRunnerFor when no list can say. While
// GitHub lists it, it may only be down, however long.
func (s *Server) missingRunners(ctx context.Context, gone []store.GoneRunner, reports []store.RunnerReport, now time.Time) (map[string]bool, error) {
	out := map[string]bool{}
	var lists *goneLists
	for _, g := range gone {
		if out[g.MachineID] || slices.ContainsFunc(reports, func(r store.RunnerReport) bool {
			return r.MachineID == g.MachineID && r.RootHash == g.RootHash || g.ID != 0 && r.ID == g.ID && strings.EqualFold(r.Scope, g.Scope)
		}) {
			continue
		}
		if lists == nil {
			groups, err := s.runnerGroupInventory(ctx, now)
			if err != nil {
				return nil, err
			}
			lists = &goneLists{s: s, groups: groups, repos: map[string]repoRunners{}}
		}
		listed, removed, err := lists.has(ctx, g)
		if err != nil {
			return nil, err
		}
		out[g.MachineID] = listed || !removed && !store.ReadTooOld(g.At, now, goneRunnerFor)
	}
	return out, nil
}

// goneLists is GitHub's lists of runners as last read.
type goneLists struct {
	s      *Server
	groups runnerGroupsInventory
	repos  map[string]repoRunners // by lower-case name, filled as asked for
}

type repoRunners struct {
	at   time.Time // of the last read, zero when it failed
	rows []store.GitHubRunnerRow
}

func (l *goneLists) repo(ctx context.Context, scope string) (repoRunners, error) {
	if r, ok := l.repos[scope]; ok {
		return r, nil
	}
	var r repoRunners
	var last runnerPollStatus
	if _, err := l.s.Store.GetState(ctx, runnerPollStatusKey+scope, &last); err != nil {
		return r, err
	}
	if last.Error == "" {
		r.at = last.CheckedAt
	}
	var err error
	r.rows, err = l.s.Store.GitHubRunners(ctx, scope)
	l.repos[scope] = r
	return r, err
}

// has reports whether a list that was read after g went missing has it, or
// every list that could have it was read since and does not. Neither: no list
// can say. An agent can report an organization's runner under a repository, so
// the owner's list counts too when it is known.
func (l *goneLists) has(ctx context.Context, g store.GoneRunner) (listed, removed bool, err error) {
	scope := strings.ToLower(g.Scope)
	if scope == "" || g.Name == "" && g.ID == 0 {
		return false, false, nil
	}
	same := func(id int64, name string) bool {
		return g.ID != 0 && id == g.ID || g.Name != "" && strings.EqualFold(name, g.Name)
	}
	owner, _, repo := strings.Cut(scope, "/")
	members, known := l.groups.members[owner]
	read := known && l.groups.read[owner].at.After(g.At)
	if read {
		for id, m := range members {
			if m.name == "" && g.ID == 0 || same(id, m.name) {
				return true, false, nil
			}
		}
	}
	if !repo {
		return false, read, nil
	}
	list, err := l.repo(ctx, scope)
	if err != nil {
		return false, false, err
	}
	// The rows are the last good read's: a read that failed since ends nothing.
	if slices.ContainsFunc(list.rows, func(r store.GitHubRunnerRow) bool { return r.SeenAt.After(g.At) && same(r.ID, r.Name) }) {
		return true, false, nil
	}
	return false, list.at.After(g.At) && (read || !known) &&
		!slices.ContainsFunc(list.rows, func(r store.GitHubRunnerRow) bool { return same(r.ID, r.Name) }), nil
}
