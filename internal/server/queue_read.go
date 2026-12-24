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

// One fast read runs for queueReadTimeMin at most, or longer where a short
// interval leaves room: the read before it must not be stale yet when this
// one is stored, queueReadMargin before store.QueueStaleAfter. 25 s at 60 s.
const (
	queueReadTimeMin = 25 * time.Second
	queueReadMargin  = 5 * time.Second
)

func queueReadTime(interval time.Duration) time.Duration {
	return max(queueReadTimeMin, store.QueueStaleAfter-interval-queueReadMargin)
}

// queueDue is when the next fast read starts: its interval after the START of
// the read before it, a fast one or a full sync's, since that start is the
// read's time. Already past when the read ran longer: the next starts at once.
func queueDue(start time.Time, interval time.Duration) time.Time { return start.Add(interval) }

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
	req      context.Context // of GitHub requests: ends at the read's deadline
	client   *github.Client
	now      time.Time
	requests int // counted: sent and not answered 304
	perRead  int
	until    time.Time // the read's deadline (queueReadTime)
	pause    *githubPause
	err      string
}

// more: the read may ask for another job list. What it does not get to keeps
// its last read and comes first next time.
func (c *queueCycle) more() bool {
	return c.requests < c.perRead && c.req.Err() == nil && c.server.Now().Before(c.until)
}

// cut: the deadline ended a request, not GitHub and not the server's stop.
func (c *queueCycle) cut() bool { return c.req.Err() != nil && c.ctx.Err() == nil }

// queueCycle serves a sync on request, if one waits, and makes one fast read.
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
	return s.fastRead(ctx)
}

// fastRead makes one fast queue read and gives the interval in effect. It
// never touches the full sync's status, budget count or listing progress.
func (s *Server) fastRead(ctx context.Context) (time.Duration, error) {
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
	limit = cred.queueLimit(limit)
	now := s.Now().UTC().Truncate(time.Second)
	c := queueCycle{server: s, ctx: ctx, now: now, perRead: queuePerRead(limit-scalerReserve(cred, settings.Scaler, limit), interval), until: now.Add(queueReadTime(delay))}
	if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
		c.pause = b.fastPause(now, limit, cred.queueFloor())
		return nil
	}); err != nil {
		return delay, err
	}
	ok := false
	if c.pause == nil {
		var cancel context.CancelFunc
		c.req, cancel = context.WithTimeout(ctx, queueReadTime(delay))
		defer cancel()
		if c.client, err = s.newFastClient(cred, func(n int) { c.requests += n }); err != nil {
			return delay, err
		}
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
	c.confirmLongWaits()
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
// a job that reads as waiting longer than store.LongWait and that this read
// did not see (SPEC.md §3.1 "Queue read"): it started or went away, or it is
// confirmed at this read. A job whose read fails stays as old as it was:
// queueNow then keeps it out of every decision.
func (c *queueCycle) confirmLongWaits() {
	st := c.server.Store
	runs, err := st.LongWaitRuns(c.ctx, c.now.Add(-waitingHorizon), c.now.Add(-store.LongWait), c.now, longWaitReads)
	if err != nil {
		return
	}
	for _, l := range runs {
		if !c.more() {
			return
		}
		jobs, err := c.client.Jobs(c.req, l.Repo, l.Run.ID, true)
		if err != nil {
			var pause *githubPause
			if errors.As(err, &pause) || c.req.Err() != nil {
				return
			}
			continue
		}
		if err := st.SavePollJobs(c.ctx, l.Repo, l.Run, jobs, c.now); err != nil {
			return
		}
	}
}

// openRun is a stored open run of a watched repository in a fast read.
type openRun struct {
	repo   string
	stored store.QueueRun
	run    github.Run // as listed
	listed bool
}

// rank orders the job reads by what affects the waiting figure first: runs
// with a job that has not started or whose jobs were never read at their
// state, then runs that left both lists, then the rest, which mostly answer
// 304.
func (o openRun) rank() int {
	switch {
	case o.listed && (o.stored.Waiting || o.stored.Unread):
		return 0
	case !o.listed && o.stored.Waiting:
		return 1
	case !o.listed:
		return 2
	}
	return 3
}

// run reads the queue of every watched repository: first every list, then the
// jobs of the open runs of all of them in one order. false when the read is
// not complete (c.err or c.pause says why).
func (c *queueCycle) run(repos []string) bool {
	st := c.server.Store
	var open []openRun
	for _, name := range repos {
		listed, complete, ok := c.list(name)
		if !ok {
			return false
		}
		stored, err := st.QueueRuns(c.ctx, name, c.now.Add(-waitingHorizon))
		if err != nil {
			return c.fail(name, "read open runs", err)
		}
		for _, q := range stored {
			run, in := listed[q.Run.ID]
			if !in && !complete {
				continue // it may be on a page that was not read
			}
			open = append(open, openRun{name, q, run, in})
		}
	}
	// Within a rank the run read longest ago first: one this read does not
	// get to (c.more) comes before the others next time.
	slices.SortStableFunc(open, func(a, b openRun) int {
		if d := a.rank() - b.rank(); d != 0 {
			return d
		}
		return a.stored.JobsReadAt.Compare(b.stored.JobsReadAt)
	})
	for _, o := range open {
		if !c.more() {
			break
		}
		run, err := o.run, error(nil)
		if !o.listed {
			// In neither list: it finished, or GitHub holds it back.
			if run, err = c.client.Run(c.req, o.repo, o.stored.Run.ID); err == nil {
				err = st.UpsertPollRun(c.ctx, o.repo, run)
			}
		}
		var jobs []github.Job
		if err == nil {
			jobs, err = c.client.Jobs(c.req, o.repo, run.ID, true)
		}
		if err == nil {
			err = st.SavePollJobs(c.ctx, o.repo, run, jobs, c.now)
		}
		var failure *github.HTTPError
		if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
			continue // the full sync decides whether the run is gone
		}
		if err != nil && c.cut() {
			break // first next time
		}
		if err != nil {
			return c.fail(o.repo, "read workflow jobs", err)
		}
	}
	return true
}

// list reads name's queued and in-progress runs and stores them. complete:
// neither list was cut at queueListPages.
func (c *queueCycle) list(name string) (listed map[int64]github.Run, complete, ok bool) {
	listed, complete = map[int64]github.Run{}, true
	// Queued first: a run that starts between the two requests is then in
	// one of them at least.
	for _, status := range []string{"queued", "in_progress"} {
		runs, all, err := c.client.RunsWithStatus(c.req, name, status, queueListPages)
		if err != nil {
			return nil, false, c.fail(name, "list "+status+" runs", err)
		}
		if err := c.server.Store.SaveRunPage(c.ctx, name, runs); err != nil {
			return nil, false, c.fail(name, "store workflow runs", err)
		}
		for _, run := range runs {
			listed[run.ID] = run
		}
		complete = complete && all
	}
	return listed, complete, true
}

func (c *queueCycle) fail(repo, operation string, err error) bool {
	var pause *githubPause
	var failure *github.HTTPError
	switch {
	case c.ctx.Err() != nil:
		c.err = "stopped"
	case c.cut():
		c.err = repo + ": " + operation + ": GitHub took too long"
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
	// Stale: that read is older than store.QueueStaleAfter, or there is none.
	// Nothing acts on the queue then.
	Stale bool
	// Waiting are the jobs shown as waiting for a runner: not started, and
	// not pending. Each has the time of its own last read; one the last read
	// did not see (seenByQueueRead) has EarlierRead set: it counts, and
	// nothing is started for it.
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
	out.Stale = store.QueueStale(gh.Queue, now)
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
		// Nor is anything started on a job GitHub was last asked for longer ago
		// than any reader may act on, whatever confirmed it since.
		if !out.ReadAt.IsZero() && (!seenByQueueRead(j, out.ReadAt) ||
			!out.Stale && j.JobsReadAt != nil && now.Sub(*j.JobsReadAt) > store.QueueStaleAfter) {
			job.EarlierRead = true
		}
		out.Waiting = append(out.Waiting, job)
		if j.Status == "queued" {
			out.Ready = append(out.Ready, job)
		}
	}
	return out, nil
}

// seenByQueueRead: the queue read at readAt saw the open job j. It confirmed
// it, and GitHub was asked for the job itself no longer than
// store.QueueDisplayStaleAfter before: a full sync confirms the jobs of an
// unchanged run without a request for up to 15 minutes, and a wait is never
// carried on from data that old (SPEC.md §3.1 "Queue read").
func seenByQueueRead(j store.JobRecord, readAt time.Time) bool {
	// Reads are stored in seconds.
	if j.ConfirmedAt == nil || j.ConfirmedAt.Unix() < readAt.Unix() {
		return false
	}
	return j.JobsReadAt == nil || readAt.Sub(*j.JobsReadAt) <= store.QueueDisplayStaleAfter
}
