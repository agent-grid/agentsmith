package analytics

import (
	"cmp"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Demand is Capacity.demand over [from, end] (SPEC.md §6 "Job demand"):
// fleet jobs a runner picked up, counted, with started_at in the window.
// A job cancelled while queued can carry started_at but has no ran_on, so
// it is left out. Running jobs count toward concurrency up to end, not
// toward duration. samples give the online runner-hours per day. Nil when
// no fleet job started in the window.
func Demand(jobs []store.JobRecord, samples []WeightedSample, from, end time.Time) *api.JobDemand {
	type run struct {
		start, stop time.Time
		duration    *float64
		repo, wf    string
	}
	var runs []run
	for _, j := range jobs {
		if !j.Counted() || j.RanOn != api.RanOnFleet || j.StartedAt == nil || j.StartedAt.Before(from) || j.StartedAt.After(end) {
			continue
		}
		// A running job is running at end too, so it stops just after.
		r := run{start: *j.StartedAt, stop: end.Add(time.Nanosecond), repo: j.Repo, wf: j.Workflow}
		if j.CompletedAt != nil {
			r.stop, r.duration = *j.CompletedAt, j.DurationS
		}
		runs = append(runs, r)
	}
	if len(runs) == 0 {
		return nil
	}
	out := &api.JobDemand{Jobs: len(runs), Workflows: []api.DemandWorkflow{}, Days: []api.DemandDay{}}

	// Jobs per full UTC hour, and per hour-of-week slot.
	first := from.UTC().Truncate(time.Hour)
	if first.Before(from) {
		first = first.Add(time.Hour)
	}
	perHour := make(map[time.Time]int)
	for _, r := range runs {
		perHour[r.start.UTC().Truncate(time.Hour)]++
	}
	var hourly []float64
	var slots [7][24]int
	for h := first; !h.Add(time.Hour).After(end); h = h.Add(time.Hour) {
		n := perHour[h]
		hourly = append(hourly, float64(n))
		d := (int(h.Weekday()) + 6) % 7
		slots[d][h.Hour()]++
		out.HourOfWeek[d][h.Hour()] += float64(n)
		if n > out.PerHour.Max {
			at := h
			out.PerHour.Max, out.PerHour.MaxAt = n, &at
		}
	}
	for d := range slots {
		for h, k := range slots[d] {
			if k > 0 {
				out.HourOfWeek[d][h] /= float64(k)
			}
		}
	}
	out.PerHour.P50, out.PerHour.P90 = Percentile(hourly, .5), Percentile(hourly, .9)

	// Jobs running at the start of each minute: a difference array over
	// minute indices, so it is linear in jobs plus minutes.
	start := from.Truncate(time.Minute)
	if start.Before(from) {
		start = start.Add(time.Minute)
	}
	minutes := int(end.Sub(start)/time.Minute) + 1
	if minutes > 0 {
		index := func(t time.Time) int { // first minute at or after t
			i := int((t.Sub(start) + time.Minute - 1) / time.Minute)
			return max(0, min(minutes, i))
		}
		diff := make([]int, minutes+1)
		for _, r := range runs {
			lo, hi := index(r.start), index(r.stop)
			if lo < hi {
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

	// Duration: completed jobs only.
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
	day := func(t time.Time) string { return t.UTC().Format(time.DateOnly) }
	days := make(map[string]*api.DemandDay)
	for d := from.UTC().Truncate(24 * time.Hour); !d.After(end); d = d.Add(24 * time.Hour) {
		days[day(d)] = &api.DemandDay{Date: day(d)}
	}
	for _, r := range runs {
		dd := days[day(r.start)]
		dd.Jobs++
		if r.duration == nil {
			continue
		}
		s := *r.duration
		durations = append(durations, s)
		dd.RunnerHours += s / 3600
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

	// Online runner-hours per day, from the window's clipped samples.
	for _, s := range samples {
		dd := days[day(s.T)]
		if dd == nil || s.Online == nil || s.Busy == nil {
			continue
		}
		v := float64(*s.Online) * s.RunnerSeconds / 3600
		if dd.SlotHours != nil {
			v += *dd.SlotHours
		}
		dd.SlotHours = &v
	}
	for _, dd := range days {
		out.Days = append(out.Days, *dd)
	}
	slices.SortFunc(out.Days, func(a, b api.DemandDay) int { return cmp.Compare(a.Date, b.Date) })
	return out
}
