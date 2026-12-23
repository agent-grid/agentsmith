package analytics

import (
	"cmp"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// demandRun is one fleet job as Demand reads it. stop is where it stops
// running, nil when it never counts as running (gone, or unconfirmed and
// never confirmed); started: it started inside the window.
type demandRun struct {
	start    time.Time
	stop     *time.Time
	duration *float64
	repo, wf string
	started  bool
}

// runStop is where a job stops running (SPEC.md §6 job demand): its
// completed_at; for a probably finished one, when its runner went idle; for
// another unconfirmed open job, confirmed_at, as far as GitHub
// confirmed it (SPEC.md §3.1); nil for a job GitHub no longer has
// (completed without completed_at) or one never confirmed; else, still
// running, just after end, so it is running at end.
func runStop(j store.JobRecord, end time.Time) *time.Time {
	switch {
	case j.CompletedAt != nil:
		return j.CompletedAt
	case j.Status == "completed":
		return nil
	case j.ProbablyFinishedAt != nil:
		return j.ProbablyFinishedAt
	case j.Unconfirmed:
		if j.ConfirmedAt == nil || !j.ConfirmedAt.After(*j.StartedAt) {
			return nil
		}
		return j.ConfirmedAt
	}
	t := end.Add(time.Nanosecond)
	return &t
}

// Demand is Capacity.demand over [from, end] (SPEC.md §6 "Job demand"):
// counted fleet jobs a runner picked up. A job cancelled while queued can
// carry started_at but has no ran_on, so it is left out. Jobs, per_hour,
// hour_of_week, duration, workflows and days read the jobs that started in
// the window; concurrency reads every job running in it, so jobs may hold
// ones created or started before from. samples give the online runner-hours
// per day. Nil when no fleet job started or ran in the window.
func Demand(jobs []store.JobRecord, samples []WeightedSample, from, end time.Time) *api.JobDemand {
	var runs []demandRun
	started := 0
	for _, j := range jobs {
		if !j.Counted() || j.RanOn != api.RanOnFleet || j.StartedAt == nil || j.StartedAt.After(end) {
			continue
		}
		r := demandRun{start: *j.StartedAt, stop: runStop(j, end), repo: j.Repo, wf: j.Workflow, started: !j.StartedAt.Before(from)}
		if j.CompletedAt != nil {
			r.duration = j.DurationS
		}
		if !r.started && (r.stop == nil || !r.stop.After(from)) {
			continue // ended before the window
		}
		if r.started {
			started++
		}
		runs = append(runs, r)
	}
	if len(runs) == 0 {
		return nil
	}
	out := &api.JobDemand{Jobs: started, Workflows: []api.DemandWorkflow{}, Days: []api.DemandDay{}}
	demandHours(out, runs, from, end)
	demandConcurrency(out, runs, from, end)
	demandDurations(out, runs, from, end)
	demandDays(out, runs, samples, from, end)
	return out
}

// demandHours fills per_hour and hour_of_week from the full UTC hours of
// the window; a partial first or last hour is left out.
func demandHours(out *api.JobDemand, runs []demandRun, from, end time.Time) {
	perHour := make(map[time.Time]int)
	for _, r := range runs {
		if r.started {
			perHour[r.start.UTC().Truncate(time.Hour)]++
		}
	}
	first := from.UTC().Truncate(time.Hour)
	if first.Before(from) {
		first = first.Add(time.Hour)
	}
	var hourly []float64
	var sums [7][24]float64
	var seen [7][24]int
	for h := first; !h.Add(time.Hour).After(end); h = h.Add(time.Hour) {
		n := perHour[h]
		hourly = append(hourly, float64(n))
		d := (int(h.Weekday()) + 6) % 7
		sums[d][h.Hour()] += float64(n)
		seen[d][h.Hour()]++
		if out.PerHour.Max == nil || n > *out.PerHour.Max {
			out.PerHour.Max = &n
			if n > 0 {
				at := h
				out.PerHour.MaxAt = &at
			}
		}
	}
	for d := range seen {
		for h, k := range seen[d] {
			if k > 0 {
				v := sums[d][h] / float64(k)
				out.HourOfWeek[d][h] = &v
			}
		}
	}
	out.PerHour.P50, out.PerHour.P90 = Percentile(hourly, .5), Percentile(hourly, .9)
}

// demandConcurrency counts the jobs running at the start of each minute of
// the window with a difference array, linear in jobs plus minutes.
func demandConcurrency(out *api.JobDemand, runs []demandRun, from, end time.Time) {
	out.Concurrency.MinutesAt = []int{}
	start := from.Truncate(time.Minute)
	if start.Before(from) {
		start = start.Add(time.Minute)
	}
	minutes := int(end.Sub(start)/time.Minute) + 1
	if minutes <= 0 {
		return
	}
	index := func(t time.Time) int { // first minute at or after t
		return max(0, min(minutes, int((t.Sub(start)+time.Minute-1)/time.Minute)))
	}
	diff := make([]int, minutes+1)
	for _, r := range runs {
		if r.stop == nil {
			continue
		}
		if lo, hi := index(r.start), index(*r.stop); lo < hi {
			diff[lo]++
			diff[hi]--
		}
	}
	levels := make([]float64, minutes)
	hist := make([]int, api.DemandConcurrencyCap+1)
	n := 0
	for i := range levels {
		n += diff[i]
		levels[i] = float64(n)
		out.Concurrency.Max = max(out.Concurrency.Max, n)
		hist[min(n, api.DemandConcurrencyCap)]++
	}
	out.Concurrency.MinutesAt = hist[:min(out.Concurrency.Max, api.DemandConcurrencyCap)+1]
	slices.Sort(levels)
	out.Concurrency.P50 = SortedPercentile(levels, .5)
	out.Concurrency.P90 = SortedPercentile(levels, .9)
	out.Concurrency.P99 = SortedPercentile(levels, .99)
}

// demandDurations fills duration and workflows from the completed jobs
// that started in the window.
func demandDurations(out *api.JobDemand, runs []demandRun, from, end time.Time) {
	type group struct {
		repo, wf string
		values   []float64
		seconds  float64
	}
	groups := make(map[[2]string]*group)
	var durations []float64
	out.Duration.Buckets = make([]api.DurationBucket, len(api.DemandDurationEdges)+1)
	for i := range api.DemandDurationEdges {
		out.Duration.Buckets[i].LeS = &api.DemandDurationEdges[i]
	}
	for _, r := range runs {
		if !r.started || r.duration == nil {
			continue
		}
		s := *r.duration
		durations = append(durations, s)
		b := len(api.DemandDurationEdges)
		for i, edge := range api.DemandDurationEdges {
			if s <= edge {
				b = i
				break
			}
		}
		out.Duration.Buckets[b].Jobs++
		out.Duration.Buckets[b].RunnerS += s
		key := [2]string{r.repo, r.wf}
		if groups[key] == nil {
			groups[key] = &group{repo: r.repo, wf: r.wf}
		}
		groups[key].values = append(groups[key].values, s)
		groups[key].seconds += s
	}
	slices.Sort(durations)
	out.Duration.P50S = SortedPercentile(durations, .5)
	out.Duration.P90S = SortedPercentile(durations, .9)
	out.Duration.P99S = SortedPercentile(durations, .99)

	spanDays := max(end.Sub(from).Hours()/24, 1.0/24)
	ranked := make([]*group, 0, len(groups))
	for _, g := range groups {
		ranked = append(ranked, g)
	}
	slices.SortFunc(ranked, func(a, b *group) int {
		return cmp.Or(cmp.Compare(b.seconds, a.seconds), cmp.Compare(a.repo, b.repo), cmp.Compare(a.wf, b.wf))
	})
	for _, g := range ranked[:min(len(ranked), 8)] {
		out.Workflows = append(out.Workflows, api.DemandWorkflow{Repo: g.repo, Workflow: g.wf, Jobs: len(g.values),
			RunnerHoursPerDay: g.seconds / 3600 / spanDays,
			P50S:              Percentile(g.values, .5), P90S: Percentile(g.values, .9), P99S: Percentile(g.values, .99)})
	}
}

// eachDay calls fn with each UTC-day piece of [lo, hi): the piece's start
// and its length in seconds.
func eachDay(lo, hi time.Time, fn func(at time.Time, seconds float64)) {
	for lo.Before(hi) {
		cut := lo.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		if cut.After(hi) {
			cut = hi
		}
		fn(lo, cut.Sub(lo).Seconds())
		lo = cut
	}
}

// demandDays fills days for each UTC date that overlaps the window: jobs
// started on it; runner_hours, the time fleet jobs ran on it inside the
// window, by the running rule (so running jobs and jobs that started
// before the window count, as in concurrency); and the online runner-hours
// of the window's clipped samples. A sample covers the RunnerSeconds before
// its time, split at midnight; one with no span (drained throughout, or
// the window's first) covers nothing, so a date only such samples touch has
// null slot_hours.
func demandDays(out *api.JobDemand, runs []demandRun, samples []WeightedSample, from, end time.Time) {
	const day = 24 * time.Hour
	key := func(t time.Time) string { return t.UTC().Format(time.DateOnly) }
	days := make(map[string]*api.DemandDay)
	for d := from.UTC().Truncate(day); d.Before(end); d = d.Add(day) {
		days[key(d)] = &api.DemandDay{Date: key(d), Partial: d.Before(from) || d.Add(day).After(end)}
	}
	for _, r := range runs {
		if dd := days[key(r.start)]; r.started && dd != nil {
			dd.Jobs++
		}
		if r.stop == nil {
			continue
		}
		lo, hi := r.start, *r.stop
		if lo.Before(from) {
			lo = from
		}
		if hi.After(end) {
			hi = end
		}
		eachDay(lo, hi, func(at time.Time, seconds float64) {
			if dd := days[key(at)]; dd != nil {
				dd.RunnerHours += seconds / 3600
			}
		})
	}
	for _, s := range samples {
		if s.Online == nil || s.Busy == nil {
			continue
		}
		hi := s.T.UTC()
		eachDay(hi.Add(-time.Duration(s.RunnerSeconds*float64(time.Second))), hi, func(at time.Time, seconds float64) {
			if dd := days[key(at)]; dd != nil {
				v := float64(*s.Online) * seconds / 3600
				if dd.SlotHours != nil {
					v += *dd.SlotHours
				}
				dd.SlotHours = &v
			}
		})
	}
	for _, dd := range days {
		out.Days = append(out.Days, *dd)
	}
	slices.SortFunc(out.Days, func(a, b api.DemandDay) int { return cmp.Compare(a.Date, b.Date) })
}
