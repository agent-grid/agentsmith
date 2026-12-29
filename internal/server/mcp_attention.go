package server

// what_needs_attention (SPEC.md §5.5): conditions that are true now,
// recomputed on every call from stored data. No alert state is kept.
//
// Summaries are fixed templates holding ids and numbers only. Names that
// come from GitHub or a CI machine (machine, runner, repo, label) appear in
// the structured subject, never in a sentence an agent might read as an
// instruction.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/provider"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Thresholds, fixed in v1 (owner question 10).
const (
	attnOfflineAfter     = 2 * time.Minute
	attnRunnerOffline    = 5 * time.Minute
	attnQueueP95         = 120.0 // seconds
	attnQueueFactor      = 2.0
	attnQueueMinJobs     = 10
	attnQueueWaitWarn    = 10 * time.Minute // a wait above it is an item: warning
	attnQueueWaitCrit    = 30 * time.Minute // critical above it (the Overview's queue row too)
	attnLoadWarn         = 70.0
	attnLoadCrit         = 100.0
	attnPeakWarn         = 85.0
	attnDiskWarn         = 90.0
	attnDiskCrit         = 95.0
	attnMaxItems         = 100
	attnSelfHostedLabel  = "self-hosted"
	attnRunnerLookback   = time.Hour
	attnDiskSinceLookbck = 24 * time.Hour
)

// observedExposedSummary words an observed runner's codes. Unknown alone
// means the agent couldn't check the files, so it never reads as an exposure.
func observedExposedSummary(machineID string, codes []string) string {
	if !slices.ContainsFunc(codes, func(c string) bool { return c != api.ExposedUnknown }) {
		return fmt.Sprintf("An observed runner on machine %s couldn't be checked (usually no read access).", machineID)
	}
	return fmt.Sprintf("An observed runner on machine %s has files a job could change or read, or that could not be checked.", machineID)
}

func (s *Server) mcpAttentionTool() mcp.Tool {
	return mcp.Tool{
		Access: mcp.ReadTool,
		Name:   "what_needs_attention", Title: "What needs attention", Heavy: true,
		Description: "A ranked list of problems that are true now: offline machines, failing runners, rising queues, high load, agents behind, full disks, a stale GitHub sync, observed Windows runners that are exposed or couldn't be checked, on-demand VMs that are paused, can't be deleted, don't start or whose state can't be read, and a reached daily cost limit. " +
			"Each item has a stable id, a severity, the subject, the numbers and the next tool to call. Poll at most once a minute; ok is true when the list is empty.",
		InputSchema: mcp.Obj(nil), OutputSchema: mcp.AttentionSchema,
		Call: func(ctx context.Context, _ json.RawMessage) (any, int, error) {
			out, err := s.attention(ctx)
			if err == nil {
				err = s.addBusyWithoutJob(ctx, &out.OpenJobs)
			}
			return &out, len(out.Items), err
		},
	}
}

var severityRank = map[string]int{mcp.SeverityCritical: 0, mcp.SeverityWarning: 1, mcp.SeverityInfo: 2}

func ptr[T any](v T) *T { return &v }

func secondsSince(now time.Time, t time.Time) *int64 { return ptr(int64(now.Sub(t).Seconds())) }

func machineNext(id string) mcp.Next {
	return mcp.Next{Tool: "get_machine", Args: map[string]string{"machine": id}}
}

// attention is attentionAll as an answer holds it: the worst attnMaxItems.
func (s *Server) attention(ctx context.Context) (mcp.Attention, error) {
	out, err := s.attentionAll(ctx)
	out.Items = out.Items[:min(len(out.Items), attnMaxItems)]
	return out, err
}

type unjudgedKey struct{}

// unjudged notes what an evaluation under ctx could not tell (mcp.Unjudged).
// Whatever makes an alert that a person hears of (alarmRules) calls it where the
// alert would be left out for want of data, so that nobody takes it for over.
func unjudged(ctx context.Context, code, subject string) {
	if out, ok := ctx.Value(unjudgedKey{}).(*[]mcp.Unjudged); ok {
		*out = append(*out, mcp.Unjudged{Code: code, Subject: subject})
	}
}

// stillShows notes that the newest reading shows the problem, though the alert
// needs more of them. It is no proof that the problem is over.
func stillShows(ctx context.Context, code, subject string) {
	if out, ok := ctx.Value(unjudgedKey{}).(*[]mcp.Unjudged); ok {
		*out = append(*out, mcp.Unjudged{Code: code, Subject: subject, Still: true})
	}
}

// runnerIsDown: the machine's last report has the runner, and that it isn't
// running. A report whose scan failed says nothing of it.
func (s *Server) runnerIsDown(ctx context.Context, machineID, root string, now time.Time) bool {
	list, runners, err := s.Store.RunnerList(ctx, machineID, now)
	return err == nil && list.Current && slices.ContainsFunc(runners, func(r api.Runner) bool { return r.RootHash == root && !r.Listener })
}

// attentionAll evaluates every kind.
func (s *Server) attentionAll(ctx context.Context) (mcp.Attention, error) {
	// Its per-machine samples and machineAlerts' are one read (issue #189).
	ctx = withRequestMemo(ctx)
	now := s.requestNow(ctx)
	out := mcp.Attention{AsOf: mcp.Time(now.Truncate(time.Second)), Items: []mcp.AttentionItem{}, Checked: []mcp.Checked{}}
	var unknown []mcp.Unjudged
	ctx = context.WithValue(ctx, unjudgedKey{}, &unknown)
	machines, err := s.mcpMachines(ctx)
	if err != nil {
		return out, err
	}
	step(ctx, "attn_machines")
	add := func(it mcp.AttentionItem) { out.Items = append(out.Items, it) }
	checked := map[string]*mcp.Checked{}
	for _, k := range mcp.AttentionKinds {
		checked[k] = &mcp.Checked{Kind: k}
	}
	fresh := func(kind string, t *time.Time) {
		if t == nil {
			return
		}
		c := checked[kind]
		if c.DataAt == nil || time.Time(*c.DataAt).Before(*t) {
			c.DataAt = mcp.TimePtr(t)
		}
	}

	for _, mm := range machines {
		m := mm.m
		ref := &mcp.MachineRef{ID: m.ID, Name: mcp.Clean(m.DisplayName)}
		for _, k := range []string{mcp.KindMachineOffline, mcp.KindRunnerFailing, mcp.KindAgentBehind, mcp.KindDiskFull} {
			fresh(k, m.LastSeenAt)
		}

		// machine_offline
		if m.Stopped == nil && m.LastSeenAt != nil && now.Sub(*m.LastSeenAt) >= attnOfflineAfter {
			sev, draining := mcp.SeverityWarning, drainHolds(m.Drain)
			summary := fmt.Sprintf("Machine %s has sent no heartbeat for %s.", m.ID, humanDur(now.Sub(*m.LastSeenAt)))
			switch {
			case draining && m.Drain.Until == api.UntilReboot:
				sev, summary = mcp.SeverityInfo, fmt.Sprintf("Machine %s is draining until a reboot and has been silent for %s; rebooting?", m.ID, humanDur(now.Sub(*m.LastSeenAt)))
			case draining:
				// Held on purpose, so no capacity is lost; the machine itself
				// is still down, and nothing else says so (#655).
				summary = fmt.Sprintf("Machine %s is draining and has sent no heartbeat for %s.", m.ID, humanDur(now.Sub(*m.LastSeenAt)))
			case m.UtilizationPct != nil:
				sev = mcp.SeverityCritical // it had runners online in the last 24 h
			}
			ev := mcp.Evidence{SilenceS: secondsSince(now, *m.LastSeenAt), RunnersAffected: m.Runners.Total}
			add(mcp.AttentionItem{ID: mcp.KindMachineOffline + ":" + m.ID, Kind: mcp.KindMachineOffline, Severity: sev,
				Subject: mcp.Subject{Machine: ref}, Since: mcp.TimePtr(m.LastSeenAt), Summary: summary, Evidence: ev, Next: machineNext(m.ID)})
		}

		samples, err := s.utilSamples(ctx, m.ID, now.Add(-attnDiskSinceLookbck), now)
		if err != nil {
			return out, err
		}
		if len(samples) > 0 && samples[len(samples)-1].Online == nil {
			checked[mcp.KindRunnerFailing].Unknown = append(checked[mcp.KindRunnerFailing].Unknown, m.ID)
		}

		// runner_failing
		online := m.Status != api.MachineOffline
		since, down := runnerDownSince(samples, now)
		for _, r := range mm.runners {
			if !r.Managed {
				continue // observe-only: not ours to judge
			}
			var sev, summary string
			var at *time.Time
			switch {
			case r.Failing:
				sev, summary = mcp.SeverityCritical, fmt.Sprintf("A managed runner on machine %s is failing; the agent stopped restarting it.", m.ID)
			case online && !r.Listener && down && now.Sub(since) >= attnRunnerOffline:
				sev, summary, at = mcp.SeverityWarning, fmt.Sprintf("A managed runner on machine %s has been offline for %s.", m.ID, humanDur(now.Sub(since))), &since
			default:
				// An agent that started anew doesn't know yet that the runner fails, but
				// says that it isn't running. While the machine is drained nobody starts it.
				if id := mcp.KindRunnerFailing + ":" + m.ID + ":" + r.RootHash; !r.Listener && !drainHolds(m.Drain) {
					if online && s.runnerIsDown(ctx, m.ID, r.RootHash, now) {
						stillShows(ctx, mcp.KindRunnerFailing, id)
					} else {
						unjudged(ctx, mcp.KindRunnerFailing, id)
					}
				}
				continue
			}
			add(mcp.AttentionItem{ID: mcp.KindRunnerFailing + ":" + m.ID + ":" + r.RootHash, Kind: mcp.KindRunnerFailing, Severity: sev,
				Subject: mcp.Subject{Machine: ref, Runner: mcp.Clean(cmp.Or(r.Name, r.RootHash))}, Since: mcp.TimePtr(at),
				Summary: summary, Evidence: mcp.Evidence{RunnersAffected: 1}, Next: machineNext(m.ID)})
		}

		// observed_runner_exposed (SPEC.md §3.6): reported, never a path.
		if m.Host.OS == "windows" {
			fresh(mcp.KindObservedRunnerExposed, m.LastSeenAt)
		}
		for _, r := range mm.runners {
			if r.Managed || len(r.Exposed) == 0 {
				continue
			}
			add(mcp.AttentionItem{ID: mcp.KindObservedRunnerExposed + ":" + m.ID + ":" + r.RootHash, Kind: mcp.KindObservedRunnerExposed,
				Severity: mcp.SeverityWarning, Subject: mcp.Subject{Machine: ref, Runner: r.RootHash},
				Summary:  observedExposedSummary(m.ID, r.Exposed),
				Evidence: mcp.Evidence{ExposedCodes: r.Exposed, RunnersAffected: 1}, Next: machineNext(m.ID)})
		}

		// agent_behind
		switch {
		case m.Agent.Rejected != nil:
			add(mcp.AttentionItem{ID: mcp.KindAgentBehind + ":" + m.ID, Kind: mcp.KindAgentBehind, Severity: mcp.SeverityCritical,
				Subject: mcp.Subject{Machine: ref}, Since: mcp.TimePtr(&m.Agent.Rejected.Since),
				Summary:  rejectedSummary(m.ID, m.Agent.Rejected.Reason),
				Evidence: mcp.Evidence{AgentVersion: mcp.Clean(m.Agent.Version), ServerVersion: api.Version, Rejected: m.Agent.Rejected.Reason, RunnersAffected: m.Runners.Total},
				Next:     mcp.Next{Tool: "version_drift", Args: map[string]string{}}})
		case m.Agent.Drift == api.DriftBehind:
			add(mcp.AttentionItem{ID: mcp.KindAgentBehind + ":" + m.ID, Kind: mcp.KindAgentBehind, Severity: mcp.SeverityWarning,
				Subject:  mcp.Subject{Machine: ref},
				Summary:  fmt.Sprintf("The agent on machine %s is older than the server.", m.ID),
				Evidence: mcp.Evidence{AgentVersion: mcp.Clean(m.Agent.Version), ServerVersion: api.Version, RunnersAffected: m.Runners.Total},
				Next:     mcp.Next{Tool: "version_drift", Args: map[string]string{}}})
		}

		fresh(mcp.KindMemoryPressure, m.LastSeenAt)
	}

	step(ctx, "attn_per_machine")
	// disk_full, memory_pressure and jobs_slow: the same alerts as the
	// Overview and Machines (machineAlerts), so the three never disagree.
	alerts, diskUnknown, err := s.machineAlerts(ctx, now)
	if err != nil {
		return out, err
	}
	checked[mcp.KindDiskFull].Unknown = append(checked[mcp.KindDiskFull].Unknown, diskUnknown...)
	total := map[string]int{}
	for _, mm := range machines {
		total[mm.m.ID] = mm.m.Runners.Total
	}
	for _, a := range alerts {
		it := mcpMachineAlert(a, total[a.MachineID], now)
		add(it)
	}
	fresh(mcp.KindJobsSlow, status0(ctx, s))
	step(ctx, "attn_machine_alerts")

	// github_sync_stale
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return out, err
	}
	burstSaid := false // github_sync_stale says that no on-demand VM starts
	out.JobsFrozenSince, out.OpenJobs = status.JobsFrozenSince(), mcpOpenJobs(status, now, now)
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	fresh(mcp.KindGitHubSyncStale, status.LastSuccessAt)
	// The effective configuration: an app connection, else the poll token
	// (pollingCredential), and at least one watched repo.
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return out, err
	}
	// A credential removed after a sync leaves the job data frozen; without
	// any sync yet, GitHub is simply not set up.
	syncSaid := false
	if (cred.Source != api.SourceNone || status.LastSuccessAt != nil) && len(store.CanonicalJobRepos(settings.WatchedRepos)) > 0 {
		code := ""
		if status.LastError != "" {
			code = syncErrorCode(status.LastError)
		}
		if status.PauseReason != "" {
			code = mcp.SyncErrRateLimited
		}
		// The rule jobs_frozen_since follows, so a frozen reply has its item.
		if status.Stale || code == mcp.SyncErrRateLimited || code == mcp.SyncErrPermission || code == mcp.SyncErrAuth {
			syncSaid = true
			ev := mcp.Evidence{SyncError: code, PauseReason: status.PauseReason}
			summary := "GitHub has not been polled successfully yet; job numbers are empty or stale."
			if status.LastSuccessAt != nil {
				ev.SinceSuccessS = secondsSince(now, *status.LastSuccessAt)
				summary = fmt.Sprintf("The last successful GitHub poll was %s ago; job numbers may be stale.", humanDur(now.Sub(*status.LastSuccessAt)))
			}
			if cred.Source == api.SourceNone {
				summary += " GitHub is not connected."
			}
			if code != "" {
				summary += " The poller reports " + code + "."
			}
			if status.PauseReason != "" && status.NextRetryAt != nil {
				summary += " " + pauseSentence(status.Source, status.PauseReason, *status.NextRetryAt, status.RateRemaining)
			}
			if note := slowedNote(status); note != "" {
				summary += " " + note
			}
			if settings.Burst.Mode == api.BurstOn && !s.Cfg.Demo && !s.Cfg.Dev {
				known, err := s.burstQueueKnown(ctx)
				s.logBurst(ctx, "attention", err)
				if burstSaid = !known && err == nil; burstSaid {
					summary += " No on-demand VM starts meanwhile."
				}
			}
			add(mcp.AttentionItem{ID: mcp.KindGitHubSyncStale, Kind: mcp.KindGitHubSyncStale, Severity: mcp.SeverityWarning,
				Since: mcp.TimePtr(status.LastSuccessAt), Summary: summary, Evidence: ev,
				Next: mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}})
		} else if it := queueReadStale(status, now); it != nil && !s.Cfg.Demo {
			add(*it)
		}
	}
	if status.Queue != nil {
		fresh(mcp.KindQueueReadStale, status.Queue.ReadAt)
		fresh(mcp.KindRunUnread, status.Queue.ReadAt)
		fresh(mcp.KindQueueIncomplete, status.Queue.ReadAt)
		said := false // by run_unread
		// While the read is stale or paused that item says it, and every run is
		// unread. While it fails, the runs are named too: GitHub may fail to give
		// just their jobs, and the item for the read does not say which (#673).
		// That a login's reads get too old before each next one is no such reason:
		// an item that went away with it would come back as new in every cycle.
		stale := queueReadStale(status, now)
		overdue := stale != nil && stale.Severity != mcp.SeverityInfo
		failing := status.Queue.Failed && status.Queue.PauseReason == "" && !status.Queue.NeverSynced
		if status.Queue.RunsUnread > 0 && !s.Cfg.Demo && (failing || status.Queue.ReadAt != nil && !status.Queue.NeverSynced && !overdue) {
			unread, err := s.Store.UnreadRuns(ctx)
			if err != nil {
				return out, err
			}
			for _, r := range unread[:min(len(unread), attnRunsUnread)] {
				if now.Sub(r.Since) >= attnRunUnreadAfter {
					add(runUnread(r, now))
					said = true
				}
			}
		}
		if !syncSaid && !overdue && !said && !s.Cfg.Demo && len(settings.WatchedRepos) > 0 {
			if it := queueIncomplete(status.Queue, settings.Burst, now); it != nil {
				add(*it)
			}
		}
	}

	// github_token_source
	src, err := s.tokenSourceView(ctx)
	if err != nil {
		return out, err
	}
	if src != nil {
		fresh(mcp.KindGitHubTokenSource, &now)
		if src.Error != "" {
			add(mcpTokenSource(src, now))
		} else if !src.InUse { // the server started, and has not asked for a token yet
			unjudged(ctx, mcp.KindGitHubTokenSource, "")
		}
	}

	s.attentionBurst(ctx, settings, now, burstSaid, fresh, add)
	if err := s.attentionScaler(ctx, now, fresh, add); err != nil {
		return out, err
	}

	// repo_exposed (SPEC.md §3.5): critical when public or fork-PR, a
	// warning when unknown. Nothing is stopped automatically.
	step(ctx, "attn_sync")
	exposed, err := s.repoExposures(ctx)
	if err != nil {
		return out, err
	}
	for _, e := range exposed {
		fresh(mcp.KindRepoExposed, e.CheckedAt)
		sev, summary := mcp.SeverityCritical, fmt.Sprintf("A repo with runners created by AgentSmith on %d machines is public or runs fork pull request workflows: fork code can reach those machines. Drain them.", len(e.Machines))
		if e.State == api.ExposureUnknown {
			sev, summary = mcp.SeverityWarning, fmt.Sprintf("A repo with runners created by AgentSmith on %d machines could not be confirmed private without fork pull request workflows.", len(e.Machines))
		}
		next := mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}
		if len(e.Machines) > 0 {
			next = machineNext(e.Machines[0].ID)
		}
		add(mcp.AttentionItem{ID: mcp.KindRepoExposed + ":" + e.Repo, Kind: mcp.KindRepoExposed, Severity: sev,
			Subject: mcp.Subject{Repo: mcp.Clean(e.Repo)}, Since: mcp.TimePtr(e.CheckedAt), Summary: summary,
			Evidence: mcp.Evidence{Exposure: e.State, RunnersAffected: len(e.Machines)}, Next: next})
	}

	step(ctx, "attn_exposure")
	// queue_rising
	fresh(mcp.KindQueueRising, status.LastSuccessAt)
	// Without a credential or a watched repository nobody is meant to read GitHub.
	read := cred.Source != api.SourceNone && len(settings.WatchedRepos) > 0
	github := func(it mcp.AttentionItem) { it.Ended = !read; add(it) }
	if err := s.attentionQueue(ctx, now, status, settings.WatchedRepos, github); err != nil {
		return out, err
	}
	if err := s.attentionRelease(ctx, now, status.Queue, settings.ProviderRules, read, fresh, github); err != nil {
		return out, err
	}
	step(ctx, "attn_queue")

	// load_high
	capa, err := s.computeCapacity(ctx, "7d", windows["7d"], nil, false)
	if err != nil {
		return out, err
	}
	step(ctx, "attn_load")
	fresh(mcp.KindLoadHigh, status.LastSuccessAt)
	for _, p := range append([]api.CapacityPool{capa.Fleet}, capa.Pools...) {
		load, peak := p.LoadPct, p.PeakHourUtilizationPct
		over := load != nil && *load > attnLoadWarn
		peakOver := peak != nil && *peak > attnPeakWarn
		if read && p.Machines > 0 && (load == nil || status.Stale) {
			unjudged(ctx, mcp.KindLoadHigh, mcp.KindLoadHigh+":"+shortHash(p.Name))
		}
		if !over && !peakOver {
			continue
		}
		sev := mcp.SeverityWarning
		if load != nil && *load > attnLoadCrit {
			sev = mcp.SeverityCritical
		}
		var parts []string
		if over {
			parts = append(parts, fmt.Sprintf("estimated load %.0f%% at the target merge rate", *load))
		}
		if peakOver {
			parts = append(parts, fmt.Sprintf("%.0f%% utilization in its busiest hour", *peak))
		}
		// Pool names come from the OS a machine reports: only the known
		// ones go into the sentence.
		poolName, label := knownPool(p.Name), "A pool"
		switch p.Name {
		case "fleet", "darwin", "linux":
			label = "The " + p.Name + " pool"
		}
		github(mcp.AttentionItem{ID: mcp.KindLoadHigh + ":" + shortHash(p.Name), Kind: mcp.KindLoadHigh, Severity: sev,
			Subject:  mcp.Subject{Pool: poolName},
			Summary:  fmt.Sprintf("%s has %s.", label, strings.Join(parts, " and ")),
			Evidence: mcp.Evidence{LoadPct: mcp.PctPtr(load), PeakHourPct: mcp.PctPtr(peak), RunnersAffected: p.Machines},
			Next:     mcp.Next{Tool: "capacity", Args: map[string]string{}}})
	}

	// cost_limit (SPEC.md §3.9)
	fresh(mcp.KindCostLimit, &now)
	behind, err := s.attentionCost(ctx, now, add)
	if err != nil {
		return out, err
	}
	checked[mcp.KindCostLimit].Unknown = append(checked[mcp.KindCostLimit].Unknown, behind...)

	slices.SortFunc(out.Items, func(a, b mcp.AttentionItem) int {
		return cmp.Or(
			cmp.Compare(severityRank[a.Severity], severityRank[b.Severity]),
			cmp.Compare(b.Evidence.RunnersAffected, a.Evidence.RunnersAffected),
			compareSince(a.Since, b.Since),
			cmp.Compare(a.ID, b.ID),
		)
	})
	out.OK, out.Unjudged = len(out.Items) == 0, unknown
	for _, k := range mcp.AttentionKinds {
		out.Checked = append(out.Checked, *checked[k])
	}
	return out, nil
}

// compareSince orders the oldest first; unknown last.
func compareSince(a, b *mcp.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return time.Time(*a).Compare(time.Time(*b))
}

// attentionQueue adds queue_rising: the queue p95 of the waits that ended in the
// last hour (Store.Waits) above both 120 s and twice the 24 h before it (at least 10 jobs),
// and one critical item per repo and label set with a job waiting more than
// 10 minutes: now, or, while GitHub sync is stale, among the jobs last known
// to wait, which the item says with their time. A release job that has an alarm of its own doesn't make it critical.
func (s *Server) attentionQueue(ctx context.Context, now time.Time, status api.GitHubStatus, watched []string, add func(mcp.AttentionItem)) error {
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-25 * time.Hour), To: now})
	if err != nil {
		return err
	}
	ended, err := s.Store.Waits(ctx, records, now.Add(-25*time.Hour), now, store.JobQuery{})
	if err != nil {
		return err
	}
	var last, base []float64
	for _, w := range ended {
		if w.Ended.After(now.Add(-time.Hour)) {
			last = append(last, w.Seconds)
		} else {
			base = append(base, w.Seconds)
		}
	}
	if len(last) >= attnQueueMinJobs {
		p95, b95 := analytics.Percentile(last, .95), analytics.Percentile(base, .95)
		if p95 != nil && b95 != nil && *p95 > attnQueueP95 && *p95 > attnQueueFactor**b95 {
			add(mcp.AttentionItem{ID: mcp.KindQueueRising + ":fleet", Kind: mcp.KindQueueRising, Severity: mcp.SeverityWarning,
				Subject: mcp.Subject{Pool: "fleet", Labels: []string{attnSelfHostedLabel}},
				Summary: fmt.Sprintf("Queue p95 on self-hosted runners was %ds over the last hour, against %ds in the 24 hours before.", int64(*p95), int64(*b95)),
				Evidence: mcp.Evidence{QueueP95S: mcp.Seconds(p95), BaselineP95S: mcp.Seconds(b95), Jobs: ptr(len(last)),
					RunnersAffected: len(last)},
				Next: mcp.Next{Tool: "queue_times", Args: map[string]string{"window": "1h", "group_by": "labels"}}})
		}
	}
	// Every job that has already waited over 10 minutes, with no page
	// limit: newer queued jobs cannot crowd out the oldest stalled one.
	// Last known jobs are measured at the last sync (openJobsAt).
	at := openJobsAt(now, status)
	queued, err := s.Store.QueryJobs(ctx, store.JobQuery{From: openJobsFrom(now, status), To: at.Add(-attnQueueWaitWarn), Status: "queued"})
	if err != nil {
		return err
	}
	rules, err := s.Store.ProviderRules(ctx)
	if err != nil {
		return err
	}
	type key struct{ repo, labels string }
	type wait struct {
		n      int
		oldest time.Time
		labels []string
		repo   string
		group  string // routing.GroupKey, to find its Overview.waiting group
		crit   bool   // one waits over attnQueueWaitCrit and has no release_job_waiting
	}
	var release releaseWaits
	if _, err := s.Store.GetState(ctx, releaseWaitsKey, &release); err != nil {
		return err
	}
	waits := map[key]*wait{}
	for _, q := range queued {
		if !provider.AsksSelfHosted(q.Labels, rules) || at.Sub(q.WaitsSince()) <= attnQueueWaitWarn {
			continue
		}
		labels := cleanLabels(q.Labels)
		slices.Sort(labels)
		k := key{strings.ToLower(q.Repo), strings.Join(labels, ",")}
		// A row the last sync did not read may have started long ago: not a
		// stalled queue. A wait over the limit counts only when the read it is
		// measured to saw the job waiting (SPEC.md §3.1 "Queue read").
		if q.Unconfirmed && !q.LastKnown || status.Queue != nil && status.Queue.ReadAt != nil && !seenByQueueRead(q, *status.Queue.ReadAt) {
			if slices.ContainsFunc(watched, func(repo string) bool { return strings.EqualFold(repo, q.Repo) }) {
				unjudged(ctx, mcp.KindQueueRising, queueWaitID(k.repo, k.labels))
			}
			continue
		}
		w := waits[k]
		if w == nil {
			w = &wait{oldest: q.WaitsSince(), labels: labels, repo: mcp.Clean(q.Repo), group: routing.GroupKey(q.Repo, q.Labels)}
			waits[k] = w
		}
		w.n++
		if since := q.WaitsSince(); since.Before(w.oldest) {
			w.oldest = since
		}
		w.crit = w.crit || at.Sub(q.WaitsSince()) > attnQueueWaitCrit && !release.Jobs[q.ID].Raised
	}
	if len(waits) == 0 {
		return nil
	}
	// Why they wait: the Overview's per-group explanation, by group key.
	pic, err := s.waitingPicture(ctx, now)
	if err != nil {
		return err
	}
	why := map[string]api.WaitingGroup{}
	for _, g := range pic.now.Groups {
		why[routing.GroupKey(g.Repo, g.Labels)] = g
	}
	for k, w := range waits {
		sev := mcp.SeverityWarning
		if w.crit {
			sev = mcp.SeverityCritical
		}
		ev := mcp.Evidence{WaitS: secondsSince(at, w.oldest), Jobs: ptr(w.n), RunnersAffected: w.n}
		if g, ok := why[w.group]; ok {
			mcpWaitWhy(g, &ev)
		}
		summary := fmt.Sprintf("%d job(s) have waited more than 10 minutes for a self-hosted runner; the longest %s.", w.n, humanDur(at.Sub(w.oldest)))
		if status.Stale && status.LastSuccessAt != nil {
			ev.Stale, ev.AsOf = true, mcp.TimePtr(status.LastSuccessAt)
			summary = fmt.Sprintf("%d job(s) had waited more than 10 minutes for a self-hosted runner as of the last GitHub sync, %s ago; the longest %s by then. They may have started since: GitHub sync is not current.",
				w.n, humanDur(now.Sub(at)), humanDur(at.Sub(w.oldest)))
		}
		add(mcp.AttentionItem{ID: queueWaitID(k.repo, k.labels), Kind: mcp.KindQueueRising,
			Severity: sev, Subject: mcp.Subject{Repo: w.repo, Labels: w.labels}, Since: mcp.TimePtr(&w.oldest),
			Summary:  summary,
			Evidence: ev,
			Next:     mcp.Next{Tool: "list_jobs", Args: map[string]string{"repo": w.repo, "status": "queued"}}})
	}
	return nil
}

func queueWaitID(repo, labels string) string {
	return mcp.KindQueueRising + ":wait:" + shortHash(repo+"|"+labels)
}

// shortHash is a stable 12-hex id part for a subject made of outside text,
// so an id never carries a name.
func shortHash(s string) string { return hashToken(s)[:12] }

// runnerDownSince reports whether the trailing samples of the last hour all
// show fewer runners online than the most seen in that hour, and since when.
func runnerDownSince(samples []store.UtilSample, now time.Time) (time.Time, bool) {
	from := now.Add(-attnRunnerLookback).Unix()
	peak := 0
	for _, s := range samples {
		if s.T >= from && s.Online != nil {
			peak = max(peak, *s.Online)
		}
	}
	var since int64
	down := false
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		if s.T < from || s.Online == nil {
			break
		}
		if *s.Online >= peak {
			break
		}
		since, down = s.T, true
	}
	return store.Time(since), down
}

// diskFullSince, for the agent home's volume, is the first sample of the trailing run at or above the
// warning threshold within the samples (24 h).
func diskFullSince(samples []store.UtilSample) *time.Time {
	var at *time.Time
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		if s.DiskTotal == 0 || float64(s.DiskUsed)/float64(s.DiskTotal)*100 < attnDiskWarn {
			break
		}
		t := store.Time(s.T)
		at = &t
	}
	return at
}

// humanDur is a short duration for a summary: "7 minutes", "3 hours".
func humanDur(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()))
	case d < 2*time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// rejectedSummary names which side must be upgraded for a refused agent.
func rejectedSummary(id, reason string) string {
	if reason == "agent_too_new" {
		return fmt.Sprintf("The server refuses the agent on machine %s because the agent is newer than the server; upgrade the server. The machine reports nothing until then.", id)
	}
	return fmt.Sprintf("The server refuses the agent on machine %s because the agent is too old; upgrade the agent. The machine reports nothing until then.", id)
}

// mcpWaitWhy fills a waiting group's explanation for MCP into ev: codes,
// ids and numbers; repo, label and reserved-label names cleaned, in their
// fields.
func mcpWaitWhy(g api.WaitingGroup, ev *mcp.Evidence) {
	machines := func(ms []api.WaitingMachine) []mcp.WaitMatching {
		var out []mcp.WaitMatching
		for _, m := range ms {
			out = append(out, mcp.WaitMatching{NoAgent: m.NoAgent, MachineID: m.MachineID, Runners: m.Runners, Busy: m.Busy,
				Pressure: nonNil(m.Pressure), LabelsUnknown: m.LabelsUnknown, Reserved: m.Reserved, ReservedLabels: cleanLabels(m.ReservedLabels),
				DiskPct: mcp.PctPtr(m.DiskPct), DiskMount: mcp.CleanMount(m.DiskMount), MemPct: mcp.PctPtr(m.MemPct)})
		}
		return out
	}
	ev.Cause, ev.Matching, ev.PossibleMatching = g.Cause, machines(g.Matching), machines(g.PossibleMatching)
	ev.NoAgentRead = mcpNoAgent(g.NoAgentRead)
	for _, it := range g.Idle {
		ev.Idle = append(ev.Idle, mcp.WaitIdle{Reason: it.Reason, Runners: it.Runners, OS: it.OS, Arch: it.Arch, Scope: mcp.Clean(it.Scope),
			Missing: cleanLabels(it.Missing), Lacks: cleanLabels(it.Lacks), ReservedLabel: mcp.Clean(it.ReservedLabel)})
	}
	for _, r := range g.ReservedPossible {
		ev.ReservedPossible = append(ev.ReservedPossible, mcp.WaitReserved{MachineID: r.MachineID, Runners: r.Runners, LabelsUnknown: r.LabelsUnknown, Labels: nonNil(cleanLabels(r.Labels))})
	}
}

// status0 is the last successful GitHub sync: jobs_slow's data time.
func status0(ctx context.Context, s *Server) *time.Time {
	st, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return nil
	}
	return st.LastSuccessAt
}

func memLevelWord(level int) string {
	if level >= api.MemLevelCritical {
		return "critical"
	}
	return "high"
}

// mcpMachineAlert is one machine alert as an attention item: the summary
// a fixed template with the machine id and numbers only.
func mcpMachineAlert(a api.MachineAlert, runners int, now time.Time) mcp.AttentionItem {
	sev := mcp.SeverityWarning
	if a.Severity == "critical" {
		sev = mcp.SeverityCritical
	}
	it := mcp.AttentionItem{ID: a.Kind + ":" + a.MachineID, Kind: a.Kind, Severity: sev,
		Subject: mcp.Subject{Machine: &mcp.MachineRef{ID: a.MachineID, Name: mcp.Clean(a.Machine)}}, Since: mcp.TimePtr(a.Since),
		Evidence: mcp.Evidence{RunnersAffected: runners}, Next: machineNext(a.MachineID)}
	it.Next.Hint = a.Hint
	switch a.Kind {
	case api.AlertDiskFull:
		it.Summary = fmt.Sprintf("The fullest disk on machine %s is %.0f%% full.", a.MachineID, *a.DiskPct)
		it.Evidence.DiskPct, it.Evidence.DiskMount = mcp.PctPtr(a.DiskPct), mcp.CleanMount(a.DiskMount)
	case api.AlertMemoryPressure:
		lasted := humanDur(a.LastAt.Sub(*a.Since))
		switch {
		case a.MemStallPct != nil:
			it.Summary = fmt.Sprintf("Machine %s has been short of memory for %s: tasks waited for it %.0f%% of the last minute.", a.MachineID, lasted, *a.MemStallPct)
		case a.MemLevel != nil:
			it.Summary = fmt.Sprintf("Machine %s has been short of memory for %s: macOS reports %s memory pressure.", a.MachineID, lasted, memLevelWord(*a.MemLevel))
		default:
			it.Summary = fmt.Sprintf("Machine %s has had memory %.0f%% full and swap in use for %s.", a.MachineID, *a.MemPct, lasted)
		}
		it.Evidence.MemPct, it.Evidence.MemStallPct, it.Evidence.MemLevel = mcp.PctPtr(a.MemPct), mcp.PctPtr(a.MemStallPct), a.MemLevel
		if a.SwapUsed != nil {
			it.Evidence.SwapUsed = ptr(int64(min(*a.SwapUsed, 1<<62)))
		}
	case api.AlertJobsSlow:
		it.Summary = fmt.Sprintf("Jobs on machine %s take %.1f× their usual time: p50 %s over the last 6 hours (%d jobs), against %s over the 7 days before.",
			a.MachineID, *a.Factor, humanDur(time.Duration(*a.P50S)*time.Second), a.Jobs, humanDur(time.Duration(*a.BaselineP50S)*time.Second))
		it.Evidence.P50S, it.Evidence.BaselineP50S, it.Evidence.Jobs = mcp.Seconds(a.P50S), mcp.Seconds(a.BaselineP50S), ptr(a.Jobs)
		it.Evidence.Factor = mcp.PctPtr(a.Factor)
	}
	return it
}

// mcpTokenSource is the item for a GitHub App token that cannot be renewed, or
// that reads no watched repository.
func mcpTokenSource(src *api.GitHubTokenSource, now time.Time) mcp.AttentionItem {
	sev, then := mcp.SeverityWarning, "the GitHub login polls"
	if src.Fallback == api.SourceNone {
		sev, then = mcp.SeverityCritical, "nothing polls GitHub: no login is connected"
	}
	since := humanDur(max(0, now.Sub(*src.FailingSince)))
	summary := fmt.Sprintf("The GitHub App token could not be renewed for %s: %s. ", since, tokenErrWords(src.Error))
	until := "Until it works again "
	switch src.Error {
	case api.TokenErrNotInstalled:
		summary = fmt.Sprintf("The GitHub App has not been installed on any watched repository for %s, so its token is not used. ", since)
		until = "Until it is "
	case api.TokenErrRestart:
		summary = fmt.Sprintf("The GitHub App token source was changed %s ago; the AgentSmith server must be restarted to use it. ", since)
		until = "Until then "
	}
	if src.InUse {
		summary += "The current one works until " + src.ExpiresAt.Format("15:04") + " UTC; after that " + then + "."
	} else {
		summary += until + then + "."
	}
	return mcp.AttentionItem{ID: mcp.KindGitHubTokenSource, Kind: mcp.KindGitHubTokenSource, Severity: sev,
		Since: mcp.TimePtr(src.FailingSince), Summary: summary,
		Evidence: mcp.Evidence{TokenError: src.Error, Fallback: src.Fallback},
		Next:     mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}}
}

// pauseSentence says why polling is paused and until when, in words the
// dashboard uses too (SPEC.md §3.1 "Rate limits").
func pauseSentence(source, reason string, until time.Time, remaining *int) string {
	at := until.UTC().Format("15:04") + " UTC"
	switch reason {
	case api.GitHubPauseReserve:
		left := ""
		if remaining != nil {
			left = fmt.Sprintf(" (%d left)", *remaining)
		}
		if source == api.SourceAppToken {
			return "Polling is paused until " + at + ": GitHub's hourly request limit for the GitHub App AgentSmith polls with is running low" + left +
				"; AgentSmith leaves the rest to whatever else uses that App."
		}
		return "Polling is paused until " + at + ": GitHub's hourly request limit for the account AgentSmith uses is running low" + left +
			"; AgentSmith leaves the rest to the other tools signed in as that account."
	case api.GitHubPauseBudget:
		return "Polling is paused until " + at + ": AgentSmith used its own hourly GitHub request budget."
	case api.GitHubPauseRetry:
		return "Polling is paused until " + at + ": GitHub asked AgentSmith to wait (rate limited)."
	}
	return "Polling is paused until " + at + "."
}

// A run is named once its jobs were not read for attnRunUnreadAfter, the
// attnRunsUnread longest unread ones at most.
const (
	attnRunUnreadAfter = 15 * time.Minute
	attnRunsUnread     = 5
	// No read of the queue was complete for so long.
	attnQueueIncompleteAfter = 15 * time.Minute
)

// runUnread is the run_unread item. No machine is stopped until the run is
// read or leaves GitHub's lists, which costs money and is said nowhere else.
func runUnread(r store.UnreadRun, now time.Time) mcp.AttentionItem {
	id := strconv.FormatInt(r.ID, 10)
	return mcp.AttentionItem{ID: mcp.KindRunUnread + ":" + id, Kind: mcp.KindRunUnread, Severity: mcp.SeverityWarning, Since: mcp.TimePtr(&r.Since),
		Subject: mcp.Subject{Repo: mcp.Clean(r.Repo)},
		Summary: fmt.Sprintf("The jobs of open run %s in %s could not be read from GitHub for %s. Jobs may wait in it that are not known, so no machine is stopped until it is read, ends or is cancelled.",
			id, mcp.Clean(r.Repo), humanDur(now.Sub(r.Since))),
		Evidence: mcp.Evidence{},
		Next:     mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}}
}

// queueIncomplete is the item for reads that succeed and leave something out
// each time. nil while queue_read_stale warns, which says more.
func queueIncomplete(q *api.QueueRead, b api.BurstSettings, now time.Time) *mcp.AttentionItem {
	if q.ReadAt == nil || q.IncompleteSince == nil || now.Sub(*q.IncompleteSince) < attnQueueIncompleteAfter {
		return nil
	}
	// What the read left out, not how old it is by now: with a login's 120 s
	// every read gets too old before the next one.
	then := *q
	then.Stale = false
	why := cmp.Or(store.QueueHoldsStops(&then, *q.ReadAt), "the jobs of an open run, or a repository's list of open runs, were read too long ago")
	it := mcp.AttentionItem{ID: mcp.KindQueueIncomplete, Kind: mcp.KindQueueIncomplete, Severity: mcp.SeverityWarning, Since: mcp.TimePtr(q.IncompleteSince),
		Next: mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}}
	it.Summary = fmt.Sprintf("No fast read of the waiting jobs was complete for %s: %s. Jobs may wait that are not known, so no machine is stopped until a read is complete.", humanDur(now.Sub(*q.IncompleteSince)), why)
	if b.Mode != api.BurstOff && len(b.Pools) > 0 {
		kept := "are"
		if b.Mode == api.BurstDryRun {
			kept = "would be"
		}
		it.Summary += " On-demand VMs " + kept + " kept for them only until half of a daily limit is used."
	}
	return &it
}

// queueReadStale is the queue_read_stale item: the waiting and running jobs
// were read longer ago than anything may act on (store.QueueStale) while the
// sync itself is not stale, or the fast read fails or is paused and stops are
// held for it, however new a full sync is. nil while the read is current. A warning when the
// read is overdue, failed or paused; info when the fast read's interval is
// simply longer than that limit, as on a personal login.
func queueReadStale(status api.GitHubStatus, now time.Time) *mcp.AttentionItem {
	q := status.Queue
	if q == nil || q.ReadAt == nil {
		return nil
	}
	stale := store.QueueStale(q, now)
	// A pause holds every stop at once (waitPicture.stopsHeld).
	paused := q.PauseReason != ""
	until := ""
	if q.PausedUntil != nil {
		until = " until " + q.PausedUntil.UTC().Format("15:04") + " UTC"
	}
	if !stale && !paused && !(q.Failed && store.QueueHoldsStops(q, now) != "") {
		return nil
	}
	age := now.Sub(*q.ReadAt)
	interval := time.Duration(q.IntervalS) * time.Second
	it := mcp.AttentionItem{ID: mcp.KindQueueReadStale, Kind: mcp.KindQueueReadStale, Severity: mcp.SeverityWarning, Since: mcp.TimePtr(q.ReadAt),
		Evidence: mcp.Evidence{QueueAgeS: secondsSince(now, *q.ReadAt), PauseReason: q.PauseReason, PausedUntil: mcp.TimePtr(q.PausedUntil)},
		Next:     mcp.Next{Tool: "fleet_summary", Args: map[string]string{}}}
	it.Summary = fmt.Sprintf("The waiting and running jobs were last read from GitHub %s ago, more than the %s anything may act on: no machine is started or stopped until the next read.",
		humanDur(age), humanDur(store.QueueStaleAfter))
	if q.NeverSynced {
		it.Summary = "No full GitHub sync has succeeded yet with this credential, so the waiting jobs are not known: no machine is started or stopped until one does."
	}
	switch {
	case q.PauseReason != "" && !stale:
		it.Summary = "The fast read of the waiting and running jobs is paused" + until + " (" + q.PauseReason + "): no machine is stopped until it runs again. Full syncs do not read all that it does."
	case q.PauseReason != "":
		it.Summary += " The fast read between syncs is paused" + until + " (" + q.PauseReason + ")."
	case q.NeverSynced:
	case q.Failed:
		since := cmp.Or(q.FailedSince, q.ReadAt)
		it.Since = mcp.TimePtr(since)
		it.Summary = fmt.Sprintf("The last fast read of the waiting and running jobs failed, and none has succeeded since %s ago: no machine is stopped until one does. Full syncs do not read all that it does.", humanDur(now.Sub(*since)))
		if stale {
			it.Summary += fmt.Sprintf(" The jobs were last read %s ago, more than the %s anything may act on, so none is started either.", humanDur(age), humanDur(store.QueueStaleAfter))
		}
	case interval > 0 && age <= interval+queueReadTimeMin:
		it.Severity = mcp.SeverityInfo
		it.Summary += fmt.Sprintf(" The fast read runs every %s here, so this happens in every cycle.", humanDur(interval))
	}
	return &it
}
