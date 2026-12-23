package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// The burst kinds of what_needs_attention (SPEC.md §5.5): one item for each
// problem, and none for what another item says already.

// attnBurstBlind is how long the waiting jobs may go without a look.
const attnBurstBlind = 15 * time.Minute

// burstBlockedWords is api.BurstBlocked* in a sentence.
var burstBlockedWords = map[string]string{
	api.BurstBlockedAzureUnset:  "the Azure settings are missing",
	api.BurstBlockedAzureSecret: "the Azure client secret is missing",
	api.BurstBlockedGitHubToken: "the GitHub token for on-demand runners is missing",
	api.BurstBlockedClients:     "the connection to Azure and GitHub could not be set up, and the server's log says why",
	api.BurstBlockedSyncStale:   "GitHub was not read recently",
}

func burstWhy(codes []string) string {
	var out []string
	for _, c := range codes {
		if w := burstBlockedWords[c]; w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, "; ")
}

// countOf is "1 VM" or "3 VMs".
func countOf(n int, one string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %ss", n, one)
}

// attentionBurst adds the burst items. syncSaid: github_sync_stale is listed
// and says that no VM starts. A demo or development server has none: the VMs
// in its database are not its own. What can't be read here is logged and costs
// no other kind its items: these kinds then have no data_at.
func (s *Server) attentionBurst(ctx context.Context, now time.Time, syncSaid bool, fresh func(string, *time.Time), add func(mcp.AttentionItem)) {
	if s.Cfg.Demo || s.Cfg.Dev {
		return
	}
	st, err := s.burstStatus(ctx)
	s.logBurst(ctx, "attention", err)
	if err != nil {
		return
	}
	b := s.burst
	b.mu.Lock()
	// Without a client only once a loop has tried to make one.
	noClient := b.tried && b.access == burstAccess{}
	left, looked, looking, clockBack := b.attention, b.looked, b.looking, b.clockBack
	b.mu.Unlock()

	item := func(kind, id, severity, summary string, since *time.Time, ev mcp.Evidence) mcp.AttentionItem {
		return mcp.AttentionItem{ID: kind + id, Kind: kind, Severity: severity, Since: mcp.TimePtr(since), Summary: summary, Evidence: ev,
			Next: mcp.Next{Tool: "burst_status", Args: map[string]string{}}}
	}
	fresh(mcp.KindBurstPaused, &now)
	fresh(mcp.KindBurstUnreachable, &now)
	listed := 0
	if st.LastList != nil {
		listed = st.LastList.VMs
		fresh(mcp.KindBurstCleanup, &st.LastList.At)
	}
	if !looked.IsZero() {
		fresh(mcp.KindBurstClock, &looked)
		fresh(mcp.KindBurstBlind, &looked)
	}
	on, exist := st.Mode == api.BurstOn, max(len(st.VMs), listed)

	if p := st.Pause; p != nil && (on || exist > 0) {
		sev, why := mcp.SeverityWarning, ""
		switch p.Reason {
		case burst.PauseFailures:
			why = "three VMs of one pool failed in a row. The server's log says why; fix that, then resume."
		case burst.PauseQuota:
			why = "Azure's quota is used up. Raise it or choose a smaller VM size, then resume."
		case burst.PauseCredential:
			sev, why = mcp.SeverityCritical, "Azure or GitHub refused the stored credential. Store a new one on the server, then resume."
		case burst.PauseDeleteAll:
			sev, why = mcp.SeverityInfo, "an admin deleted them all. Resume when new ones may start again."
		}
		it := item(mcp.KindBurstPaused, ":"+p.Reason, sev, fmt.Sprintf("On-demand VMs have been paused for %s: %s", humanDur(max(0, now.Sub(p.Since))), why),
			&p.Since, mcp.Evidence{BurstPause: p.Reason})
		if p.Pool != nil {
			it.Subject = mcp.Subject{Org: mcp.Clean(p.Pool.Org), Labels: cleanLabels(p.Pool.Labels)}
		}
		add(it)
	}

	var blocked []string // of what a client needs
	for _, c := range st.Blocked {
		if c != api.BurstBlockedSyncStale && c != api.BurstBlockedNoPools {
			blocked = append(blocked, c)
		}
	}
	// Nothing blocked: the next pass makes the client.
	unreachable := noClient && len(blocked) > 0 && exist > 0
	if unreachable {
		ev := mcp.Evidence{BurstBlocked: blocked, RunnersAffected: exist}
		known := countOf(len(st.VMs), "on-demand VM") + " may cost money"
		if listed > len(st.VMs) {
			ev.ListAgeS = secondsSince(now, st.LastList.At)
			known = fmt.Sprintf("%s may cost money, by Azure's list of %s ago", countOf(listed, "on-demand VM"), humanDur(max(0, now.Sub(st.LastList.At))))
		}
		what := "AgentSmith can't delete any: " + burstWhy(blocked) + ". Put that right, or delete them in Azure yourself."
		if b.closed {
			what = "this version of AgentSmith can't delete any. Delete them in Azure yourself."
		}
		add(item(mcp.KindBurstUnreachable, "", mcp.SeverityCritical, known+", and "+what, nil, ev))
	} else {
		s.attentionCleanup(now, left, item, add)
	}

	switch {
	case !on || st.Pause != nil:
	case !clockBack.IsZero() && len(blocked) == 0:
		add(item(mcp.KindBurstClock, "", mcp.SeverityWarning, "The server's clock was set back. No on-demand VM starts until it has passed the time of the last VM or queue sample. Check the clock.",
			&clockBack, mcp.Evidence{}))
	case unreachable || syncSaid || looking || looked.IsZero() || now.Sub(looked) < attnBurstBlind:
	default:
		why := burstWhy(st.Blocked)
		if why == "" {
			why = "every try failed, and the server's log says why"
		}
		if b.closed {
			why = "this version of AgentSmith can't make any"
		}
		add(item(mcp.KindBurstBlind, "", mcp.SeverityWarning, fmt.Sprintf("On-demand VMs are on, but for %s nothing checked whether waiting jobs need one, so none starts: %s. Put that right, or turn them off.", humanDur(now.Sub(looked)), why),
			&looked, mcp.Evidence{BurstBlocked: st.Blocked}))
	}
}

// attentionCleanup is one item for each kind of thing, and organization, that
// the reaper could not finish. A list that fails says it for its deletes too.
func (s *Server) attentionCleanup(now time.Time, left []burst.Attention, item func(kind, id, severity, summary string, since *time.Time, ev mcp.Evidence) mcp.AttentionItem, add func(mcp.AttentionItem)) {
	type key struct{ kind, org string }
	type group struct {
		n     int
		since time.Time
	}
	groups := map[key]*group{}
	for _, a := range left {
		k := key{a.Kind, a.Org}
		if groups[k] == nil {
			groups[k] = &group{since: a.Since}
		}
		groups[k].n++
		if a.Since.Before(groups[k].since) {
			groups[k].since = a.Since
		}
	}
	list := map[string]string{burst.KindVMDelete: burst.KindVMList, burst.KindRunnerDelete: burst.KindRunnerList, burst.KindPartDelete: burst.KindSweep}
	for k, g := range groups {
		if of := list[k.kind]; of != "" && groups[key{of, k.org}] != nil {
			continue
		}
		sev, ago, text := mcp.SeverityWarning, humanDur(max(0, now.Sub(g.since))), ""
		switch k.kind {
		case burst.KindVMDelete:
			sev, text = mcp.SeverityCritical, fmt.Sprintf("%s could not be deleted for %s and may still cost money. AgentSmith keeps trying; if it stays so, delete them in Azure.", countOf(g.n, "on-demand VM"), ago)
		case burst.KindVMList:
			sev, text = mcp.SeverityCritical, fmt.Sprintf("Azure's list of on-demand VMs could not be read for %s, so leftover ones may cost money unseen. Check the stored Azure credential and its role on the resource group.", ago)
		case burst.KindRunnerList:
			text = fmt.Sprintf("The runners of a GitHub organization could not be listed for %s, so those of ended VMs stay. Check that the GitHub token for on-demand runners can still manage its runners.", ago)
		case burst.KindRunnerDelete:
			text = fmt.Sprintf("%s of ended VMs could not be removed from a GitHub organization for %s. If it stays so, remove them in its runner settings.", countOf(g.n, "runner"), ago)
		case burst.KindSweep:
			text = fmt.Sprintf("Leftover disks and network parts of on-demand VMs could not be looked for in Azure for %s. Check the role of the stored Azure credential on the resource group.", ago)
		case burst.KindPartDelete:
			text = fmt.Sprintf("%s of on-demand VMs (disks, network interfaces or addresses) could not be deleted for %s and may cost money. If it stays so, delete them in Azure.", countOf(g.n, "leftover part"), ago)
		default:
			continue
		}
		id := ":" + k.kind
		if k.org != "" {
			id += ":" + shortHash(k.org)
		}
		it := item(mcp.KindBurstCleanup, id, sev, text, &g.since, mcp.Evidence{BurstTrouble: k.kind, RunnersAffected: g.n})
		it.Subject = mcp.Subject{Org: mcp.Clean(k.org)}
		add(it)
	}
}
