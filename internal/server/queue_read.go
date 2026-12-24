package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The fast queue read (SPEC.md §3.1 "Queue read"): between two full syncs it
// reads only what is queued or in progress, so waiting and running jobs are
// about one interval old. Every request is conditional; a read in which
// nothing changed on GitHub costs no allowance.

// queueListPages bounds one status listing: 500 open runs per repository.
const queueListPages = 5

// longWaitReads bounds the extra reads of confirmLongWaits in one pass.
const longWaitReads = 10

// queueInterval is the fast read's interval in effect; a minute when the
// settings can't be read.
func (s *Server) queueInterval(ctx context.Context) time.Duration {
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return time.Minute
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return time.Minute
	}
	return time.Duration(cred.queueIntervalS(settings.QueueIntervalS)) * time.Second
}

type queueCycle struct {
	server   *Server
	ctx      context.Context
	client   *github.Client
	now      time.Time
	requests int // counted: sent and not answered 304
	perRead  int
	pause    *githubPause
	err      string
}

// queueCycle makes one fast queue read and says when the next is due. It
// never touches the full sync's status, budget count or listing progress.
func (s *Server) queueCycle(ctx context.Context) (time.Duration, error) {
	if s.jobs.retry.pending() != "" {
		defer s.jobs.retry.finish()
		select {
		case <-s.jobs.wake:
		default:
		}
	}
	if s.tokens != nil {
		s.renewAppToken(ctx)
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return time.Minute, err
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return time.Minute, err
	}
	interval := cred.queueIntervalS(settings.QueueIntervalS)
	delay := time.Duration(interval) * time.Second
	q, err := s.Store.QueueRead(ctx)
	if err != nil {
		return delay, err
	}
	q.IntervalS, q.PauseReason, q.PausedUntil = interval, "", nil
	repos := store.CanonicalJobRepos(settings.WatchedRepos)
	var key string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &key); err != nil {
		return delay, err
	}
	if cred.Source == api.SourceNone || cred.Problem != nil || len(repos) == 0 || key != cred.BudgetKey {
		// Nothing to read, or a credential the full sync has not taken up yet.
		return delay, s.Store.SaveQueueRead(ctx, q)
	}
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		return delay, err
	}
	now := s.Now().UTC().Truncate(time.Second)
	c := queueCycle{server: s, ctx: ctx, now: now, perRead: queuePerRead(limit, interval)}
	if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
		c.pause = b.fastPause(now, limit, cred.queueFloor())
		return nil
	}); err != nil {
		return delay, err
	}
	ok := false
	if c.pause == nil {
		if c.client, err = s.newFastClient(cred, func(n int) { c.requests += n }); err != nil {
			return delay, err
		}
		s.jobs.queueCycles++
		ok = c.run(repos)
	}
	switch {
	case c.pause != nil:
		// Not a failure: the figures stay those of the read before, and the
		// full sync goes on reading the queue at its own pace.
		q.PauseReason, q.PausedUntil = c.pause.kind, &c.pause.at
	case !ok:
		q.Failed, q.LastError = true, c.err
	}
	if !ok || ctx.Err() != nil {
		return delay, s.Store.SaveQueueRead(ctx, q)
	}
	s.confirmLongWaits(ctx, c.client, now)
	s.queueWasRead(ctx, now, &q)
	at := s.Now().UTC().Truncate(time.Second)
	if err := s.recordQueueSample(ctx, at); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record queue sample")
	}
	return delay, nil
}

// queueWasRead stores the time of a read of the queue that began at readAt,
// a fast one or a full sync's. q is the fast read's state so far; nil keeps
// what is stored. A full sync reads no job twice for it: a job it did not
// read is an earlier read (queueNow), until the next fast read confirms it.
func (s *Server) queueWasRead(ctx context.Context, readAt time.Time, q *api.QueueRead) {
	if q == nil {
		stored, err := s.Store.QueueRead(ctx)
		if err != nil {
			return
		}
		if stored.ReadAt != nil && stored.ReadAt.After(readAt) {
			return
		}
		q = &stored
	}
	q.ReadAt, q.Failed, q.LastError = &readAt, false, ""
	if err := s.Store.SaveQueueRead(ctx, *q); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not store the queue read")
	}
}

// confirmLongWaits reads once more, conditionally, the jobs of each run with
// a job that reads as waiting longer than store.LongWait and that no read
// since readAt saw (SPEC.md §3.1 "Queue read"): it started or went away, or
// it is confirmed at readAt. A job whose read fails stays as old as it was:
// queueNow then keeps it out of every decision.
func (s *Server) confirmLongWaits(ctx context.Context, client *github.Client, readAt time.Time) {
	runs, err := s.Store.LongWaitRuns(ctx, readAt.Add(-waitingHorizon), readAt.Add(-store.LongWait), readAt, longWaitReads)
	if err != nil {
		return
	}
	for _, l := range runs {
		jobs, err := client.Jobs(ctx, l.Repo, l.Run.ID, true)
		if err != nil {
			var pause *githubPause
			if errors.As(err, &pause) || ctx.Err() != nil {
				return
			}
			continue
		}
		if err := s.Store.SavePollJobs(ctx, l.Repo, l.Run, jobs, readAt); err != nil {
			return
		}
	}
}

// run reads the queue of every repository; false when the read is not
// complete (c.err or c.pause says why).
func (c *queueCycle) run(repos []string) bool {
	for i := range repos {
		if !c.repo(repos[(i+c.server.jobs.queueCycles-1)%len(repos)]) {
			return false
		}
	}
	return true
}

func (c *queueCycle) repo(name string) bool {
	st := c.server.Store
	listed := map[int64]github.Run{}
	complete := true
	// Queued first: a run that starts between the two requests is then in
	// one of them at least.
	for _, status := range []string{"queued", "in_progress"} {
		runs, all, err := c.client.RunsWithStatus(c.ctx, name, status, queueListPages)
		if err != nil {
			return c.fail(name, "list "+status+" runs", err)
		}
		if err := st.SaveRunPage(c.ctx, name, runs); err != nil {
			return c.fail(name, "store workflow runs", err)
		}
		for _, run := range runs {
			listed[run.ID] = run
		}
		complete = complete && all
	}
	stored, err := st.QueueRuns(c.ctx, name, c.now.Add(-waitingHorizon))
	if err != nil {
		return c.fail(name, "read open runs", err)
	}
	// Whatever affects the waiting figure first: runs with a job that has
	// not started or whose jobs were never read at their state, then runs
	// that left both lists, then the rest, which mostly answer 304.
	rank := func(q store.QueueRun) int {
		_, in := listed[q.Run.ID]
		switch {
		case in && (q.Waiting || q.Unread):
			return 0
		case !in && q.Waiting:
			return 1
		case !in:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(stored, func(a, b store.QueueRun) int { return rank(a) - rank(b) })
	for _, q := range stored {
		if c.requests >= c.perRead {
			break // the rest keep their last read, and have their turn next time
		}
		run, in := listed[q.Run.ID]
		if !in {
			if !complete {
				continue // it may be on a page that was not read
			}
			// In neither list: it finished, or GitHub holds it back.
			if run, err = c.client.Run(c.ctx, name, q.Run.ID); err == nil {
				err = st.UpsertPollRun(c.ctx, name, run)
			}
		}
		var jobs []github.Job
		if err == nil {
			jobs, err = c.client.Jobs(c.ctx, name, run.ID, true)
		}
		if err == nil {
			err = st.SavePollJobs(c.ctx, name, run, jobs, c.now)
		}
		var failure *github.HTTPError
		if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
			continue // the full sync decides whether the run is gone
		}
		if err != nil {
			return c.fail(name, "read workflow jobs", err)
		}
	}
	return true
}

func (c *queueCycle) fail(repo, operation string, err error) bool {
	var pause *githubPause
	var failure *github.HTTPError
	switch {
	case c.ctx.Err() != nil:
		c.err = "stopped"
	case errors.As(err, &pause):
		c.pause = pause
	case errors.As(err, &failure):
		c.err = repo + ": " + operation + ": " + failure.Error()
	case errors.Is(err, github.ErrPagination), errors.Is(err, github.ErrDecode), errors.Is(err, github.ErrTransport):
		c.err = repo + ": " + operation + ": " + err.Error()
	default:
		c.err = repo + ": " + operation + ": storage or internal error"
	}
	return false
}

// queueNow is the queue as the last read left it: the one source for the
// Overview, the job lists, on-demand VMs and the scaler.
type queueNow struct {
	// ReadAt is when the last successful queue read began: no wait is
	// measured past it. Zero: never read.
	ReadAt time.Time
	// Stale: that read failed or is older than store.QueueStaleAfter.
	Stale bool
	// Waiting are the jobs shown as waiting for a runner: not started, and
	// not pending. Each has the time of its own last read; one the last read
	// did not see has EarlierRead set: it counts, and nothing is started
	// for it.
	Waiting []routing.Job
	// Ready are those of Waiting with status queued: a runner could start
	// them now. The others GitHub holds back (waiting for an approval).
	Ready []routing.Job
	// Pending counts the jobs that wait their turn in a concurrency group
	// (status pending): they wait for no runner, and are not in Waiting.
	Pending int
}

// queue reads the queue from the store. gh is the status the caller works
// with (store.JobGitHubStatus), so both are of one moment.
func (s *Server) queue(ctx context.Context, now time.Time, gh api.GitHubStatus, repos ...string) (queueNow, error) {
	var out queueNow
	if gh.Queue != nil && gh.Queue.ReadAt != nil {
		out.ReadAt = *gh.Queue.ReadAt
	}
	out.Stale = gh.Queue == nil || gh.Queue.Failed || out.ReadAt.IsZero() || now.Sub(out.ReadAt) > store.QueueStaleAfter
	active, err := s.Store.QueryJobs(ctx, store.JobQuery{From: openJobsFrom(now, gh), To: now, ActiveOnly: true, Repos: repos})
	if err != nil {
		return out, err
	}
	for _, j := range active {
		if j.Unconfirmed && !j.LastKnown {
			continue
		}
		switch j.Status {
		case "in_progress":
			continue
		case "pending":
			out.Pending++
			continue
		}
		job := routing.Job{ID: j.ID, Repo: j.Repo, Labels: j.Labels, CreatedAt: j.CreatedAt, EarlierRead: j.EarlierRead}
		if j.ConfirmedAt != nil {
			job.ReadAt = *j.ConfirmedAt
		}
		// Reads are stored in seconds.
		if !out.ReadAt.IsZero() && job.ReadAt.Unix() < out.ReadAt.Unix() {
			job.EarlierRead = true
		}
		out.Waiting = append(out.Waiting, job)
		if j.Status == "queued" {
			out.Ready = append(out.Ready, job)
		}
	}
	return out, nil
}
