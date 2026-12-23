package analytics

import (
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// QueueTrend is Overview.queue_trend (SPEC.md §5.2): one entry per UTC day
// from from's day to now's, oldest first. Two populations, each keyed by
// its own time:
//   - N and the percentiles: the fleet jobs created that day, by the
//     Overview queue tile's rules (Population.Add: skipped jobs and re-run copies left out, a
//     queue time once a job has started, or was cancelled before a
//     runner took it: JobRecord.FleetWait); records are the window's
//     jobs, created in [from, now]. A day with none has null percentiles, a
//     gap, never 0.
//   - JobsStarted: the fleet jobs (not skipped, not re-run copies) that started that day inside
//     [from, now], whenever created, from starts (Store.FleetStartsByDay
//     with origin TrendOrigin(from)). Both are fleet jobs, like the chart.
func QueueTrend(records []store.JobRecord, starts map[int]int, from, now time.Time) []api.QueueDay {
	from, now = from.UTC(), now.UTC()
	first := dayStart(from)
	n := int(dayStart(now).Sub(first)/(24*time.Hour)) + 1
	if n <= 0 {
		return []api.QueueDay{}
	}
	queues := make([][]float64, n)
	at := func(t time.Time) int {
		i := int(t.UTC().Sub(first) / (24 * time.Hour))
		if i < 0 || i >= n {
			return -1
		}
		return i
	}
	for _, j := range records {
		if !j.Counted() {
			continue
		}
		if !j.FleetWait() || j.QueueS == nil {
			continue
		}
		if i := at(j.CreatedAt); i >= 0 {
			queues[i] = append(queues[i], *j.QueueS)
		}
	}
	out := make([]api.QueueDay, n)
	for i := range out {
		day := first.Add(time.Duration(i) * 24 * time.Hour)
		q := queues[i]
		over, overPct := Over5m(q)
		out[i] = api.QueueDay{
			Day: day.Format(time.DateOnly), JobsStarted: starts[i], N: len(q),
			P50S: Percentile(q, .50), P95S: Percentile(q, .95), P99S: Percentile(q, .99), Over5m: over, Over5mPct: overPct,
			Partial: (i == 0 && day.Before(from)) || i == n-1,
		}
	}
	return out
}

// TrendOrigin is the start of the trend's first day: Store.FleetStartsByDay's
// origin.
func TrendOrigin(from time.Time) time.Time { return dayStart(from.UTC()) }

func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
