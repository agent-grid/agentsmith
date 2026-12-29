package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The burst kinds of what_needs_attention (SPEC.md §5.5): one item for each
// problem, and none for what another item says already.

// attnBurstBlind is how long the waiting jobs may go without a look, or three
// sync intervals when that is longer.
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
// in its database are not its own. Each part of the state is read by itself, so
// that one that can't be read hides no other.
func (s *Server) attentionBurst(ctx context.Context, settings api.Settings, now time.Time, syncSaid bool, fresh func(string, *time.Time), add func(mcp.AttentionItem)) {
	if s.Cfg.Demo || s.Cfg.Dev {
		return
	}
	item := func(kind, id, severity, summary string, since *time.Time, ev mcp.Evidence) mcp.AttentionItem {
		return mcp.AttentionItem{ID: kind + id, Kind: kind, Severity: severity, Since: mcp.TimePtr(since), Summary: summary, Evidence: ev,
			Next: mcp.Next{Tool: "burst_status", Args: map[string]string{}}}
	}
	b, on := s.burst, settings.Burst.Mode == api.BurstOn
	b.mu.Lock()
	left, seen, young, reaped := b.attention, b.seen, b.young, b.reaped
	b.mu.Unlock()

	var unread []string
	read := func(part string, err error) bool {
		s.logBurst(ctx, "attention", err)
		if err != nil {
			unread = append(unread, part)
		}
		return err == nil
	}
	rows, err := s.Store.LiveBurstVMs(ctx)
	rowsRead := read("vms", err)
	var last store.BurstVMList
	found, err := s.Store.GetState(ctx, store.StateBurstVMs, &last)
	listRead := read("last_list", err)
	pause, err := b.engine.PauseState(ctx)
	if pause.Reason != "" {
		s.logBurst(ctx, "attention", err) // it holds, and could not be stored
		err = nil
	}
	pauseRead := read("pause", err)
	listed := 0
	if listRead && found {
		listed = last.VMs
		fresh(mcp.KindBurstCleanup, &last.At)
	}
	exist := max(len(rows), listed)
	fresh(mcp.KindBurstUnknown, &now)
	if pauseRead {
		fresh(mcp.KindBurstPaused, &now)
	}
	if rowsRead && listRead {
		fresh(mcp.KindBurstUnreachable, &now)
	}
	if !seen.looked.IsZero() {
		fresh(mcp.KindBurstClock, &seen.looked)
		fresh(mcp.KindBurstBlind, &seen.looked)
	}

	if len(unread) > 0 {
		var says []string
		if !rowsRead {
			says = append(says, "The records of on-demand VMs can't be read, so AgentSmith can't say whether any cost money, and deletes none meanwhile.")
		}
		if !listRead {
			says = append(says, "Azure's last list of on-demand VMs can't be read, so AgentSmith can't say whether one without a record costs money.")
		}
		if !pauseRead {
			says = append(says, "Whether on-demand VMs are paused can't be read, so none starts.")
		}
		says = append(says, "The server's log says why.")
		sev := mcp.SeverityWarning
		if !rowsRead || !listRead {
			sev, says = mcp.SeverityCritical, append(says, "Look in the Azure resource group for VMs tagged agentsmith-burst.")
		}
		add(item(mcp.KindBurstUnknown, "", sev, strings.Join(says, " "), nil, mcp.Evidence{BurstUnread: unread}))
	}

	if !pauseRead || !on && (!rowsRead || !listRead) {
		unjudged(ctx, mcp.KindBurstPaused, "")
	}
	pauseSaid := pauseRead && pause.Paused() && (on || exist > 0)
	if pauseSaid {
		sev, why := mcp.SeverityWarning, ""
		switch pause.Reason {
		case burst.PauseFailures:
			why = "three VMs of one pool failed in a row. The server's log says why; fix that, then resume."
		case burst.PauseQuota:
			why = "Azure's quota is used up. Raise it or choose a smaller VM size, then resume."
		case burst.PauseCredential:
			sev, why = mcp.SeverityCritical, "Azure or GitHub refused the stored credential. Store a new one on the server, then resume."
		case burst.PauseDeleteAll:
			sev, why = mcp.SeverityInfo, "an admin deleted them all. Resume when new ones may start again."
			if exist > 0 {
				why = fmt.Sprintf("an admin asked to delete them all, and %s may still be there. Resume when new ones may start again.", countOf(exist, "VM"))
			}
		}
		it := item(mcp.KindBurstPaused, ":"+pause.Reason, sev, fmt.Sprintf("On-demand VMs have been paused for %s: %s", humanDur(max(0, now.Sub(pause.At))), why),
			&pause.At, mcp.Evidence{BurstPause: pause.Reason})
		if pause.Pool != nil {
			it.Subject = mcp.Subject{Org: mcp.Clean(pause.Pool.Org), Labels: cleanLabels(pause.Pool.Labels)}
		}
		add(it)
	}

	missing, blocked := s.burstMissing(ctx, settings.Burst, seen)
	if !rowsRead || !listRead {
		unjudged(ctx, mcp.KindBurstUnreachable, "")
	}
	if !reaped {
		unjudged(ctx, mcp.KindBurstCleanup, "")
	}
	unreachable := !seen.noClient.IsZero() && len(blocked) > 0 && exist > 0
	switch {
	case unreachable:
		unjudged(ctx, mcp.KindBurstCleanup, "") // the reaper can't look
		ev := mcp.Evidence{BurstBlocked: blocked, RunnersAffected: exist}
		known := countOf(len(rows), "on-demand VM") + " may cost money"
		if listed > len(rows) {
			age := max(0, now.Sub(last.At))
			ev.ListAgeS = ptr(int64(age.Seconds()))
			known = fmt.Sprintf("%s may cost money, by Azure's list of %s ago", countOf(listed, "on-demand VM"), humanDur(age))
		}
		what := "AgentSmith can't delete any: " + burstWhy(blocked) + ". Put that right, or delete the VMs tagged agentsmith-burst in the Azure resource group yourself."
		if b.closed {
			what = "this version of AgentSmith can't delete any. Delete the VMs tagged agentsmith-burst in the Azure resource group yourself."
		}
		add(item(mcp.KindBurstUnreachable, "", mcp.SeverityCritical, known+", and "+what+" This stays listed until AgentSmith can look there again.", &seen.noClient, ev))
	case !seen.noClient.IsZero() && missing && exist == 0 && rowsRead && listRead:
		// The credentials were taken away and no VM is known: the reaper does not
		// run any more, and what it could not finish is given up.
	default:
		for _, t := range young {
			unjudged(ctx, mcp.KindBurstCleanup, cleanupID(t.Kind, t.Org))
		}
		attentionCleanup(ctx, now, left, pauseSaid && pause.Reason == burst.PauseCredential, item, add)
	}

	// Why no VM starts: the first that holds, which is the table of SPEC.md §5.5.
	limit := max(attnBurstBlind, 3*time.Duration(settings.PollIntervalS)*time.Second)
	from := seen.looked
	for _, t := range []time.Time{seen.on, seen.ready} {
		if t.After(from) {
			from = t
		}
	}
	long := !seen.on.IsZero() && !seen.looked.IsZero() && now.Sub(from) >= limit
	blind := func(why string) {
		add(item(mcp.KindBurstBlind, "", mcp.SeverityWarning, fmt.Sprintf("On-demand VMs are on, but for %s nothing checked whether waiting jobs need one, so none starts: %s. Put that right, or turn them off.", humanDur(now.Sub(from)), why),
			&from, mcp.Evidence{BurstBlocked: blocked}))
	}
	switch {
	case !on:
	case !rowsRead || !pauseRead: // burst_unknown
	case pause.Paused(): // burst_paused
	case unreachable: // burst_unreachable
	case len(blocked) > 0 && long:
		if b.closed {
			blind("this version of AgentSmith can't make any")
		} else {
			blind(burstWhy(blocked))
		}
	case !seen.clock.IsZero():
		add(item(mcp.KindBurstClock, "", mcp.SeverityWarning, "The server's clock was set back. No on-demand VM starts until it has passed the time of the last VM or queue sample. Check the clock.",
			&seen.clock, mcp.Evidence{}))
	case syncSaid: // github_sync_stale
	case long:
		known, err := s.burstQueueKnown(ctx)
		s.logBurst(ctx, "attention", err)
		if !known && err == nil {
			blocked = []string{api.BurstBlockedSyncStale}
			blind(burstWhy(blocked))
		} else {
			blind("no check got through, and the server's log says why")
		}
	}
}

// burstMissing is why no client can be made, as codes of BurstStatus.Blocked;
// missing: a setting or credential is not stored. One failed try is no reason:
// clients_failed needs a second, later than the loops that start together.
func (s *Server) burstMissing(ctx context.Context, set api.BurstSettings, seen burstSeen) (missing bool, blocked []string) {
	if s.burst.closed {
		blocked = append(blocked, api.BurstBlockedUnavailable)
	}
	lacks := func(code string) { missing, blocked = true, append(blocked, code) }
	if set.Azure == nil {
		lacks(api.BurstBlockedAzureUnset)
	}
	for _, c := range [][2]string{{store.SecretBurstAzure, api.BurstBlockedAzureSecret}, {store.SecretBurstGitHub, api.BurstBlockedGitHubToken}} {
		v, _, err := s.Store.GetSecret(ctx, c[0])
		s.logBurst(ctx, "attention", err) // the loops can't read it either
		if err == nil && v == "" {
			lacks(c[1])
		}
	}
	if !seen.failing.IsZero() && seen.failed.Sub(seen.failing) >= burstPassEvery/2 {
		blocked = append(blocked, api.BurstBlockedClients)
	}
	return missing, blocked
}

// cleanupID is the id of the item for a kind of trouble in an organization.
func cleanupID(kind, org string) string {
	id := mcp.KindBurstCleanup + ":" + kind
	if org != "" {
		id += ":" + shortHash(org)
	}
	return id
}

// attentionCleanup is one item for each kind of thing, and organization, that
// the reaper could not finish. What fails by a refused credential is left to
// the pause for it, when paused says that there is one. A list that fails says
// it for what depends on it too.
func attentionCleanup(ctx context.Context, now time.Time, left []burst.Attention, paused bool, item func(kind, id, severity, summary string, since *time.Time, ev mcp.Evidence) mcp.AttentionItem, add func(mcp.AttentionItem)) {
	type key struct{ kind, org string }
	type group struct {
		n     int
		since time.Time
	}
	groups := map[key]*group{}
	for _, a := range left {
		if a.Refused && paused {
			unjudged(ctx, mcp.KindBurstCleanup, cleanupID(a.Kind, a.Org))
			continue
		}
		k := key{a.Kind, a.Org}
		if groups[k] == nil {
			groups[k] = &group{since: a.Since}
		}
		groups[k].n++
		if a.Since.Before(groups[k].since) {
			groups[k].since = a.Since
		}
	}
	list := map[string]string{burst.KindVMDelete: burst.KindVMList, burst.KindRunnerDelete: burst.KindRunnerList, burst.KindPartDelete: burst.KindSweep, burst.KindSweep: burst.KindVMList}
	for k, g := range groups {
		if of := list[k.kind]; of != "" && groups[key{of, k.org}] != nil {
			unjudged(ctx, mcp.KindBurstCleanup, cleanupID(k.kind, k.org))
			continue
		}
		sev, ago, text := mcp.SeverityWarning, humanDur(max(0, now.Sub(g.since))), ""
		switch k.kind {
		case burst.KindVMDelete:
			sev, text = mcp.SeverityCritical, fmt.Sprintf("%s should be gone for %s, but could not be deleted and may cost money. AgentSmith keeps trying. If it stays so, delete in the Azure resource group the VMs tagged agentsmith-burst that burst_status shows as deleting or does not name.", countOf(g.n, "on-demand VM"), ago)
		case burst.KindVMList:
			sev, text = mcp.SeverityCritical, fmt.Sprintf("Azure's list of on-demand VMs could not be read for %s, so leftover ones may cost money unseen. Check the stored Azure credential and its role on the resource group.", ago)
		case burst.KindRunnerList:
			text = fmt.Sprintf("The runners of a GitHub organization could not be listed for %s, so those of ended VMs stay. Check that the GitHub token for on-demand runners can still manage its runners.", ago)
		case burst.KindRunnerDelete:
			text = fmt.Sprintf("%s of ended VMs could not be removed from a GitHub organization for %s. If it stays so, remove what is left in its runner settings.", countOf(g.n, "runner"), ago)
		case burst.KindSweep:
			text = fmt.Sprintf("Leftover disks and network parts of on-demand VMs could not be looked for in Azure for %s. Check the role of the stored Azure credential on the resource group.", ago)
		case burst.KindPartDelete:
			text = fmt.Sprintf("%s of on-demand VMs (disks, network interfaces or addresses) could not be deleted for %s and may cost money. If it stays so, delete what is left in Azure.", countOf(g.n, "leftover part"), ago)
		default:
			continue
		}
		it := item(mcp.KindBurstCleanup, strings.TrimPrefix(cleanupID(k.kind, k.org), mcp.KindBurstCleanup), sev, text, &g.since, mcp.Evidence{BurstTrouble: k.kind, RunnersAffected: g.n})
		it.Subject = mcp.Subject{Org: mcp.Clean(k.org)}
		add(it)
	}
}
