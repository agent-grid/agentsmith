package server

// MCP tools (SPEC.md §5.5). Each tool reads through the same store queries
// and analytics as the UI API, so its numbers are the dashboard's, and
// builds its result from the allowlisted view types in internal/mcp.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	mcpDefaultLimit = 25
	mcpMaxLimit     = 100
	mcpRecentJobs   = 5
	mcpMaxLabels    = 32
)

func (s *Server) mcpTools() []mcp.Tool {
	tools := append(s.mcpFleetTools(), append(s.mcpJobTools(), s.mcpAttentionTool(), s.mcpBurstTool(), s.mcpHoldsTool())...)
	tools = append(tools, s.mcpDrainTools()...)
	tools = append(tools, s.mcpJoinTools()...)
	tools = append(tools, s.mcpSyncTool())
	for i := range tools {
		if props, _ := tools[i].OutputSchema["properties"].(map[string]any); props[mcp.JobsFrozenField] != nil {
			tools[i].Description += mcp.FrozenHint
		}
		// Every call times its steps; a slow one logs them (issue #189).
		call, what := tools[i].Call, "mcp "+tools[i].Name
		tools[i].Call = func(ctx context.Context, raw json.RawMessage) (any, int, error) {
			ctx, done := s.withSteps(ctx, what)
			defer done()
			return call(ctx, raw)
		}
	}
	return tools
}

func (s *Server) mcpFleetTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Access: mcp.ReadTool,
			Name:   "fleet_summary",
			Title:  "Fleet summary",
			Heavy:  true, // it counts what_needs_attention
			Description: "Machines and runners by state, jobs in the window with success rate, utilization, queue time and duration " +
				"(mean, p5, p10, p50, p95, p99), " +
				"hosted minutes, agent drift, draining machines and the GitHub sync state. Start here.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window": mcp.WindowArg("24h", "1h", "24h", "7d", "14d", "30d", "90d").With("description",
					"Time window; default 24h. Job numbers cover the whole window; utilization and coverage cover at most the last 7 days (sample_window), since machine samples are kept 7 days. history_start says where job history begins; 14d and longer add a daily queue_trend."),
				"repos": mcpReposArg.With("description",
					"Watched repos (owner/repo), at most 20: job numbers count only them; machine, runner and utilization numbers stay fleet-wide and are listed in fleet_wide."),
			}),
			OutputSchema: mcp.FleetSummarySchema,
			Call:         s.toolFleetSummary,
		},
		{
			Access:      mcp.ReadTool,
			Name:        "list_machines",
			Title:       "List machines",
			Description: "One compact row per machine: status, runners, latest CPU, memory and disk, 24 h utilization, agent version, drain and since when it is idle. " + mcp.IdleText,
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"status": mcp.Enum("Only machines in this state.", "online", "busy", "offline", "draining"),
				"os":     mcp.Enum("Only this OS.", "darwin", "linux", "windows"),
				"limit":  mcp.LimitArg,
				"cursor": mcp.CursorArg,
			}),
			OutputSchema: mcp.MachineListSchema,
			Call:         s.toolListMachines,
		},
		{
			Access: mcp.ReadTool,
			Name:   "get_machine",
			Title:  "Get machine",
			Description: "One machine: its row, host facts, a bucketed series of CPU, memory, disk, load and busy runners, " +
				"its runners and its last 5 jobs. Name it by id or exact display name. " + mcp.RunnerListText + mcp.IdleText,
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"machine": mcp.Str("Machine id (m_…) or exact display name, case-insensitive.").With("maxLength", 256),
				"window":  mcp.WindowArg("24h", "1h", "24h", "7d"),
				"cursor":  mcp.CursorArg.With("description", "next_cursor from a previous get_machine: the next page of runners."),
			}, "machine"),
			OutputSchema: mcp.MachineDetailSchema,
			Call:         s.toolGetMachine,
		},
	}
}

// decodeArgs decodes validated arguments into dst.
func decodeArgs(raw json.RawMessage, dst any) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return &mcp.ArgError{Msg: "arguments do not match the input schema"}
	}
	return nil
}

// jobsFrozenSince is jobs_frozen_since for a result built from job data that
// needs nothing else of the GitHub status.
func (s *Server) jobsFrozenSince(ctx context.Context) (string, error) {
	status, err := s.Store.JobGitHubStatus(ctx)
	return status.JobsFrozenSince(), err
}

func (s *Server) mcpNow() time.Time { return s.Now().UTC().Truncate(time.Second) }

// ---------------------------------------------------------------------------
// fleet_summary

// fleetSummaryFields are the top-level fields of fleet_summary that a
// project filter can leave fleet-wide. The overview's fleet_wide also names
// fields fleet_summary doesn't have (timeseries.*, exposed, setup); only
// these are reported, so every name in fleet_wide is one the reply carries.
var fleetSummaryFields = map[string]bool{"machines": true, "runners": true, "utilization_pct": true, "coverage_pct": true, "agents": true, "draining": true,
	"waiting.idle_runners": true, "burst": true, "machine_timing": true}

func mcpFleetWide(names []string) []string {
	var out []string
	for _, n := range names {
		if fleetSummaryFields[n] {
			out = append(out, n)
		}
	}
	return out
}

func mcpTimingStats(t api.TimingStats) mcp.TimingStats {
	return mcp.TimingStats{Total: t.Total, Measured: t.Measured, Failed: t.Failed, Unknown: t.Unknown,
		Pending: t.Pending, Retried: t.Retried, Slow: t.Slow, P50S: t.P50S, P95S: t.P95S}
}

func (s *Server) toolFleetSummary(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window string   `json:"window"`
		Repos  []string `json:"repos"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, "", a.Repos)
	if err != nil {
		return nil, 0, err
	}
	if a.Window == "" {
		a.Window = "24h"
	}
	window, d := a.Window, overviewWindows[a.Window]
	// The overview and the attention count below (whose load check is a
	// 7-day capacity) see one instant and share one 7-day sample read; the
	// overview's window is cut from it (issue #189).
	ctx = withRequestMemo(withSamplesMemo(s.withRequestNow(ctx)))
	at := s.requestNow(ctx)
	if _, err := s.jobSamples(ctx, at.Add(-windows["7d"]), at); err != nil {
		return nil, 0, err
	}
	step(ctx, "shared_samples")
	ov, err := s.computeOverview(ctx, window, d, repos...)
	if err != nil {
		return nil, 0, err
	}
	now := s.mcpNow()
	out := mcp.FleetSummary{
		JobsFrozenSince: ov.JobsFrozenSince,
		AsOf:            mcp.Time(now), Window: window,
		Machines: mcpCounts(ov.Machines), Runners: mcpCounts(ov.Runners),
		Jobs: mcp.JobStats{
			Count: ov.Jobs.Count, SuccessPct: mcp.PctPtr(ov.Jobs.SuccessPct), Minutes: int64(math.Round(ov.Jobs.Minutes)),
			QueueP5S: mcp.Seconds(ov.Jobs.QueueP5S), QueueP10S: mcp.Seconds(ov.Jobs.QueueP10S),
			QueueP50S: mcp.Seconds(ov.Jobs.QueueP50S), QueueP95S: mcp.Seconds(ov.Jobs.QueueP95S), QueueP99S: mcp.Seconds(ov.Jobs.QueueP99S),
			QueueMeanS: mcp.Seconds(ov.Jobs.QueueMeanS), CancelledWaiting: mcp.CancelledWaiting(ov.Jobs.CancelledWaiting),
			QueueJobs: ov.Jobs.QueueJobs, QueueOver5m: ov.Jobs.QueueOver5m, QueueOver5mPct: mcp.PctPtr(ov.Jobs.QueueOver5mPct),
			DurationMaxS: mcp.Seconds(ov.Jobs.DurationMaxS),
			DurationP5S:  mcp.Seconds(ov.Jobs.DurationP5S), DurationP10S: mcp.Seconds(ov.Jobs.DurationP10S),
			DurationP50S: mcp.Seconds(ov.Jobs.DurationP50S), DurationP95S: mcp.Seconds(ov.Jobs.DurationP95S),
			DurationP99S: mcp.Seconds(ov.Jobs.DurationP99S), DurationMeanS: mcp.Seconds(ov.Jobs.DurationMeanS),
		},
		UtilizationPct: mcp.PctPtr(ov.UtilizationPct), CoveragePct: mcp.Pct(ov.CoveragePct),
		HostedMinutes: int64(math.Round(ov.HostedMinutes)), OtherMinutes: int64(math.Round(ov.OtherMinutes)),
		RunnerMinutes: runnerMins(ov.RunnerMinutes),
		Agents:        mcp.AgentDrift{Behind: ov.Agents.Behind, Ahead: ov.Agents.Ahead, Rejected: ov.Agents.Rejected},
		Draining:      []mcp.DrainLine{},
		GitHub:        mcpSync(ov.GitHub, s.Now()),
		OpenJobs:      mcpOpenJobs(ov.GitHub, s.Now(), at),
		ServerVersion: api.Version,
		Repos:         cleanRepos(ov.Repos),
		FleetWide:     mcpFleetWide(ov.FleetWide),
		SampleWindow:  ov.SampleWindow,
		HistoryStart:  mcp.TimePtr(ov.HistoryStart),
	}
	if err := s.addBusyWithoutJob(ctx, &out.OpenJobs); err != nil {
		return nil, 0, err
	}
	if t := ov.MachineTiming; t != nil {
		out.MachineTiming = &mcp.MachineTimingSummary{Starts: mcpTimingStats(t.Starts), Stops: mcpTimingStats(t.Stops)}
	}
	for _, q := range ov.QueueTrend {
		out.QueueTrend = append(out.QueueTrend, mcp.QueueDay{Day: q.Day, JobsStarted: q.JobsStarted, N: q.N,
			P50S: mcp.Seconds(q.P50S), P95S: mcp.Seconds(q.P95S), P99S: mcp.Seconds(q.P99S), Over5m: q.Over5m, Over5mPct: mcp.PctPtr(q.Over5mPct), Partial: q.Partial})
	}
	out.GitHub.Credential = ov.GitHub.Source // that can poll now, as Configured (SPEC.md §4.1.1)
	if att, err := s.attention(ctx); err == nil {
		out.AttentionCount = ptr(len(att.Items))
	} else if ctx.Err() != nil {
		return nil, 0, err
	}
	out.Live, out.Waiting = mcpLive(ov.Live), mcpWaiting(ov.Waiting)
	out.Capability = []mcp.Capability{}
	out.CapabilityMore, out.CapabilityUnlabelled = ov.CapabilityMore, ov.CapabilityUnlabelled
	for _, c := range ov.Capability {
		labels, more := mcpGroupLabels(c.Labels)
		row := mcp.Capability{Stale: c.Stale, Labels: labels, MoreLabels: more, Runners: c.Runners, Busy: c.Busy, Possible: c.Possible, PossibleBusy: c.PossibleBusy,
			PossibleLabelsUnknown: c.PossibleLabelsUnknown, WaitingLabelsUnknown: c.WaitingLabelsUnknown,
			Waiting: c.Waiting, WaitingRunners: c.WaitingRunners, WaitingPossible: c.WaitingPossible,
			WaitingPossibleBusy: c.WaitingPossibleBusy, WaitingUnmatched: c.WaitingUnmatched, IdleCanTake: c.IdleCanTake,
			RunnersNoAgent: c.RunnersNoAgent, BusyNoAgent: c.BusyNoAgent, IdleNoAgent: c.IdleNoAgent,
			WaitingRunnersNoAgent: c.WaitingRunnersNoAgent, IdleCanTakeNoAgent: c.IdleCanTakeNoAgent,
			WaitingMatchedNoAgent: c.WaitingMatchedNoAgent, NoAgentRead: mcpNoAgent(c.NoAgentRead)}
		row.OldestWaitS = c.LongestWaitS
		out.Capability = append(out.Capability, row)
	}
	out.Burst = mcpBurst(ov.Burst)
	for _, dr := range ov.Draining {
		out.Draining = append(out.Draining, mcp.DrainLine{
			Machine: mcp.MachineRef{ID: dr.MachineID, Name: mcp.Clean(dr.MachineName)},
			State:   dr.State, Until: dr.Until, Stale: dr.Stale, Waiting: dr.Waiting,
		})
	}
	return &out, len(out.Draining), nil
}

func mcpCounts(c api.Counts) mcp.Counts {
	return mcp.Counts{Total: c.Total, Online: c.Online, Busy: c.Busy, Offline: c.Offline, Draining: c.Draining, Stopped: c.Stopped, MachineStopped: c.MachineStopped, Reserved: c.Reserved}
}

// mcpLive is fleet_summary.live.
func mcpLive(l api.OpenTotals) mcp.LiveJobs {
	out := mcp.LiveJobs{Waiting: l.Waiting, Pending: l.Pending, Running: l.Running, RunningFleet: l.RunningFleet, RunningOwnNoAgent: l.RunningOwnNoAgent, Unconfirmed: l.Unconfirmed, ProbablyFinished: l.ProbablyFinished,
		WaitingEarlierRead: mcpEarlierRead(l.WaitingEarlierRead), RunningEarlierRead: mcpEarlierRead(l.RunningEarlierRead), OldestWaitS: l.LongestWaitS}
	return out
}

// mcpEarlierRead is nil for none.
func mcpEarlierRead(e *api.EarlierRead) *mcp.EarlierRead {
	if e == nil {
		return nil
	}
	return &mcp.EarlierRead{Jobs: e.Jobs, ReadAt: mcp.Time(e.ReadAt)}
}

// mcpWaiting is fleet_summary.waiting: counts, and names only in the groups'
// cleaned fields.
func mcpWaiting(w api.WaitingNow) mcp.Waiting {
	out := mcp.Waiting{Jobs: w.Jobs, IdleRunners: w.IdleRunners, IdleCanTake: w.IdleCanTake, IdlePossible: w.IdlePossible,
		IdlePossibleLabelsUnknown: w.IdlePossibleLabelsUnknown, LabelsUnknown: mcpLabelsUnknown(w.LabelsUnknown),
		IdleCantTake: w.IdleCantTake, IdleCantTakeReserved: w.IdleCantTakeReserved, IdleCantTakeLabels: w.IdleCantTakeLabels,
		IdleCantTakeScope: w.IdleCantTakeScope, Groups: []mcp.WaitingGroup{}}
	for _, g := range w.Groups {
		if len(out.Groups) == mcp.MaxWaitingGroups {
			out.Truncated = true
			break
		}
		labels, more := mcpGroupLabels(g.Labels)
		out.Truncated = out.Truncated || more > 0
		out.Groups = append(out.Groups, mcp.WaitingGroup{Stale: g.Stale, Repo: mcp.Clean(g.Repo), Labels: labels, MoreLabels: more, Jobs: g.Jobs,
			OldestWaitS: g.LongestWaitS, Hosted: g.Hosted,
			Eligible: g.Eligible, EligibleBusy: g.EligibleBusy, Possible: g.Possible, PossibleBusy: g.PossibleBusy,
			PossibleLabelsUnknown: g.PossibleLabelsUnknown,
			EligibleNoAgent:       g.EligibleNoAgent, EligibleBusyNoAgent: g.EligibleBusyNoAgent, NoAgentRead: mcpNoAgent(g.NoAgentRead)})
	}
	return out
}

func mcpNoAgent(r api.NoAgentRead) mcp.NoAgentRead {
	out := mcp.NoAgentRead{NoAgentAsOf: mcp.TimePtr(r.NoAgentAsOf), NoAgentStale: r.NoAgentStale}
	for i, u := range r.NoAgentUnknown {
		if i == mcp.MaxNoAgentUnknown {
			out.NoAgentUnknownMore = len(r.NoAgentUnknown) - i
			break
		}
		out.NoAgentUnknown = append(out.NoAgentUnknown, mcp.NoAgentUnknown{Scope: mcp.Clean(u.Scope), Reason: u.Reason, ReadAt: mcp.TimePtr(u.ReadAt)})
	}
	return out
}

// mcpBurst is fleet_summary.burst; nil while burst is off.
func mcpBurst(b *api.BurstState) *mcp.Burst {
	if b == nil {
		return nil
	}
	out := &mcp.Burst{Mode: b.Mode, Wanted: b.Wanted, Kept: b.Kept, Unserved: b.Unserved, Reason: b.Reason, Groups: []mcp.BurstGroup{},
		PeakVMs24h: b.Day.PeakVMs, PeakUnserved24h: b.Day.PeakUnserved, VMHours24h: b.Day.VMHours, HoursCovered24h: b.Day.HoursCovered,
		USD24h: b.Day.USD, MaxUSDPerDay: b.MaxUSDPerDay, EarlierRead: mcpEarlierRead(b.EarlierRead),
		ExistingNoAgent: b.ExistingNoAgent, NoAgentRead: mcpNoAgent(b.NoAgentRead)}
	for _, g := range b.Groups {
		if len(out.Groups) == mcp.MaxWaitingGroups {
			out.MoreGroups = len(b.Groups) - len(out.Groups)
			break
		}
		labels, more := mcpGroupLabels(g.Labels)
		out.Groups = append(out.Groups, mcp.BurstGroup{Repo: mcp.Clean(g.Repo), Labels: labels, MoreLabels: more, Waiting: g.Waiting, Overdue: g.Overdue,
			OldestWaitS: g.LongestWaitS, Wanted: g.Wanted, Reason: g.Reason})
	}
	return out
}

func mcpLabelsUnknown(in []api.LabelsUnknown) []mcp.LabelsUnknown {
	var out []mcp.LabelsUnknown
	for _, l := range in {
		if len(out) == mcp.MaxWaitingGroups {
			break
		}
		out = append(out, mcp.LabelsUnknown{Scope: mcp.Clean(l.Scope), Reason: l.Reason, Runners: l.Runners})
	}
	return out
}

// mcpGroupLabels is a label set's cleaned labels, at most MaxWaitingLabels,
// and how many were left out.
func mcpGroupLabels(set []string) (labels []string, more int) {
	labels = nonNil(cleanLabels(set))
	if n := len(labels) - mcp.MaxWaitingLabels; n > 0 {
		return labels[:mcp.MaxWaitingLabels], n
	}
	return labels, 0
}

// mcpOpenJobs says whether the reply's open jobs are current (SPEC.md §3.1).
// now is the time the read's age is counted to. g is read before the jobs of
// the reply, which has only those created up to until: complete_as_of is never
// newer than either, also when a read ends while the reply is built.
func mcpOpenJobs(g api.GitHubStatus, now, until time.Time) mcp.OpenJobs {
	out := mcp.OpenJobs{Stale: g.Stale, AsOf: mcp.TimePtr(g.LastSuccessAt), NextRetryAt: mcp.TimePtr(g.NextRetryAt), PauseReason: g.PauseReason, Note: slowedNote(g),
		ReadStale: store.QueueStale(g.Queue, now)}
	if g.Queue != nil && g.Queue.ReadAt != nil {
		out.ReadAt, out.AgeS = mcp.TimePtr(g.Queue.ReadAt), secondsSince(now, *g.Queue.ReadAt)
	}
	if q := g.Queue; q != nil {
		out.RunsUnread, out.ListCapped, out.NeverSynced = q.RunsUnread, q.ListCapped, q.NeverSynced
		out.QueuePauseReason, out.QueuePausedUntil = q.PauseReason, mcp.TimePtr(q.PausedUntil)
	}
	if !g.Stale {
		if at := store.QueueCompleteAsOf(g.Queue, now); at != nil && at.After(until) {
			if now.Sub(until) <= store.QueueStaleAfter {
				out.CompleteAsOf = mcp.TimePtr(&until)
			}
		} else {
			out.CompleteAsOf = mcp.TimePtr(at)
		}
	}
	return out
}

// addBusyWithoutJob adds busy_without_job to o, as of the complete_as_of that o
// gives; without one it is left out. Only the MCP tools ask for it: what reads
// the GitHub status otherwise, the scaler and the alarms too, does without.
func (s *Server) addBusyWithoutJob(ctx context.Context, o *mcp.OpenJobs) (err error) {
	if o.CompleteAsOf != nil {
		o.BusyWithoutJob, err = s.Store.BusyWithoutJob(ctx, time.Time(*o.CompleteAsOf))
	}
	return err
}

// slowedNote says in words that the next sync comes later than the interval,
// "" when it does not.
func slowedNote(g api.GitHubStatus) string {
	if g.SlowedBy == "" || g.NextSyncAt == nil {
		return ""
	}
	why := "AgentSmith's own hourly request cap"
	if g.SlowedBy == api.GitHubPauseReserve {
		why = "GitHub has few requests left for this account"
		if g.Source == api.SourceAppToken {
			why = "GitHub has few requests left for this GitHub App"
			if q := g.Queue; q != nil && q.ReadAt != nil && q.PauseReason == "" {
				why = "this GitHub App's requests are shared: the queue read comes first, full syncs are spread over what is left"
			}
		}
	}
	return "Sync slowed to save GitHub requests: next at " + g.NextSyncAt.UTC().Format("15:04") + " UTC (" + why + ")."
}

// mcpSync reduces the GitHub status to the sync state: never the free-text
// error, the login or any app id.
func mcpSync(g api.GitHubStatus, now time.Time) mcp.SyncState {
	out := mcp.SyncState{Configured: g.Configured, LastSuccessAt: mcp.TimePtr(g.LastSuccessAt), NextRetryAt: mcp.TimePtr(g.NextRetryAt),
		PollIntervalS: g.PollIntervalS, RequestsPerHour: g.RequestsPerHour,
		SlowedBy: g.SlowedBy, NextSyncAt: mcp.TimePtr(g.NextSyncAt), Note: slowedNote(g)}
	if u := g.RequestsUsed; u != nil {
		out.RequestsUsed = &mcp.RequestsUsed{Sync: u.Sync, SyncCap: u.SyncCap, Queue: u.Queue, QueueCap: u.QueueCap}
	}
	if g.LastError != "" {
		out.Error = syncErrorCode(g.LastError)
	}
	if g.PauseReason != "" {
		// Every pause is a rate limit, GitHub's or AgentSmith's own.
		out.Error, out.PauseReason = mcp.SyncErrRateLimited, g.PauseReason
	}
	out.OK = g.Configured && out.Error == "" && g.LastSuccessAt != nil && !g.Stale
	if q := g.Queue; q != nil {
		out.QueueReadAt, out.QueueStale, out.QueuePauseReason = mcp.TimePtr(q.ReadAt), store.QueueStale(q, now), q.PauseReason
		out.QueuePausedUntil = mcp.TimePtr(q.PausedUntil)
		if q.ReadAt != nil {
			out.QueueAgeS = secondsSince(now, *q.ReadAt)
		}
	}
	return out
}

// syncErrorCode maps a poller error to a fixed code.
func syncErrorCode(msg string) string {
	m := strings.ToLower(msg)
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(m, w) })
	}
	switch {
	case has("rate limit", "rate-limit", "secondary limit", "throttl"):
		return mcp.SyncErrRateLimited
	case has("permission", "forbidden", "403", "not accessible", "resource not accessible"):
		return mcp.SyncErrPermission
	case has("401", "unauthorized", "bad credentials", "credential", "token"):
		return mcp.SyncErrAuth
	case has("dial", "timeout", "connection", "network", "no such host", "eof"):
		return mcp.SyncErrNetwork
	}
	return mcp.SyncErrOther
}

// ---------------------------------------------------------------------------
// Machines

// mcpMachine is a machine with what its row and detail need.
type mcpMachine struct {
	m       api.Machine
	runners []api.Runner
	row     mcp.MachineRow
	idle    map[[2]string]mcp.Idle // of each runner, by machine id and root hash
}

// mcpMachines builds every machine that is not revoked, by name.
func (s *Server) mcpMachines(ctx context.Context) ([]mcpMachine, error) {
	now := s.Now()
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := s.Store.RunnerCountsByMachine(ctx)
	if err != nil {
		return nil, err
	}
	facts, err := s.Store.ProvisionFacts(ctx)
	if err != nil {
		return nil, err
	}
	idle, runnerIdle, err := s.idleTimes(ctx, rows, now)
	if err != nil {
		return nil, err
	}
	out := make([]mcpMachine, 0, len(rows))
	for _, r := range rows {
		m, err := s.buildMachine(ctx, r, counts[r.ID], now)
		if err != nil {
			return nil, err
		}
		runners, err := s.Store.ListRunners(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		m.RunnerOrders = runnerOrders(r, facts[r.ID], "", "")
		one := mcpMachine{m: m, runners: runners, row: machineRow(m, runners), idle: runnerIdle}
		one.row.Idle = idle[r.ID]
		out = append(out, one)
	}
	return out, nil
}

func machineRow(m api.Machine, runners []api.Runner) mcp.MachineRow {
	row := mcp.MachineRow{
		ID: m.ID, Name: mcp.Clean(m.DisplayName), OS: mcp.Clean(m.Host.OS), Arch: mcp.Clean(m.Host.Arch),
		Status: m.Status, LastSeenAt: mcp.TimePtr(m.LastSeenAt),
		Runners:           mcp.RunnerTally{Online: m.Runners.Online, Busy: m.Runners.Busy, Total: m.Runners.Total, Stopped: m.Runners.Stopped, MachineStopped: m.Runners.MachineStopped},
		Utilization24hPct: mcp.PctPtr(m.UtilizationPct),
		Agent:             mcp.AgentState{Version: mcp.Clean(m.Agent.Version), Drift: m.Agent.Drift},
	}
	for _, r := range runners {
		if r.Failing {
			row.Runners.Failing++
		}
	}
	if m.RunnerOrders != nil {
		row.AdmissionClosed = m.RunnerOrders.AdmissionClosed
		row.Degraded = m.RunnerOrders.Degraded
	}
	if m.Agent.Rejected != nil {
		row.Agent.Rejected = m.Agent.Rejected.Reason
	}
	if l := m.Latest; l != nil {
		row.CPUPct = mcp.PctPtr(&l.CPUPct)
		if m.Host.MemTotal > 0 {
			v := min(100, float64(l.MemUsed)/float64(m.Host.MemTotal)*100)
			row.MemPct = mcp.PctPtr(&v)
		}
		if l.DiskTotal > 0 {
			v := min(100, float64(l.DiskUsed)/float64(l.DiskTotal)*100)
			row.DiskPct = mcp.PctPtr(&v)
		}
	}
	if m.Stopped != nil {
		row.Stopped = &mcp.StopMark{At: mcp.Time(m.Stopped.At), By: m.Stopped.By}
	}
	if m.Drain != nil {
		row.Drain = &mcp.DrainState{State: m.Drain.State, Until: m.Drain.Until}
	}
	return row
}

func (s *Server) toolListMachines(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Status string `json:"status"`
		OS     string `json:"os"`
		Limit  int    `json:"limit"`
		Cursor string `json:"cursor"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	off, err := mcp.ParseOffsetCursor(a.Cursor)
	if err != nil {
		return nil, 0, err
	}
	limit := a.Limit
	if limit == 0 {
		limit = mcpDefaultLimit
	}
	limit = min(limit, mcpMaxLimit)
	all, err := s.mcpMachines(ctx)
	if err != nil {
		return nil, 0, err
	}
	var match []mcp.MachineRow
	for _, m := range all {
		switch {
		case a.OS != "" && m.m.Host.OS != a.OS:
			continue
		case a.Status == "draining" && !drainHolds(m.m.Drain):
			continue
		case a.Status != "" && a.Status != "draining" && m.m.Status != a.Status:
			continue
		}
		match = append(match, m.row)
	}
	start := min(off, len(match))
	end := min(start+limit, len(match))
	out := &mcp.MachineList{AsOf: mcp.Time(s.mcpNow()), Items: append([]mcp.MachineRow{}, match[start:end]...), Start: start}
	if end < len(match) {
		out.NextCursor = mcp.OffsetCursor(end)
	}
	// A page over 64 KiB is cut short by the protocol (MachineList.Cut).
	return out, len(out.Items), nil
}

// resolveMachine finds a machine by id or by exact display name
// (case-insensitive). Unknown and ambiguous names are tool errors that name
// the next step.
func resolveMCPMachine(all []mcpMachine, ref string) (mcpMachine, error) {
	ref = strings.TrimSpace(ref)
	for _, m := range all {
		if m.m.ID == ref {
			return m, nil
		}
	}
	var hits []mcpMachine
	for _, m := range all {
		if strings.EqualFold(m.m.DisplayName, ref) {
			hits = append(hits, m)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return mcpMachine{}, mcp.Errorf("unknown machine '%s'; call list_machines", mcp.Clean(ref))
	}
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		ids = append(ids, h.m.ID)
	}
	return mcpMachine{}, mcp.Errorf("machine name '%s' is ambiguous; use one of these ids: %s", mcp.Clean(ref), strings.Join(ids, ", "))
}

// mcpSeriesBucket is get_machine's bucket per window (at most 168 points).
func mcpSeriesBucket(window string) time.Duration {
	switch window {
	case "1h":
		return time.Minute
	case "7d":
		return time.Hour
	}
	return 15 * time.Minute
}

func (s *Server) toolGetMachine(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Machine string `json:"machine"`
		Window  string `json:"window"`
		Cursor  string `json:"cursor"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	if a.Window == "" {
		a.Window = "24h"
	}
	runnerStart, err := mcp.ParseOffsetCursor(a.Cursor)
	if err != nil {
		return nil, 0, err
	}
	all, err := s.mcpMachines(ctx)
	if err != nil {
		return nil, 0, err
	}
	m, err := resolveMCPMachine(all, a.Machine)
	if err != nil {
		return nil, 0, err
	}
	var list store.RunnerList
	if list, m.runners, err = s.Store.RunnerList(ctx, m.m.ID, s.Now()); err != nil {
		return nil, 0, err
	}
	now := s.mcpNow()
	bucket := mcpSeriesBucket(a.Window)
	// Start on a bucket boundary so the window holds whole buckets only.
	since := now.Add(-windows[a.Window]).Truncate(bucket).Add(bucket)
	series, err := s.Store.MachineSeries(ctx, m.m.ID, since, bucket, m.m.Host.MemTotal)
	if err != nil {
		return nil, 0, err
	}
	// Store records, not api.Job, so the fork marker survives.
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{Machine: m.m.ID, From: now.Add(-windows["30d"]), Limit: mcpRecentJobs})
	if err != nil {
		return nil, 0, err
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	h := m.m.Host
	out := &mcp.MachineDetail{
		JobsFrozenSince: frozen,
		AsOf:            mcp.Time(now), Window: a.Window, Machine: m.row, RunnersTotal: len(m.runners),
		RunnerStart: min(runnerStart, len(m.runners)),
		RunnersAsOf: mcp.TimePtr(list.AsOf), RunnersCurrent: list.Current,
		Host: mcp.HostFacts{
			Hostname: mcp.Clean(h.Hostname), CPUModel: mcp.Clean(h.CPUModel), Cores: h.Cores,
			MemTotal: h.MemTotal, SwapTotal: h.SwapTotal, Kernel: mcp.Clean(h.Kernel), UptimeS: h.UptimeS,
		},
		Series: make([]mcp.SeriesPt, 0, len(series)), Runners: make([]mcp.RunnerView, 0, len(m.runners)),
		RecentJobs: make([]mcp.JobRow, 0, len(jobs)),
	}
	timing, err := s.recentMachineTiming(ctx, m.m.ID, now)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range timing {
		out.MachineTiming = append(out.MachineTiming, mcp.MachineTiming{
			ID: r.ID, Action: r.Action, Source: r.Source, VMSize: mcp.Clean(r.VMSize), At: mcp.TimePtr(r.At),
			AttemptAt: mcp.TimePtr(r.AttemptAt), SentAt: mcp.TimePtr(r.SentAt),
			TriedAt: mcp.TimePtr(r.TriedAt), Tries: r.Tries, DueAt: mcp.TimePtr(r.DueAt),
			AzureAt: mcp.TimePtr(r.AzureAt), ReadyAt: mcp.TimePtr(r.ReadyAt), MatchingAt: mcp.TimePtr(r.MatchingAt),
			FirstJobAt: mcp.TimePtr(r.FirstJobAt), WaitS: r.WaitS, CancelledWaiting: r.CancelledWaiting,
			DurationS: r.DurationS, Outcome: r.Outcome, Slow: r.Slow,
		})
	}
	if m.m.Latest != nil {
		for _, d := range m.m.Latest.Disks {
			out.Disks = append(out.Disks, mcp.Disk{Mount: mcp.CleanMount(d.Mount), Total: d.Total, Used: d.Used})
		}
	}
	for _, p := range series {
		out.Series = append(out.Series, mcp.SeriesPt{
			T: mcp.Time(p.T), CPUPct: mcp.Pct(p.CPUPct), CPUMaxPct: mcp.Pct(p.CPUMaxPct), CPUSaturatedPct: mcp.PctPtr(p.CPUSaturatedPct), MemPct: mcp.PctPtr(p.MemPct), DiskPct: mcp.PctPtr(p.DiskPct),
			Load1: mcp.PctPtr(p.Load1), BusyRunners: mcp.PctPtr(p.BusyRunners),
			PSICPUPct: mcp.PctPtr(p.PSICPUPct), PSIMemPct: mcp.PctPtr(p.PSIMemPct), PSIIOPct: mcp.PctPtr(p.PSIIOPct),
			SwapInBps: wholePtr(p.SwapInBps), SwapOutBps: wholePtr(p.SwapOutBps), MemLevel: p.MemLevel, Thermal: p.Thermal,
		})
	}
	fleet, _, err := s.loadFleet(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	describeRunners(m.runners, m.m.ID, fleet)
	// The runner list is paged: cursor gives the runner offset, and a page
	// over 64 KiB is cut short with next_cursor (MachineDetail.Cut).
	for _, r := range m.runners[out.RunnerStart:] {
		idle, ok := m.idle[[2]string{m.m.ID, r.RootHash}]
		if !ok { // it joined between two reads
			idle.Unknown = mcp.IdleNotProven
		}
		out.Runners = append(out.Runners, mcp.RunnerView{
			Name: mcp.Clean(r.Name), RootHash: r.RootHash, Managed: r.Managed, Listener: r.Listener, Busy: r.Busy,
			Failing: r.Failing, StoppedOnPurpose: r.StoppedOnPurpose(), Labels: cleanLabels(append(slices.Clone(r.Labels), r.GitHubLabels...)),
			GitHubStatus: mcp.Clean(r.GitHubStatus), Scope: mcp.Clean(r.Scope), GitHubScope: mcp.Clean(r.GitHubScope),
			LabelsUnknown: r.LabelsUnknown, ProvenLabels: cleanLabels(r.ProvenLabels), Idle: idle,
		})
	}
	for _, j := range jobs {
		row := jobRow(j.Job, now)
		row.ForkPR = j.ForkPR
		out.RecentJobs = append(out.RecentJobs, row)
	}
	return out, len(out.Series) + len(out.Runners) + len(out.RecentJobs), nil
}

// cleanLabels cleans, dedupes and caps a label list.
func cleanLabels(in []string) []string {
	var out []string
	for _, l := range in {
		if c := mcp.Clean(l); c != "" && !slices.Contains(out, c) && len(out) < mcpMaxLabels {
			out = append(out, c)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Jobs

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}/[A-Za-z0-9._-]{1,100}$`)

// jobURL is the GitHub job page, built from ids and a checked repo name only;
// never a URL taken from outside.
func jobURL(repo string, runID, jobID int64) string {
	// A repo the scrubber would change (an address, a token shape) gets no
	// URL: the URL must never carry what the repo field masks.
	if !repoNameRE.MatchString(repo) || mcp.Clean(repo) != repo || runID <= 0 || jobID <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/actions/runs/%s/job/%s", repo, strconv.FormatInt(runID, 10), strconv.FormatInt(jobID, 10))
}

// jobRow is one job for the MCP tools. queue_s is the queue time
// (started_at − WaitsSince) once a runner started the job, or completed_at −
// WaitsSince when it was cancelled before one did; while it still
// waits, the wait up to now, unlike every wait the dashboard shows: programs
// outside act on it, and would act late by the age of the read. An unconfirmed
// job may have started since, so its wait ends at confirmed_at (SPEC.md §3.1
// "Queue read").
func jobRow(j api.Job, now time.Time) mcp.JobRow {
	out := mcp.JobRow{
		ID: j.ID, Repo: mcp.Clean(j.Repo), Workflow: mcp.Clean(j.Workflow), Name: mcp.Clean(j.Name),
		Branch: mcp.Clean(j.Branch), Status: mcp.Clean(j.Status), Conclusion: mcp.Clean(j.Conclusion),
		CreatedAt: mcp.Time(j.CreatedAt), StartedAt: mcp.TimePtr(j.StartedAt), CompletedAt: mcp.TimePtr(j.CompletedAt),
		QueueS: mcp.Seconds(j.QueueS), DurationS: mcp.Seconds(j.DurationS), RanOn: j.RanOn, Provider: mcp.Clean(j.Provider),
		RunnerName: mcp.Clean(j.RunnerName), URL: jobURL(j.Repo, j.RunID, j.ID),
		Unconfirmed: j.Unconfirmed, ConfirmedAt: mcp.TimePtr(j.ConfirmedAt), LastKnown: j.LastKnown, Copied: j.Copied,
		ProbablyFinishedAt: mcp.TimePtr(j.ProbablyFinishedAt),
	}
	if j.MachineID != "" {
		out.Machine = &mcp.MachineRef{ID: j.MachineID, Name: mcp.Clean(j.MachineName)}
	}
	if store.JobNotStarted(j.Status) && j.StartedAt == nil {
		until := &now
		if j.Unconfirmed { // it may have started since
			if until = j.ConfirmedAt; until != nil && until.IsZero() {
				until = nil // never read
			}
		}
		if until != nil {
			// A job created or let go while the read that brought it ran: it had not waited yet.
			wait := max(until.Sub(j.WaitsSince()), 0).Seconds()
			out.QueueS = mcp.Seconds(&wait)
		}
	}
	return out
}

// runnerMins follows the Overview card's rule (overview.js minutesSplit),
// in whole seconds and integer math: minutes × 60 rounds back to the whole
// seconds the durations were; shown minutes round half up, (s + 30) / 60, so
// 30 s is 1 min; total is the sum of the shown parts; mostly_outside is
// outside × 2 > total, never a float share; outside_pct and own_pct are
// exact, for display. own_no_agent is the part of outside on the operator's
// own runners; mostly_not_own, the card's warning, leaves it out.
func runnerMins(m api.RunnerMinutes) mcp.RunnerMins {
	fs, os := int64(math.Round(m.Fleet*60)), int64(math.Round(m.Outside*60))
	f, o := (fs+30)/60, (os+30)/60
	ns := int64(math.Round(m.OwnNoAgent * 60))
	out := mcp.RunnerMins{Fleet: f, Outside: o, OwnNoAgent: (ns + 30) / 60, Total: f + o}
	if t := fs + os; t > 0 {
		pct := float64(os) / float64(t) * 100
		out.OutsidePct = mcp.PctPtr(&pct)
		out.MostlyOutside = os*2 > t
		own := float64(fs+ns) / float64(t) * 100
		out.OwnPct = mcp.PctPtr(&own)
		out.MostlyNotOwn = (os-ns)*2 > t
	}
	return out
}

func wholePtr(v *float64) *int64 {
	if v == nil {
		return nil
	}
	return ptr(int64(*v))
}
