package server

import (
	"context"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (s *Server) recentMachineTiming(ctx context.Context, id string, now time.Time) ([]api.MachineTiming, error) {
	return s.Store.MachineTimings(ctx, id, now.Add(-store.ScalerRetention), now, now)
}

func (s *Server) machineTimingSummary(ctx context.Context, from, last, now time.Time) (*api.MachineTimingSummary, error) {
	rows, err := s.Store.MachineTimings(ctx, "", from, last, now)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	stats := func(action string) api.TimingStats {
		var out api.TimingStats
		var times []float64
		for _, r := range rows {
			if r.Action != action {
				continue
			}
			out.Total++
			if r.Slow {
				out.Slow++
			}
			if r.Tries > 1 {
				out.Retried++
			}
			switch r.Outcome {
			case "failed":
				out.Failed++
			case "pending":
				out.Pending++
			case "measured":
				times = append(times, float64(*r.DurationS))
			default:
				out.Unknown++
			}
		}
		slices.Sort(times)
		out.Measured = len(times)
		out.P50S = analytics.SortedPercentile(times, .5)
		out.P95S = analytics.SortedPercentile(times, .95)
		return out
	}
	return &api.MachineTimingSummary{Starts: stats("start"), Stops: stats("stop")}, nil
}
