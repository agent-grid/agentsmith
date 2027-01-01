package server

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// rebuildOverview fills from_jobs in the buckets that end before any kept
// measurement begins (SPEC.md §6 "Rebuilt from job records"). The measured
// fields stay null there: an estimate never passes as a reading, and a gap
// after recording began stays a gap.
func (s *Server) rebuildOverview(ctx context.Context, out *api.Overview, w overviewWindow, scoped bool, records []store.JobRecord, waits []store.Wait) error {
	if !out.GitHub.Configured {
		return nil
	}
	runnersFrom, queueFrom, err := s.Store.RecordedFrom(ctx, s.requestNow(ctx))
	if err != nil {
		return err
	}
	points := out.Timeseries
	// The runner lane stays fleet-wide under a project filter. Under a runner
	// filter it has none: past jobs can't be matched to today's membership.
	if runnersFrom != nil && !scoped {
		began := out.HistoryStart
		if len(out.Repos) > 0 {
			if began, err = s.Store.OldestJob(ctx); err != nil {
				return err
			}
		}
		if lo, hi := rebuiltBuckets(points, began, *runnersFrom, w.to); lo < hi {
			to := bucketEnd(points, hi-1, w.to)
			spans, err := s.Store.FleetJobSpans(ctx, points[lo].T, to)
			if err != nil {
				return err
			}
			for i, v := range averageSpans(points[lo:hi], spans, w.bucket, to) {
				fromJobs(&points[lo+i]).BusyRunners = &v
			}
		}
	}
	if queueFrom != nil {
		if lo, hi := rebuiltBuckets(points, out.HistoryStart, *queueFrom, w.to); lo < hi {
			// Presets end now, in whole seconds.
			if now := s.requestNow(ctx).Truncate(time.Second); w.to.Before(now) {
				// A wait that ended after the selection was open inside it.
				if waits, err = s.Store.Waits(ctx, records, w.from, now, store.JobQuery{Repos: out.Repos}); err != nil {
					return err
				}
			}
			rebuiltQueue(points[lo:hi], waits, w.bucket, bucketEnd(points, hi-1, w.to))
		}
	}
	return nil
}

func fromJobs(p *api.OverviewPt) *api.OverviewFromJobs {
	if p.FromJobs == nil {
		p.FromJobs = &api.OverviewFromJobs{}
	}
	return p.FromJobs
}

func bucketEnd(points []api.OverviewPt, i int, to time.Time) time.Time {
	if i+1 < len(points) {
		return points[i+1].T
	}
	return to
}

// rebuiltBuckets is the range of buckets that hold job history and end at or
// before recorded, when the kept measurements begin. Nil history: none.
func rebuiltBuckets(points []api.OverviewPt, history *time.Time, recorded, to time.Time) (lo, hi int) {
	if history == nil {
		return 0, 0
	}
	for hi < len(points) && !bucketEnd(points, hi, to).After(recorded) {
		hi++
	}
	for lo < hi && !bucketEnd(points, lo, to).After(*history) {
		lo++
	}
	return lo, hi
}

// averageSpans is the average number of spans open during each bucket.
func averageSpans(points []api.OverviewPt, spans []store.JobSpan, bucket time.Duration, to time.Time) []float64 {
	open := make([]float64, len(points))
	for _, span := range spans {
		start, end := span.Start.Unix(), min(span.End.Unix(), to.Unix())
		// A clipped first bucket can put this estimate one bucket early.
		first := max(0, int((start-points[0].T.Unix())/int64(bucket/time.Second)))
		for i := first; i < len(points) && points[i].T.Unix() < end; i++ {
			lo, hi := max(start, points[i].T.Unix()), min(end, bucketEnd(points, i, to).Unix())
			if hi > lo {
				open[i] += float64(hi - lo)
			}
		}
	}
	for i := range open {
		open[i] /= float64(bucketEnd(points, i, to).Unix() - points[i].T.Unix())
	}
	return open
}

// rebuiltQueue looks at the waits once a minute, as the queue reads do: a
// wait that began and ended between two looks is seen by neither.
func rebuiltQueue(points []api.OverviewPt, waits []store.Wait, bucket time.Duration, to time.Time) {
	step := int64(min(time.Minute, bucket) / time.Second)
	looks := make([]int, len(points)+1) // the first look of each bucket
	for i := range points {
		d := bucketEnd(points, i, to).Unix() - points[i].T.Unix()
		looks[i+1] = looks[i] + int((d+step-1)/step)
	}
	change := make([]int, looks[len(points)]+1)
	oldest := make([]int64, len(points))
	for _, w := range waits {
		end := w.Ended.Unix()
		start := end - int64(w.Seconds)
		first := max(0, int((start-points[0].T.Unix())/int64(bucket/time.Second)))
		for i := first; i < len(points) && points[i].T.Unix() < end; i++ {
			t := points[i].T.Unix()
			lo, hi := max(start, t), min(end, bucketEnd(points, i, to).Unix())
			if hi <= lo {
				continue
			}
			a, b := (lo-t+step-1)/step, (hi-t+step-1)/step // looks a to b-1
			if a >= b {
				continue
			}
			change[looks[i]+int(a)]++
			change[looks[i]+int(b)]--
			oldest[i] = max(oldest[i], t+(b-1)*step-start)
		}
	}
	waiting := 0
	for i := range points {
		most := 0
		for _, n := range change[looks[i]:looks[i+1]] {
			waiting += n
			most = max(most, waiting)
		}
		f := fromJobs(&points[i])
		f.WaitingJobs = &most
		if most > 0 {
			v := float64(oldest[i])
			f.WaitingOldestS = &v
		}
	}
}
