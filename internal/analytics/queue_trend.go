package analytics

import (
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// QueueTrend is Overview.queue_trend (SPEC.md §5.2): one entry per UTC day
// from from's day to now's, oldest first. Each day's N and percentiles come
// from the fleet jobs created that day, by the Overview queue tile's rules
// (Population.Add: skipped jobs left out, a queue time only once a job has
// started); a day with none has null percentiles, a gap, never 0.
// JobsStarted counts the jobs (any runner) that started that day inside
// [from, now]. records are the window's jobs, created in [from, now].
func QueueTrend(records []store.JobRecord, from, now time.Time) []api.QueueDay {
	from, now = from.UTC(), now.UTC()
	first := dayStart(from)
	n := int(dayStart(now).Sub(first)/(24*time.Hour)) + 1
	if n <= 0 {
		return []api.QueueDay{}
	}
	queues := make([][]float64, n)
	started := make([]int, n)
	at := func(t time.Time) int {
		i := int(t.UTC().Sub(first) / (24 * time.Hour))
		if i < 0 || i >= n {
			return -1
		}
		return i
	}
	for _, j := range records {
		if j.Conclusion == "skipped" {
			continue
		}
		if j.StartedAt != nil && !j.StartedAt.Before(from) && !j.StartedAt.After(now) {
			if i := at(*j.StartedAt); i >= 0 {
				started[i]++
			}
		}
		if j.RanOn != api.RanOnFleet || j.QueueS == nil {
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
		out[i] = api.QueueDay{
			Day: day.Format(time.DateOnly), JobsStarted: started[i], N: len(q),
			P50S: Percentile(q, .50), P95S: Percentile(q, .95), P99S: Percentile(q, .99),
			Partial: (i == 0 && day.Before(from)) || i == n-1,
		}
	}
	return out
}

func dayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
