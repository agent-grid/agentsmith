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
	}
	if status.TokenSource, err = s.tokenSourceView(ctx); err != nil {
		return status, err
	}
	status.WatchedRepos = len(store.CanonicalJobRepos(settings.WatchedRepos))
	status.ConfirmPending = !s.Cfg.Demo && s.confirmPending()
	return status, nil
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseOverviewWindow(w, r, "24h")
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
	ctx, done := s.withSteps(r.Context(), "overview "+window)
	defer done()
	out, err := s.computeOverviewScoped(ctx, window, d, filter, repos...)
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
// Job-based fields (the job tiles, minutes, providers, recent jobs and the
// daily queue trend) cover the whole window. Sample-based ones
// (utilization, coverage and the timeseries) cover the sample window: the
// window itself up to 7 days, else the last 7 days, since machine samples
// are kept 7 days (SPEC.md §5.2). They are then exactly the 7-day answer,
// never padded with zeros or empty buckets for the older part.
func (s *Server) computeOverview(ctx context.Context, window string, d time.Duration, repos ...string) (api.Overview, error) {
	return s.computeOverviewScoped(ctx, window, d, runnerFilter{}, repos...)
}

// computeOverviewScoped is computeOverview under a runner filter: its
// runner numbers cover the runners in scope (overviewScope).
func (s *Server) computeOverviewScoped(ctx context.Context, window string, d time.Duration, filter runnerFilter, repos ...string) (api.Overview, error) {
	var out api.Overview
	now := s.requestNow(ctx)
	from := now.Add(-d)
	sampleWindow, sd := sampleSpan(window, d)
	sfrom := now.Add(-sd)
	samples, err := s.jobSamples(ctx, sfrom, now)
	if err != nil {
		return out, err
	}
	scope, err := s.overviewRunnerScope(ctx, now, repos, filter)
	if err != nil {
		return out, err
	}
	scoped := scope != nil && scope.info.Scoped
	if scoped {
		samples = scope.samples(samples)
	}
	step(ctx, "samples")
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: now, Repos: repos})
	if err != nil {
		return out, err
	}
	waits, err := s.Store.Waits(ctx, records, from, now, store.JobQuery{Repos: repos})
	if err != nil {
		return out, err
	}
	step(ctx, "jobs")
	recent, err := s.Store.QueryJobs(ctx, store.JobQuery{From: from, To: now, CompletedNewestFirst: true, Limit: 20, Repos: repos})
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
	bucket := bucketFor(sd)
	starts, err := s.Store.JobStarts(ctx, sfrom, now, bucket, repos...)
	if err != nil {
		return out, err
	}
	step(ctx, "job_starts")
	machinesSeen, err := s.Store.JobSampleMachines(ctx, sfrom, now)
	if err != nil {
		return out, err
	}
	if scoped {
		machinesSeen = scope.machineIDs(machinesSeen)
	}
	intervals, err := s.Store.DrainIntervals(ctx, sfrom, now)
	if err != nil {
		return out, err
	}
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
	step(ctx, "fleet_counts")

	out = api.Overview{JobsFrozenSince: status.JobsFrozenSince(), Window: window, SampleWindow: sampleWindow, Machines: machines, Runners: runners, GitHub: status,
		Recent: jobItems(recent), Running: jobItems(running), Live: live, QueueTrend: []api.QueueDay{}}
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
	// Drain intervals leave utilization, coverage and the runner series;
	// job minutes and the CPU series are kept whole (SPEC.md §6).
	drains := analytics.NewDrains(intervals, now)
	weights := analytics.WindowWeights(samples, drains, sfrom)
	totals := analytics.Totals(weights)
	totals.ExcludeDrains(machinesSeen, drains, now, sd)
	out.UtilizationPct, out.CoveragePct = totals.Utilization(), totals.Coverage(sd)
	step(ctx, "utilization")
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
	if d >= 14*24*time.Hour {
		// Starts by start time alone: a job created any time before the
		// window that starts in it counts.
		starts, err := s.Store.FleetStartsByDay(ctx, analytics.TrendOrigin(from), from, now, repos...)
		if err != nil {
			return out, err
		}
		out.QueueTrend = analytics.QueueTrend(waits, starts, from, now)
		step(ctx, "queue_trend")
	}
	out.Timeseries = overviewSeries(sfrom, sd, starts, weights)
	step(ctx, "timeseries")
	// Waiting jobs: live, and over time from queue samples (SPEC.md §6).
	wait, err := s.waitingPicture(ctx, now, repos...)
	if err != nil {
		return out, err
	}
	fleetRunners, listing, queued := wait.runners, wait.listing, wait.queued // before a runner filter narrows them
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
	usage, err := s.Store.JobUsageSince(ctx, from)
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
		if out.Burst, err = s.burstNow(ctx, fleetRunners, listing, queued, settings, status, now); err != nil {
			return out, err
		}
		step(ctx, "burst")
	}
	queue, err := s.Store.QueueSamples(ctx, sfrom.Add(-queueSampleSpanMax), now, repos...)
	if err != nil {
		return out, err
	}
	queueSeries(out.Timeseries, queue, bucket, queueSampleSpan(max(settings.PollIntervalS, status.PollIntervalS)), now)
	if scoped {
		// Queue samples record idle_cant_take for the whole fleet only:
		// under a runner scope it is unknown, never another group's runners.
		for i := range out.Timeseries {
			out.Timeseries[i].IdleCantTake = nil
		}
	}
	step(ctx, "queue_series")
	if status.Configured {
		// Jobs created before the series (up to 72 h, like live jobs) still
		// count for the buckets their run overlaps: only those that ran
		// outside the fleet into it (runningAfter keeps exactly those).
		var earlier, inSeries []store.JobRecord
		if sd == d {
			// The store narrows to a superset first.
			earlier, err = s.Store.QueryJobs(ctx, store.JobQuery{From: sfrom.Add(-72 * time.Hour), To: sfrom.Add(-time.Second), Repos: repos,
				OutsideRunningAfter: sfrom})
			if err != nil {
				return out, err
			}
			inSeries = records
		} else {
			// A longer window already holds them: the 7-day answer's jobs,
			// split on whole seconds exactly as the store's queries above
			// (created_at >= sfrom, and >= sfrom − 72 h, as Unix seconds), so
			// a clock with a fraction of a second gives the same buckets.
			lo, hi := sfrom.Add(-72*time.Hour).Unix(), sfrom.Unix()
			for _, j := range records {
				switch c := j.CreatedAt.Unix(); {
				case c >= hi:
					inSeries = append(inSeries, j)
				case c >= lo:
					earlier = append(earlier, j)
				}
			}
		}
		outsideBusy(out.Timeseries, append(runningAfter(earlier, sfrom), inSeries...), bucket, now)
		step(ctx, "outside_series")
	}
	return out, nil
}

// overviewFleetWide: what a project filter can't narrow (SPEC §7.1).
// exposed stays whole on purpose: a filter never hides a public-repo
// warning (SPEC §3.5), and setup is the fleet's Get started list.
// Waiting jobs follow the filter; the runners they are compared with, the
// reserved ones and the chart's can't-take band stay fleet-wide.
var overviewFleetWide = []string{"machines", "runners", "utilization_pct", "coverage_pct", "agents", "draining", "exposed", "setup",
	"timeseries.busy_runners", "timeseries.online_runners", "timeseries.cpu_pct", "timeseries.idle_cant_take",
	"waiting.idle_runners", "waiting.reserved_labels", "machine_alerts"}

func overviewSeries(from time.Time, d time.Duration, starts map[int]int, samples []analytics.WeightedSample) []api.OverviewPt {
	bucket := bucketFor(d)
	points := make([]api.OverviewPt, int(d/bucket))
	for i := range points {
		points[i].T = from.Add(time.Duration(i) * bucket)
	}
	index := func(t time.Time) int { return min(int(t.Sub(from)/bucket), len(points)-1) }
	for i, count := range starts {
		points[min(i, len(points)-1)].JobsStarted += count
	}
	type machinePoint struct{ Seconds, Online, Busy, CPU, CPUSeconds float64 }
	grouped := make([]map[string]machinePoint, len(points))
	for _, sample := range samples {
		i := index(sample.T)
		if grouped[i] == nil {
			grouped[i] = make(map[string]machinePoint)
		}
		current := grouped[i][sample.MachineID]
		// CPU is a host chart: drains do not clip it.
		current.CPU += sample.CPU * sample.HostSeconds
		current.CPUSeconds += sample.HostSeconds
		if sample.Online != nil && sample.Busy != nil {
			current.Seconds += sample.RunnerSeconds
			current.Online += float64(*sample.Online) * sample.RunnerSeconds
			current.Busy += float64(*sample.Busy) * sample.RunnerSeconds
		}
		grouped[i][sample.MachineID] = current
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
// fleet, from the jobs' start and completion times; a job still running
// counts until now.
func outsideBusy(points []api.OverviewPt, records []store.JobRecord, bucket time.Duration, now time.Time) {
	busy := make([]float64, len(points))
	for _, job := range records {
		if job.Provider == "" || job.Provider == api.ProviderFleet || job.StartedAt == nil {
			continue
		}
		start, end := job.StartedAt.Unix(), now.Unix()
		if job.CompletedAt != nil {
			end = job.CompletedAt.Unix()
		} else if job.Unconfirmed {
			// Running only as far as GitHub confirmed it.
			end = start
			if job.ConfirmedAt != nil {
				end = max(start, job.ConfirmedAt.Unix())
			}
		}
		for i, p := range points {
			lo, hi := max(start, p.T.Unix()), min(end, p.T.Add(bucket).Unix())
			if hi > lo {
				busy[i] += float64(hi - lo)
			}
		}
	}
	for i := range points {
		v := busy[i] / bucket.Seconds()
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
