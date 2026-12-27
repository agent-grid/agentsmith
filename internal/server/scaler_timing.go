package server

import (
	"context"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A direct read counts even when work has already confirmed the start.
func (s *Server) observeRunning(ctx context.Context, row api.ScalerAction, vm azureVM, at time.Time) {
	if row.ID != 0 && row.Action == "start" && vm.Power == vmRunning {
		if err := s.Store.ObserveRunning(ctx, row.ID, at); err != nil {
			s.Log.Warn("could not record when Azure saw the machine running", "row", row.ID, "err", err)
		}
	}
}

// Timing needs each list with its own time, before the decision overlays
// a newer list. Keep the immutable published results, never its mutable
// picture. The only provider reads are the ones already made for scaling
// and inventory.
func (s *Server) observeStarts(ctx context.Context) {
	now := s.Now()
	starts, err := s.Store.WaitingStarts(ctx, now.Add(-scalerListAge))
	if err != nil {
		s.Log.Warn("could not look up starts waiting for runners", "err", err)
		return
	}
	if len(starts) == 0 {
		return
	}
	reg, err := s.registeredRunners(ctx, now)
	if err != nil {
		s.Log.Warn("could not read registrations for start times", "err", err)
		return
	}
	resolved, err := s.Store.ResolvedWindowsRunners(ctx, now)
	if err != nil {
		s.Log.Warn("could not check service registrations for start times", "err", err)
		return
	}
	ids := reg.ids
	for i, r := range reg.rows {
		if r.ServiceHint != "" {
			// Keep the original name claim even if the service can be
			// resolved to a repo, or cannot be resolved at all.
			ids = append(ids, ids[i])
			ids[i].owner = resolved[[2]string{r.MachineID, r.RootHash}]
		}
	}
	// Compare name-only claims without regard to case, as the repo
	// matcher does. A duplicated registration cannot identify a machine.
	claims := map[runnerIdentity]int{}
	for _, id := range ids {
		claims[timingClaim(id)]++
	}
	match := reg.groups.matcher(ids)
	shared := map[string]*sharedList{}
	s.scaler.listsMu.Lock()
	for scope, list := range s.scaler.lists {
		select {
		case <-list.done:
			if list.err == nil {
				shared[scope] = list
			}
		default:
		}
	}
	s.scaler.listsMu.Unlock()

	repos := map[string][]store.GitHubRunnerRow{}
	for _, a := range starts {
		var ready, matching time.Time
		need := newNeed(a.Trigger.Repo, a.Trigger.Labels)
		for i, r := range reg.rows {
			id := ids[i]
			if r.MachineID != a.Machine || id.owner == "" || claims[timingClaim(id)] != 1 {
				continue
			}
			g := match.member(id)
			repo := strings.Contains(id.owner, "/")
			online := func(at time.Time, labels []string, runnerID int64) {
				if !recent(now, at) || at.After(now) {
					return
				}
				// A newer group refresh cannot grant an older fast list
				// access, even within the same second.
				verified := repo || g.fresh && g.id == runnerID && !g.verifiedAt.IsZero() && !g.verifiedAt.After(at)
				at = at.Truncate(time.Second)
				if !at.After(a.After) || at.Before(a.Boot) {
					return
				}
				// The previous boot can stay listed after a stop. A later
				// heartbeat cannot vouch for a list from before that boot.
				if !a.Off.IsZero() && at.Sub(a.Off) <= scaler.LateOffline &&
					(!a.Seen.After(a.After) || a.Boot.IsZero() && a.Seen.After(at)) {
					return
				}
				if ready.IsZero() || at.Before(ready) {
					ready = at
				}
				if labels == nil || !verified {
					return
				}
				if need.meets(routing.Runner{Scope: id.owner, Labels: labels, Repos: g.repos}) && (matching.IsZero() || at.Before(matching)) {
					matching = at
				}
			}
			var serviceID int64
			if repo {
				if _, ok := repos[id.owner]; !ok {
					rows, err := s.Store.GitHubRunners(ctx, id.owner)
					if err != nil {
						s.Log.Warn("could not read repo runners for start times", "err", err)
					}
					repos[id.owner] = rows
				}
				for _, n := range repos[id.owner] {
					if timingRunner(match, id, n.ID, n.Name) {
						if r.ServiceHint != "" && r.Name == n.Name {
							serviceID = n.ID
						}
						if strings.EqualFold(n.Status, "online") {
							online(n.SeenAt, n.Labels, n.ID)
						}
					}
				}
			} else if g.fresh && g.state != nil && g.state.Online {
				online(g.verifiedAt, g.labels, g.id)
			}
			if list := shared[id.owner]; list != nil {
				for _, n := range list.runners {
					if r.ServiceHint != "" && serviceID != n.id || !repo && id.id == 0 && g.id != n.id {
						continue
					}
					if n.online && timingRunner(match, id, n.id, n.name) {
						online(list.at, n.labels, n.id)
					}
				}
			}
		}
		if !ready.IsZero() {
			if err := s.Store.ObserveRunners(ctx, a.ID, ready, matching); err != nil {
				s.Log.Warn("could not record when runners came online", "row", a.ID, "err", err)
			}
		}
	}
}

// The fast list has no group information. Respect the same identity
// restrictions as the group matcher even when only taking online status.
func timingRunner(m groupMatcher, r runnerIdentity, id int64, name string) bool {
	if r.id != 0 {
		return r.id == id && sameName(r.name, name)
	}
	return id > 0 && name != "" && strings.EqualFold(r.name, name) && !m.claimed[runnerGroupKey(r.owner, id)] &&
		m.named[[2]string{r.owner, r.name}] == 1 && !m.flattened[r.owner]
}

func timingClaim(r runnerIdentity) runnerIdentity {
	r.listed = false
	if r.id != 0 {
		r.name = ""
	} else {
		r.name = strings.ToLower(r.name)
	}
	return r
}
