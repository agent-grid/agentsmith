package server

// Waiting jobs beside idle runners (SPEC.md §7 "Waiting jobs"): which jobs
// wait for a runner now, and why idle runners do not take them. Matching is
// internal/routing's, the same as the Routing view's. Read-side only.

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	// waitingHorizon matches the live jobs list: active jobs from 72 h.
	waitingHorizon = 72 * time.Hour
	// A queue sample stands for the time up to the next one, at most this
	// long (and at most twice the poll interval, if that is longer): a gap
	// beyond it is "No data".
	queueSampleSpanMin = 2 * time.Minute
	queueSampleSpanMax = 10 * time.Minute
)

// waitPicture is the live waiting picture with per-machine counts.
type waitPicture struct {
	now      api.WaitingNow
	oldest   *time.Time
	reserved int            // online runners with a reserved label
	machine  map[string]int // machine id → idle runners that can't take (reserved left out)
	machRes  map[string]int // machine id → online runners with a reserved label
	machLbl  map[string][]string
}

// waitingPicture reads the waiting jobs and the serving runners and
// classifies them (internal/routing). With a project filter (SPEC §7.1)
// only the repos' jobs wait, like the Live jobs list; every serving runner
// is still classified against them, and reserved runners stay fleet-wide.
func (s *Server) waitingPicture(ctx context.Context, now time.Time, repos ...string) (waitPicture, error) {
	out := waitPicture{machine: map[string]int{}, machRes: map[string]int{}, machLbl: map[string][]string{}}
	active, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-waitingHorizon), To: now, ActiveOnly: true, Repos: repos})
	if err != nil {
		return out, err
	}
	var jobs []routing.Job
	for _, j := range active {
		// The same set as the Overview's "Waiting for a runner": confirmed
		// by GitHub and not started.
		if j.Unconfirmed || j.Status == "in_progress" {
			continue
		}
		jobs = append(jobs, routing.Job{Repo: j.Repo, Labels: j.Labels, CreatedAt: j.CreatedAt})
		if out.oldest == nil || j.CreatedAt.Before(*out.oldest) {
			t := j.CreatedAt
			out.oldest = &t
		}
	}
	machines, _, err := s.loadFleet(ctx, nil)
	if err != nil {
		return out, err
	}
	var runners []routing.Runner
	for _, m := range machines {
		if !m.serving() {
			continue
		}
		for _, r := range m.runners {
			if r.listener {
				runners = append(runners, routing.Runner{MachineID: m.row.ID, Scope: r.scope, Labels: r.labels, Busy: r.busy})
			}
		}
	}
	w := routing.Classify(runners, jobs)
	out.reserved = w.Reserved
	fleetWaits := false
	for _, g := range w.Groups {
		out.now.Groups = append(out.now.Groups, api.WaitingGroup{Repo: g.Repo, Labels: nonNil(g.Labels), Jobs: g.Jobs,
			OldestCreatedAt: g.Oldest, Hosted: g.Hosted, Eligible: g.Eligible, EligibleBusy: g.EligibleBusy, Possible: g.Possible})
		fleetWaits = fleetWaits || (!g.Hosted && len(g.Labels) > 0)
	}
	if out.now.Groups == nil {
		out.now.Groups = []api.WaitingGroup{}
	}
	out.now.Jobs = w.Jobs()
	for i, r := range runners {
		if l := routing.ReservedLabel(r.Labels); l != "" {
			out.machRes[r.MachineID]++
			out.machLbl[r.MachineID] = addSorted(out.machLbl[r.MachineID], l)
			out.now.ReservedLabels = addSorted(out.now.ReservedLabels, l)
		}
		c := w.Class[i]
		if c != "" {
			out.now.IdleRunners++
		}
		switch c {
		case routing.IdleCanTake:
			out.now.IdleCanTake++
		case routing.IdlePossible:
			out.now.IdlePossible++
		case routing.IdleReserved:
			if fleetWaits {
				out.now.IdleCantTakeReserved++
			}
		case routing.IdleLabels:
			out.now.IdleCantTakeLabels++
			out.machine[r.MachineID]++
		case routing.IdleScope:
			out.now.IdleCantTakeScope++
			out.machine[r.MachineID]++
		}
	}
	out.now.IdleCantTake = out.now.IdleCantTakeReserved + out.now.IdleCantTakeLabels + out.now.IdleCantTakeScope
	if out.now.ReservedLabels == nil {
		out.now.ReservedLabels = []string{}
	}
	return out, nil
}

// addSorted adds l to a sorted list once.
func addSorted(list []string, l string) []string {
	i, found := slices.BinarySearch(list, l)
	if found {
		return list
	}
	return slices.Insert(list, i, l)
}

// recordQueueSample stores one queue sample at now. The poller calls it
// after a cycle that read the live runs, so the count is GitHub's.
func (s *Server) recordQueueSample(ctx context.Context, now time.Time) error {
	p, err := s.waitingPicture(ctx, now)
	if err != nil {
		return err
	}
	wait := func(oldest time.Time) *int64 {
		v := int64(max(now.Sub(oldest), 0) / time.Second)
		return &v
	}
	q := store.QueueSample{T: now, Waiting: p.now.Jobs, IdleCantTake: p.now.IdleCantTake}
	if p.oldest != nil {
		q.OldestWaitS = wait(*p.oldest)
	}
	// Per repo, so a project filter can sum its repos' waits: watched repos
	// only (jobs of a repo unwatched in the last 72 h still count in the
	// fleet row, but get no row of their own).
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	perRepo := map[string]store.QueueSample{}
	for _, g := range p.now.Groups {
		k := strings.ToLower(g.Repo)
		if !slices.Contains(watched, k) {
			continue
		}
		r := perRepo[k]
		r.T, r.Waiting = now, r.Waiting+g.Jobs
		if w := wait(g.OldestCreatedAt); r.OldestWaitS == nil || *w > *r.OldestWaitS {
			r.OldestWaitS = w
		}
		perRepo[k] = r
	}
	return s.Store.AddQueueSample(ctx, q, perRepo)
}

// queueSampleSpan is how long one queue sample stands for.
func queueSampleSpan(pollIntervalS int) time.Duration {
	return min(max(2*time.Duration(pollIntervalS)*time.Second, queueSampleSpanMin), queueSampleSpanMax)
}

// queueSeries fills each point's waiting fields from the queue samples
// (oldest first). A sample stands for [t, next sample), at most span and
// never past now; a bucket it overlaps takes the most of each value. A
// bucket no sample covers keeps nulls: no data, never 0.
func queueSeries(points []api.OverviewPt, samples []store.QueueSample, bucket, span time.Duration, now time.Time) {
	for i, q := range samples {
		end := q.T.Add(span)
		if i+1 < len(samples) && samples[i+1].T.Before(end) {
			end = samples[i+1].T
		}
		if end.After(now) {
			end = now
		}
		if !end.After(q.T) {
			end = q.T.Add(time.Second) // a sample at now still counts for its bucket
		}
		if len(points) == 0 {
			return
		}
		first := max(int(q.T.Sub(points[0].T)/bucket), 0)
		for pi := first; pi < len(points) && points[pi].T.Before(end); pi++ {
			p := &points[pi]
			if !p.T.Add(bucket).After(q.T) {
				continue
			}
			if p.WaitingJobs == nil || q.Waiting > *p.WaitingJobs {
				v := q.Waiting
				p.WaitingJobs = &v
			}
			if p.IdleCantTake == nil || q.IdleCantTake > *p.IdleCantTake {
				v := q.IdleCantTake
				p.IdleCantTake = &v
			}
			oldest := 0.0
			if q.OldestWaitS != nil {
				oldest = float64(*q.OldestWaitS)
			}
			if p.WaitingOldestS == nil || oldest > *p.WaitingOldestS {
				p.WaitingOldestS = &oldest
			}
		}
	}
}
