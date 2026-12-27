package server

import (
	"context"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func queueTimeStep(d time.Duration) time.Duration {
	switch {
	case d <= 30*time.Minute:
		return time.Minute
	case d <= time.Hour:
		return 5 * time.Minute
	case d <= 4*time.Hour:
		return 10 * time.Minute
	case d <= 24*time.Hour:
		return time.Hour
	case d <= 3*24*time.Hour:
		return 3 * time.Hour
	case d <= 14*24*time.Hour:
		return 6 * time.Hour
	case d <= 30*24*time.Hour:
		return 12 * time.Hour
	default:
		return 24 * time.Hour
	}
}

// Use exactly the tile's waits. Fleet starts have their own population
// and can include jobs created before the wait lookback.
func (s *Server) overviewQueueTimes(ctx context.Context, out *api.Overview, w overviewWindow, waits []store.Wait) error {
	d := w.to.Sub(w.from)
	step := queueTimeStep(d)
	origin := w.origin(step)
	starts, err := s.Store.FleetStarts(ctx, origin, w.from, w.last, step, out.Repos...)
	if err != nil {
		return err
	}
	n := int((w.to.Sub(origin) + step - 1) / step)
	queues := make([][]float64, n)
	for _, wait := range waits {
		// A preset includes the event at chart_end in its last bucket.
		i := min(int(wait.Ended.Sub(origin)/step), n-1)
		queues[i] = append(queues[i], wait.Seconds)
	}
	out.QueueTimes = make([]api.QueueTimePt, n)
	for i, q := range queues {
		p := &out.QueueTimes[i]
		p.T, p.N = origin.Add(time.Duration(i)*step), len(q)
		if p.N >= 3 {
			slices.Sort(q)
			p.P50S = analytics.SortedPercentile(q, .50)
		}
		if p.N >= 20 {
			p.P95S = analytics.SortedPercentile(q, .95)
		}
		if p.N >= 100 {
			p.P99S = analytics.SortedPercentile(q, .99)
		}
	}
	out.QueueTimes[0].T = w.from
	for i, count := range starts {
		out.QueueTimes[min(i, n-1)].JobsStarted += count
	}
	if d >= 14*24*time.Hour {
		// These steps divide a UTC day and are clock-aligned. Use the
		// unclipped index so a preset ending at midnight keeps that day.
		first := analytics.TrendOrigin(w.from)
		days := map[int]int{}
		for i, count := range starts {
			at := origin.Add(time.Duration(i) * step)
			days[int(at.Sub(first)/(24*time.Hour))] += count
		}
		out.QueueTrend = analytics.QueueTrend(waits, days, w.from, w.last)
		if w.custom != nil && w.to.Equal(w.to.Truncate(24*time.Hour)) {
			out.QueueTrend[len(out.QueueTrend)-1].Partial = false
		}
	}
	return nil
}
