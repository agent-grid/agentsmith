package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provider"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	_, d, ok := parseWindow(w, r, "30d")
	if !ok {
		return
	}
	params := r.URL.Query()
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	q := store.JobQuery{
		From: s.Now().UTC().Add(-d), Repos: repos,
		Workflow: params.Get("workflow"), Name: params.Get("name"),
		Machine: params.Get("machine"), RanOn: params.Get("ran_on"), Status: params.Get("status"),
		Conclusion: params.Get("conclusion"), Branch: params.Get("branch"), Provider: params.Get("provider"),
		// The list shows re-run copies, marked copied; no statistic counts
		// them (SPEC.md §6 "Re-run copies").
		IncludeCopies: true,
		LetGo:         true,
	}
	// The Overview's Running and likely done: its counts' own rules.
	if q.Status == api.JobsRunning || q.Status == api.JobsLikelyDone {
		q.Status, q.Open = "in_progress", q.Status
		// And their window: the open jobs those numbers count, when that is
		// shorter than the one asked for. A list and its number then agree.
		status, err := s.githubStatus(r.Context())
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if from := openJobsFrom(s.Now().UTC(), status); from.After(q.From) {
			q.From = from
		}
	}
	limit := 50
	if raw := params.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			badRequest(w, "limit must be a positive integer")
			return
		}
		limit = min(n, 200)
	}
	if raw := params.Get("cursor"); raw != "" {
		b, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(b) != 16 {
			badRequest(w, "invalid job cursor")
			return
		}
		q.CursorTime = store.Time(int64(binary.BigEndian.Uint64(b)))
		q.CursorID = int64(binary.BigEndian.Uint64(b[8:]))
		if q.CursorID <= 0 {
			badRequest(w, "invalid job cursor")
			return
		}
	}
	q.Limit = limit + 1
	records, err := s.Store.QueryJobs(r.Context(), q)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	items, err := s.withUsage(r.Context(), jobItems(records[:min(limit, len(records))]))
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	status, err := s.githubStatus(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	out := api.JobList{JobsFrozenSince: status.JobsFrozenSince(), List: api.List[api.Job]{Items: items}, GitHub: status}
	if len(records) > limit {
		last := records[limit-1]
		var b [16]byte
		binary.BigEndian.PutUint64(b[:], uint64(last.CreatedAt.Unix()))
		binary.BigEndian.PutUint64(b[8:], uint64(last.ID))
		out.NextCursor = base64.RawURLEncoding.EncodeToString(b[:])
	}
	writeJSON(w, http.StatusOK, out)
}

// pathJob is the stored job {id} names, also a skipped one. Without one it has
// answered 404.
func (s *Server) pathJob(w http.ResponseWriter, r *http.Request) (store.JobRecord, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		notFound(w)
		return store.JobRecord{}, false
	}
	jobs, err := s.Store.QueryJobs(r.Context(), store.JobQuery{ID: id, Limit: 1, IncludeCopies: true, IncludeSkipped: true})
	if err != nil {
		s.internalError(w, r, err)
		return store.JobRecord{}, false
	}
	if len(jobs) == 0 {
		notFound(w)
		return store.JobRecord{}, false
	}
	return jobs[0], true
}

// jobDetail: GET /api/ui/jobs/{id}. It reads the database only, never GitHub.
func (s *Server) jobDetail(w http.ResponseWriter, r *http.Request) {
	job, ok := s.pathJob(w, r)
	if !ok {
		return
	}
	items, err := s.withUsage(r.Context(), []api.Job{job.Job})
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	actor, err := s.Store.RunActor(r.Context(), job.RunID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	status, err := s.githubStatus(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.JobDetail{JobsFrozenSince: status.JobsFrozenSince(), Job: items[0], StartedBy: actor, Fork: job.ForkPR, GitHub: status})
}

// githubUsable is store.Store.GitHubUsable. The demo has no credential; its
// simulated jobs are kept current. A credential that can't be read is not
// usable: the poller can't use it either, and the fleet pages go on without.
func (s *Server) githubUsable(ctx context.Context) bool {
	if s.Cfg.Demo {
		return true
	}
	cred, err := s.pollingCredential(ctx)
	return err == nil && cred.usable()
}

// githubStatus is the GitHub status the dashboard shows beside open jobs.
func (s *Server) githubStatus(ctx context.Context) (api.GitHubStatus, error) {
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return status, err
	}
	// Configured: a usable credential (a poll token or an app connection),
	// never a half-finished connect.
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return status, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return status, err
	}
	status.Configured = cred.usable()
	status.Source = "" // now, not that of the last cycle
	if status.Configured {
		status.Source = cred.Source
		var b githubBudget // one row, so no lock: a page never waits for a request being counted
		if _, err = s.Store.GetState(ctx, cred.BudgetKey, &b); err != nil {
			return status, err
		}
		limit, err := s.hourlyLimit(ctx, cred)
		if err != nil {
			return status, err
		}
		status.RequestsUsed = b.requestsUsed(s.Now().UTC(), cred, limit)
	}
	if status.TokenSource, err = s.tokenSourceView(ctx); err != nil {
		return status, err
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	status.WatchedRepos = len(watched)
	if status.ChecksRefused, status.ChecksUnread, err = s.checksRefused(ctx, cred.BudgetKey, watched); err != nil {
		return status, err
	}
	status.ConfirmPending = !s.Cfg.Demo && s.confirmPending()
	return status, nil
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := s.withRequestNow(r.Context())
	window, ok := parseOverviewWindow(w, r, s.requestNow(ctx))
	if !ok {
		return
	}
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	filter, ok := parseRunnerFilter(w, r)
	if !ok {
		return
	}
	ctx, done := s.withSteps(ctx, "overview "+window.name)
	defer done()
	out, err := s.computeOverviewScoped(ctx, window, filter, repos...)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// computeOverview is GET /api/ui/overview for one window, up to 90 days.
// The MCP fleet_summary tool uses it too, so its numbers are the
// dashboard's.
//
// Jobs and charts cover the whole window. Utilization and coverage use
// only the retained raw samples (at most seven days).
func (s *Server) computeOverview(ctx context.Context, window string, d time.Duration, repos ...string) (api.Overview, error) {
	ctx = s.withRequestNow(ctx)
	return s.computeOverviewScoped(ctx, presetOverviewWindow(window, d, s.requestNow(ctx)), runnerFilter{}, repos...)
}

// computeOverviewScoped is computeOverview under a runner filter: its
// runner numbers cover the runners in scope (overviewScope).
func (s *Server) computeOverviewScoped(ctx context.Context, window overviewWindow, filter runnerFilter, repos ...string) (api.Overview, error) {
	var out api.Overview
	now := s.requestNow(ctx)
	from, last := window.from, window.last
	scope, err := s.overviewRunnerScope(ctx, now, repos, filter)
	if err != nil {
		return out, err
	}
	scoped := scope != nil && scope.info.Scoped
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: last, Repos: repos})
	if err != nil {
		return out, err
	}
	waits, err := s.Store.Waits(ctx, records, from, last, store.JobQuery{Repos: repos})
	if err != nil {
		return out, err
	}
	step(ctx, "jobs")
	recent, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: last, CompletedNewestFirst: true, Limit: 20, Repos: repos})
	if err != nil {
		return out, err
	}
	step(ctx, "recent_jobs")
	status, err := s.githubStatus(ctx)
	if err != nil {
		return out, err
	}
	running, err := s.Store.QueryJobs(ctx, store.JobQuery{From: openJobsFrom(now, status), To: now, ActiveOnly: true, Limit: 200, Repos: repos})
	if err != nil {
		return out, err
	}
	live, err := s.Store.OpenJobTotals(ctx, openJobsFrom(now, status), now, repos...)
	if err != nil {
		return out, err
	}
	step(ctx, "live_jobs")
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	step(ctx, "settings")
	machines, runners, err := s.Store.JobFleetCounts(ctx, now)
	if err != nil {
		return out, err
	}
	if scoped {
		stopped, err := s.Store.StoppedMachines(ctx)
		if err != nil {
			return out, err
		}
		machines, runners = scope.counts(stopped)
	}
	liveRunners, err := s.liveRunners(ctx, now, repos, scope)
	if err != nil {
		return out, err
	}
	step(ctx, "fleet_counts")

	out = api.Overview{JobsFrozenSince: status.JobsFrozenSince(), Window: window.name, SampleWindow: window.sampleWindow, Range: window.custom,
		ChartEnd: window.to, ChartStepS: int(window.bucket / time.Second),
		Machines: machines, Runners: runners, GitHub: status,
		Recent: jobItems(recent), Running: jobItems(running), Live: live, LiveRunners: liveRunners, QueueTrend: []api.QueueDay{}}
	if len(repos) > 0 {
		out.Repos, out.FleetWide = repos, overviewFleetWide
		if scoped {
			out.FleetWide = slices.DeleteFunc(slices.Clone(overviewFleetWide), func(f string) bool { return slices.Contains(overviewRunnerScoped, f) })
		}
	}
	if scope != nil {
		out.RunnerScope = scope.info
	}
	// Where job history starts: the windows offered (90d once it reaches
	// back 60 days, decided fleet-wide) and the "job history starts" note
	// (for the filtered repos under a project filter).
	oldest, err := s.Store.OldestJob(ctx)
	if err != nil {
		return out, err
	}
	out.Windows, out.HistoryStart = offeredWindows(oldest, now), oldest
	if len(repos) > 0 {
		if out.HistoryStart, err = s.Store.OldestJob(ctx, repos...); err != nil {
			return out, err
		}
	}
	step(ctx, "history")
	machineRows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return out, err
	}
	out.Agents = s.agentCounts(machineRows)
	step(ctx, "agents")
	out.Draining, err = s.drainSummaries(ctx, now)
	if err != nil {
		return out, err
	}
	step(ctx, "drains")
	if out.Exposed, err = s.repoExposures(ctx); err != nil {
		return out, err
	}
	step(ctx, "exposure")
	if out.Setup, err = s.setupState(ctx, status.Configured); err != nil {
		return out, err
	}
	step(ctx, "setup")
	if out.ScalerAlerts, err = s.scalerAlerts(ctx, now); err != nil {
		return out, err
	}
	if out.MachineAlerts, _, err = s.machineAlerts(ctx, now); err != nil {
		return out, err
	}
	step(ctx, "machine_alerts")
	var fleet analytics.Population
	out.Providers, out.RunnerMinutes = providerUsage(records)
	step(ctx, "provider_rows")
	for _, job := range records {
		switch job.RanOn {
		case api.RanOnFleet:
			fleet.Add(job.Job)
		case api.RanOnHosted:
			out.HostedMinutes += jobMinutes(job)
		case api.RanOnOther, api.RanOnOwnNoAgent:
			out.OtherMinutes += jobMinutes(job)
		}
	}
	fleet.AddWaits(waits)
	out.Jobs = fleet.Summary()
	step(ctx, "job_stats")
	if err := s.overviewQueueTimes(ctx, &out, window, waits); err != nil {
		return out, err
	}
	step(ctx, "queue_trend")
	// Waiting jobs: live, and over time from queue samples (SPEC.md §6).
	wait, err := s.waitingPicture(ctx, now, repos...)
	if err != nil {
		return out, err
	}
	serving, listing, queued := wait.serving, wait.listing, wait.queued // before a runner filter narrows them
	if scoped {
		if wait, err = wait.scoped(scope); err != nil {
			return out, err
		}
	}
	out.Waiting, out.Live.LongestWaitS = wait.now, longestWait(wait.jobs, wait.queueAt)
	if !scoped {
		out.Runners.Reserved = wait.reserved
	}
	step(ctx, "waiting")
	var usage map[int64]api.JobUsageStats
	if window.custom != nil {
		// An old link must not read every usage record since its start.
		var ids []int64
		for _, j := range records {
			if j.RanOn == api.RanOnFleet {
				ids = append(ids, j.ID)
			}
		}
		usage, err = s.Store.JobUsage(ctx, ids)
	} else {
		usage, err = s.Store.JobUsageSince(ctx, from)
	}
	if err != nil {
		return out, err
	}
	for i, j := range out.Recent {
		if u, ok := usage[j.ID]; ok {
			out.Recent[i].Usage = &u
		}
	}
	setCapability(&out, wait, records, usage)
	step(ctx, "capability")
	if out.MachineTiming, err = s.machineTimingSummary(ctx, from, last, now); err != nil {
		return out, err
	}
	if out.MachineTiming != nil && len(repos) > 0 {
		out.FleetWide = append(slices.Clone(out.FleetWide), "machine_timing")
	}
	// Burst is decided for the whole fleet: a project or runner filter
	// narrows the view, never the decision.
	if settings.Burst.Mode != api.BurstOff {
		if len(repos) > 0 {
			fleet, err := s.queue(ctx, now, status)
			if err != nil {
				return out, err
			}
			queued = fleet.Ready
			out.FleetWide = append(slices.Clone(out.FleetWide), "burst")
		}
		if out.Burst, err = s.burstNow(ctx, serving, listing, queued, settings, status, now); err != nil {
			return out, err
		}
		step(ctx, "burst")
	}
	poll := max(settings.PollIntervalS, status.PollIntervalS)
	err = s.overviewChart(ctx, &out, window, scope, records, waits, queueSampleSpan(poll))
	return out, err
}

// overviewSamples uses only the retained part of the selection.
func (s *Server) overviewSamples(ctx context.Context, out *api.Overview, window overviewWindow, scope *overviewScope) ([]analytics.WeightedSample, error) {
	sfrom, to := window.sampleFrom, window.to
	if !sfrom.Before(to) {
		return nil, nil
	}
	sd := to.Sub(sfrom)
	samples, err := s.jobSamples(ctx, sfrom, window.last)
	if err != nil {
		return nil, err
	}
	machinesSeen, err := s.Store.JobSampleMachines(ctx, sfrom, window.last)
	if err != nil {
		return nil, err
	}
	scoped := scope != nil && scope.info.Scoped
	if scoped {
		samples = scope.samples(samples)
		machinesSeen = scope.machineIDs(machinesSeen)
	}
	step(ctx, "samples")
	intervals, err := s.Store.DrainIntervals(ctx, sfrom, to)
	if err != nil {
		return nil, err
	}
	// Drain intervals leave utilization, coverage and the runner series.
	// Job minutes and the CPU series are kept whole (SPEC.md §6).
	drains := analytics.NewDrains(intervals, to)
	weights := analytics.WindowWeights(samples, drains, sfrom)
	totals := analytics.Totals(weights)
	totals.ExcludeDrains(machinesSeen, drains, to, sd)
	out.UtilizationPct, out.CoveragePct = totals.Utilization(), totals.Coverage(sd)
	step(ctx, "utilization")
	return weights, nil
}

func (s *Server) overviewChart(ctx context.Context, out *api.Overview, w overviewWindow, scope *overviewScope, records []store.JobRecord, waits []store.Wait, span time.Duration) error {
	weights, err := s.overviewSamples(ctx, out, w, scope)
	if err != nil {
		return err
	}
	scoped := scope != nil && scope.info.Scoped
	var hours []store.RunnerHour
	var peaks []store.QueueSample
	if !w.archiveTo.IsZero() {
		hours, peaks, err = s.Store.OverviewHours(ctx, w.from, w.archiveTo, s.requestNow(ctx), out.Repos...)
		if err != nil {
			return err
		}
		if scoped {
			hours = scope.runnerHours(hours)
		}
	}
	origin := w.origin(w.bucket)
	starts, err := s.Store.OverviewJobStarts(ctx, origin, w.from, w.last, w.bucket, w.custom != nil, out.Repos...)
	if err != nil {
		return err
	}
	step(ctx, "job_starts")
	out.Timeseries = overviewSeries(origin, w.to.Sub(origin), w.bucket, starts, weights, hours...)
	step(ctx, "timeseries")
	for _, q := range peaks {
		// A peak belongs only to the bucket containing its whole hour.
		queuePeak(&out.Timeseries[q.T.Sub(origin)/w.bucket], q)
	}
	if w.sampleFrom.Before(w.to) {
		queue, err := s.Store.QueueSamples(ctx, w.queueFrom, w.last, out.Repos...)
		if err != nil {
			return err
		}
		queueSeries(out.Timeseries, queue, w.bucket, span, w.to)
	}
	out.Timeseries[0].T = w.from
	if scoped {
		// Queue samples record idle_cant_take for the whole fleet only:
		// under a runner scope it is unknown, never another group's runners.
		for i := range out.Timeseries {
			out.Timeseries[i].IdleCantTake = nil
		}
	}
	step(ctx, "queue_series")
	if err := s.rebuildOverview(ctx, out, w, scoped, records, waits); err != nil {
		return err
	}
	step(ctx, "rebuilt_series")
	if out.GitHub.Configured && out.HistoryStart != nil && out.HistoryStart.Before(w.to) {
		// The lookback and records are disjoint, even on expired links.
		earlier, err := s.Store.QueryJobs(ctx, store.JobQuery{From: w.from.Add(-72 * time.Hour), To: w.from.Add(-time.Second),
			Repos: out.Repos, OutsideRunningAfter: w.from})
		if err != nil {
			return err
		}
		points := out.Timeseries
		for len(points) > 1 && !points[1].T.After(*out.HistoryStart) {
			points = points[1:]
		}
		outsideBusy(points, append(records, runningAfter(earlier, w.from)...), w.bucket, w.to)
		step(ctx, "outside_series")
	}
	return nil
}

// overviewFleetWide: what a project filter can't narrow (SPEC §7.1).
// exposed stays whole on purpose: a filter never hides a public-repo
// warning (SPEC §3.5), and setup is the fleet's Get started list.
// Waiting jobs follow the filter; the runners they are compared with, the
// reserved ones and the chart's can't-take band stay fleet-wide.
var overviewFleetWide = []string{"machines", "runners", "utilization_pct", "coverage_pct", "agents", "draining", "exposed", "setup",
	"timeseries.busy_runners", "timeseries.online_runners", "timeseries.cpu_pct", "timeseries.idle_cant_take",
	"timeseries.from_jobs.busy_runners", "waiting.idle_runners", "waiting.reserved_labels", "machine_alerts"}

func overviewSeries(from time.Time, d, bucket time.Duration, starts map[int]int, samples []analytics.WeightedSample, hours ...store.RunnerHour) []api.OverviewPt {
	points := make([]api.OverviewPt, (d+bucket-1)/bucket)
	for i := range points {
		points[i].T = from.Add(time.Duration(i) * bucket)
	}
	for i, count := range starts {
		points[min(i, len(points)-1)].JobsStarted += count
	}
	type machinePoint struct{ Seconds, Online, Busy, CPU, CPUSeconds float64 }
	grouped := make([]map[string]*machinePoint, len(points))
	at := func(t time.Time, id string) *machinePoint {
		i := min(int(t.Sub(from)/bucket), len(points)-1)
		if grouped[i] == nil {
			grouped[i] = make(map[string]*machinePoint)
		}
		p := grouped[i][id]
		if p == nil {
			p = &machinePoint{}
			grouped[i][id] = p
		}
		return p
	}
	// A wide bucket can contain both old hours and raw readings.
	// Combine eligible seconds before taking each machine's average.
	for _, h := range hours {
		current := at(h.Hour, h.MachineID)
		current.Seconds += float64(h.Seconds)
		current.Online += float64(h.Online) * float64(h.Seconds)
		current.Busy += float64(h.Busy) * float64(h.Seconds)
	}
	for _, sample := range samples {
		current := at(sample.T, sample.MachineID)
		// CPU is a host chart: drains do not clip it.
		current.CPU += sample.CPU * sample.HostSeconds
		current.CPUSeconds += sample.HostSeconds
		if sample.Online != nil && sample.Busy != nil {
			current.Seconds += sample.RunnerSeconds
			current.Online += float64(*sample.Online) * sample.RunnerSeconds
			current.Busy += float64(*sample.Busy) * sample.RunnerSeconds
		}
	}
	for i, machines := range grouped {
		var cpu, online, busy float64
		var counted, sampled int
		for _, values := range machines {
			if values.CPUSeconds > 0 {
				cpu += values.CPU / values.CPUSeconds
				counted++
			}
			if values.Seconds > 0 {
				online += values.Online / values.Seconds
				busy += values.Busy / values.Seconds
				sampled++
			}
		}
		if counted > 0 {
			value := cpu / float64(counted)
			points[i].CPUPct = &value
		}
		// A bucket without one eligible runner sample stays null: no data,
		// not an idle fleet (SPEC.md §5.2).
		if sampled > 0 {
			points[i].OnlineRunners, points[i].BusyRunners = &online, &busy
		}
	}
	return points
}

// machineJobHistory uses the same attributed jobs for the count and the recent list.
func (s *Server) machineJobHistory(ctx context.Context, machineID string, from, to time.Time) ([]api.Job, api.MachineJobStats, error) {
	window, err := s.Store.MachineJobHistory(ctx, machineID, from, to, 20)
	if err != nil {
		return nil, api.MachineJobStats{}, err
	}
	durations := window.Durations
	slices.Sort(durations)
	stats := api.MachineJobStats{
		Started: window.Started, Timed: len(durations),
		DurationMeanS: analytics.Mean(durations),
		DurationP50S:  analytics.SortedPercentile(durations, .50),
		DurationP95S:  analytics.SortedPercentile(durations, .95),
		DurationP99S:  analytics.SortedPercentile(durations, .99),
	}
	items, err := s.withUsage(ctx, jobItems(window.Recent))
	return items, stats, err
}

func jobItems(records []store.JobRecord) []api.Job {
	items := make([]api.Job, 0, len(records))
	for _, record := range records {
		items = append(items, record.Job)
	}
	return items
}

// outsideBusy sets each point's average count of jobs running outside the
// fleet, from job times clipped to the bucket and selection end.
func outsideBusy(points []api.OverviewPt, records []store.JobRecord, bucket time.Duration, to time.Time) {
	busy := make([]float64, len(points))
	until := func(i int) int64 {
		if i+1 < len(points) {
			return points[i+1].T.Unix()
		}
		return to.Unix()
	}
	for _, job := range records {
		if job.Provider == "" || job.Provider == api.ProviderFleet || job.StartedAt == nil {
			continue
		}
		start, end := job.StartedAt.Unix(), to.Unix()
		if job.CompletedAt != nil {
			end = job.CompletedAt.Unix()
		} else if job.Unconfirmed {
			// Running only as far as GitHub confirmed it.
			end = start
			if job.ConfirmedAt != nil {
				end = max(start, job.ConfirmedAt.Unix())
			}
		}
		end = min(end, to.Unix())
		// A clipped first bucket can put this estimate one bucket early.
		first := max(0, int((start-points[0].T.Unix())/int64(bucket/time.Second)))
		for i := first; i < len(points) && points[i].T.Unix() < end; i++ {
			lo, hi := max(start, points[i].T.Unix()), min(end, until(i))
			if hi > lo {
				busy[i] += float64(hi - lo)
			}
		}
	}
	for i := range points {
		v := busy[i] / float64(until(i)-points[i].T.Unix())
		points[i].OutsideBusyRunners = &v
	}
}

// runningAfter keeps the jobs outside the fleet still running at from.
func runningAfter(records []store.JobRecord, from time.Time) []store.JobRecord {
	var out []store.JobRecord
	for _, job := range records {
		if job.Provider == "" || job.Provider == api.ProviderFleet || job.StartedAt == nil {
			continue
		}
		end := job.CompletedAt
		if end == nil && job.Unconfirmed {
			end = job.ConfirmedAt // running only as far as GitHub confirmed it
			if end == nil {
				continue
			}
		}
		if end == nil || end.After(from) {
			out = append(out, job)
		}
	}
	return out
}

// providerRunnersShown caps ProviderUsage.Runners.
const providerRunnersShown = 5

// providerUsage totals jobs and minutes per provider outside the fleet, and
// splits all job minutes between the fleet and outside it, in one pass over
// the same durations, so fleet + outside is the total. Durations are summed
// as whole seconds and divided once, so a sum of many short jobs is exact
// (six 5 s jobs are 0.5 min, not 0.49999999999999994).
func providerUsage(records []store.JobRecord) ([]api.ProviderUsage, api.RunnerMinutes) {
	byID := map[string]*api.ProviderUsage{}
	provSecs := map[string]int64{}
	ownRunners := map[string]int{} // jobs per runner without an agent
	var fleetS, outsideS int64
	for _, job := range records {
		switch job.Provider {
		case "":
			continue // no runner picked it up
		case api.ProviderFleet:
			fleetS += jobSeconds(job)
			continue
		}
		outsideS += jobSeconds(job)
		u := byID[job.Provider]
		if u == nil {
			u = &api.ProviderUsage{Provider: job.Provider, Name: provider.Name(job.Provider)}
			byID[job.Provider] = u
		}
		u.Jobs++
		provSecs[job.Provider] += jobSeconds(job)
		if job.Provider == api.ProviderOwnNoAgent && job.RunnerName != "" {
			ownRunners[job.RunnerName]++
		}
	}
	if u := byID[api.ProviderOwnNoAgent]; u != nil {
		u.Runners = slices.SortedFunc(maps.Keys(ownRunners), func(a, b string) int {
			return cmp.Or(cmp.Compare(ownRunners[b], ownRunners[a]), cmp.Compare(a, b))
		})
		if n := len(u.Runners); n > providerRunnersShown {
			u.Runners, u.RunnersMore = u.Runners[:providerRunnersShown], n-providerRunnersShown
		}
	}
	out := make([]api.ProviderUsage, 0, len(byID))
	for id, u := range byID {
		u.Minutes = float64(provSecs[id]) / 60
		out = append(out, *u)
	}
	split := api.RunnerMinutes{Fleet: float64(fleetS) / 60, Outside: float64(outsideS) / 60,
		OwnNoAgent: float64(provSecs[api.ProviderOwnNoAgent]) / 60}
	slices.SortFunc(out, func(a, b api.ProviderUsage) int {
		return cmp.Or(cmp.Compare(provider.Order(a.Provider), provider.Order(b.Provider)), cmp.Compare(a.Name, b.Name))
	})
	split.Total = float64(fleetS+outsideS) / 60
	return out, split
}

// jobSeconds is a job's duration in whole seconds (GitHub's times are whole
// seconds); 0 without one.
func jobSeconds(job store.JobRecord) int64 {
	if job.DurationS == nil {
		return 0
	}
	return int64(math.Round(*job.DurationS))
}

func jobMinutes(job store.JobRecord) float64 {
	if job.DurationS == nil {
		return 0
	}
	return *job.DurationS / 60
}
