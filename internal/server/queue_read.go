package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The fast queue read (SPEC.md §3.1 "Queue read"): between two full syncs it
// reads only the open runs (queued, in progress or held), so waiting and
// running jobs are about one interval old. Every request is conditional; a read in which
// nothing changed on GitHub costs no allowance.

// queueListPages bounds one status listing: 500 open runs per repository.
const queueListPages = 5

// longWaitReads bounds the extra reads of confirmLongWaits in one pass.
const longWaitReads = 10

// endedRunReads bounds the finished runs one pass takes from the store.
const endedRunReads = 50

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
// the fast read before it, since that start is the read's time. Already past
// when that read ran longer: the next starts at once.
func queueDue(start time.Time, interval time.Duration) time.Time { return start.Add(interval) }

// nextQueue is when the next fast read is due at interval.
func (j *jobsState) nextQueue(interval time.Duration) time.Time {
	due := queueDue(j.queueStart, interval)
	if !j.queueBy.IsZero() {
		due = minTime(due, j.queueBy)
	}
	return due
}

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
	requests atomic.Int64 // counted: sent and not answered 304
	perRead  int
	until    time.Time // the read's deadline (queueReadTime)
	pause    *githubPause
	err      string
	// The repositories whose lists it read in full, and those it read in part.
	read, cutLists []string
	finished       []openRun // runs it found to have ended, their jobs not read
	repos          []string  // the watched ones
	key            string    // of the budget
	limit          int       // the fast read's requests an hour
	inSync         bool      // made during a full sync
}

// queueParallel is how many runs are read at once. GitHub allows 100 requests
// at once and 900 a minute, but advises against parallel ones: a few are enough
// to read 90 open runs well within a read's time.
const queueParallel = 4

// queueJobReads is how many of perRead counted requests the lists leave for
// the runs' jobs.
func queueJobReads(perRead int) int { return max(4, perRead/3) }

// queueFailedRuns job lists in a row that GitHub fails to give end the read:
// that is no longer one run's trouble.
const queueFailedRuns = 3

// queueJobsWait is how long a read waits before it asks once more for the jobs
// of runs that GitHub lists without them. Half of them have jobs after 1 s, and
// nine in ten after 5 s; the starts of this read wait too.
const queueJobsWait = 3 * time.Second

// queueOverdue is how long an open run may go without a read before it comes
// ahead of the runs that wait.
const queueOverdue = 10 * time.Minute

// more: the read may ask for another job list. What it does not get to keeps
// its last read and comes first next time.
func (c *queueCycle) more() bool {
	return c.sent() < c.perRead && c.req.Err() == nil && c.server.Now().Before(c.until)
}

func (c *queueCycle) sent() int { return int(c.requests.Load()) }

// cut: the deadline ended a request, not GitHub and not the server's stop.
func (c *queueCycle) cut() bool { return c.req.Err() != nil && c.ctx.Err() == nil }

// queueCycle serves a sync on request, if one waits, and makes one fast read.
func (s *Server) queueCycle(ctx context.Context) (time.Duration, error) {
	if s.jobs.retry.pending() != "" {
		defer s.jobs.retry.finishFast()
		select {
		case <-s.jobs.wake:
		default:
		}
	}
	if s.tokens != nil {
		s.renewAppToken(ctx)
	}
	return s.fastRead(ctx, s.Now().UTC().Truncate(time.Second), false)
}

// fastRead makes one fast queue read, begun at now, and gives the interval in
// effect. It never touches the full sync's status, budget count or listing progress.
// inSync: a full sync is running, and makes it between two of its requests.
func (s *Server) fastRead(ctx context.Context, now time.Time, inSync bool) (time.Duration, error) {
	s.jobs.queueBy = time.Time{}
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
	last := q
	q.IntervalS, q.PauseReason, q.PausedUntil, q.PausedSince = interval, "", nil, nil
	// The clock was set back: unless this read succeeds, there is none.
	if q.ReadAt != nil && store.Ahead(*q.ReadAt, now) {
		q.ReadAt = nil
	}
	if err := s.Store.ForgetReadsAhead(ctx); err != nil {
		return delay, err
	}
	repos := store.CanonicalJobRepos(settings.WatchedRepos)
	var key string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &key); err != nil {
		return delay, err
	}
	save := func() error {
		err := s.Store.SaveQueueRead(ctx, q)
		if err == nil {
			s.logPause(ctx, last, q, now, key)
		}
		return err
	}
	if cred.Source == api.SourceNone || cred.Problem != nil || len(repos) == 0 || key != cred.BudgetKey {
		// Nothing to read, or a credential the full sync has not taken up yet.
		// The failure of the last read is not this credential's: said on, it
		// would name the wrong cause (#673). Stops stay held by the read's age.
		q.Failed, q.LastError, q.FailedSince, q.IncompleteSince = false, "", nil, nil
		return delay, save()
	}
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		return delay, err
	}
	limit = cred.queueLimit(limit)
	c := queueCycle{server: s, ctx: ctx, repos: repos, now: now, key: key, limit: limit, inSync: inSync, perRead: cred.queuePerRead(settings, limit), until: now.Add(queueReadTime(delay))}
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
		if c.client, err = s.newFastClient(cred, func(n int) { c.requests.Add(int64(n)) }); err != nil {
			return delay, err
		}
		ok = c.run(repos)
	}
	switch {
	case c.pause != nil:
		// Not a failure: the figures stay those of the read before, and the
		// full sync goes on reading the queue at its own pace, unless it is
		// paused too, as at a login's reserve.
		q.PauseReason, q.PausedUntil, q.PausedSince = c.pause.kind, &c.pause.at, last.PausedSince
		if last.PauseReason == "" || q.PausedSince == nil || store.Ahead(*q.PausedSince, now) { // or the clock was set back
			q.PausedSince = &now
		}
		// The end of its own hourly cap frees only a minute's requests, too few
		// for a whole read.
		if c.pause.kind != api.GitHubPauseBudget {
			// A read goes by whole seconds (now), so it is still paused in the
			// second in which the pause ends. Never sooner than in one second: a
			// read that ran past the end would be followed at once.
			end := c.pause.at.Add(time.Second - 1).Truncate(time.Second)
			s.jobs.queueBy = time.Now().Add(max(time.Second, end.Sub(s.Now())))
		}
	case !ok:
		if !q.Failed || q.FailedSince == nil {
			q.FailedSince = &now
		}
		q.Failed, q.LastError = true, c.err
	}
	if !ok || ctx.Err() != nil {
		return delay, save()
	}
	c.confirmLongWaits()
	c.readFinished()
	if err := s.Store.SaveQueueLists(ctx, now, false, c.read, c.cutLists); err != nil {
		return delay, err
	}
	if s.queueWasRead(ctx, now, &q) {
		s.logPause(ctx, last, q, now, key)
	}
	s.noteIncomplete(ctx, now, true)
	at := s.Now().UTC().Truncate(time.Second)
	if err := s.recordQueueSample(ctx, at); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record queue sample")
	}
	return delay, nil
}

// logPause says what changed of the fast read's pause between two stored
// states: one line when a pause begins or its reason changes, and one when it is
// over, never one for each read that it skips. Call it once q is stored, so that
// no line comes again, also after a restart. key is that of the budget, for
// GitHub's remaining count.
func (s *Server) logPause(ctx context.Context, last, q api.QueueRead, now time.Time, key string) {
	switch {
	case q.PauseReason == last.PauseReason:
	case q.PauseReason != "":
		args := []any{"reason", q.PauseReason, "until", *q.PausedUntil}
		// A count from before GitHub's last reset says nothing.
		if b, err := s.readGitHubBudget(ctx, key); err == nil && b.Remaining != nil && b.Reset.After(now) {
			args = append(args, "remaining", *b.Remaining)
		}
		s.Log.Info("the fast queue read is paused", args...)
	default:
		args := []any{"reason", last.PauseReason}
		if last.PausedSince != nil {
			// The clock may have been set back.
			args = append(args, "paused_s", max(0, int(now.Sub(*last.PausedSince).Seconds())))
		}
		s.Log.Info("the fast queue read is no longer paused", args...)
	}
}

// queueWasRead stores the time of a read of the queue that began at readAt,
// a fast one or a full sync's. q is the fast read's state so far; nil keeps
// what is stored, also that the last fast read failed: a full sync does not
// make up for it (SaveQueueLists). A full sync reads no job twice for it: a job
// it did not read is an earlier read (queueNow), until the next fast read
// confirms it.
func (s *Server) queueWasRead(ctx context.Context, readAt time.Time, q *api.QueueRead) (stored bool) {
	if q == nil {
		now, err := s.Store.QueueRead(ctx)
		if err != nil {
			return false
		}
		if now.ReadAt != nil && now.ReadAt.After(readAt) && !store.Ahead(*now.ReadAt, s.Now()) {
			return false
		}
		q = &now
	} else {
		q.Failed, q.LastError, q.FailedSince = false, "", nil
	}
	// Nothing was read for so long beyond the interval, as with the server off:
	// no row goes on over that.
	if q.ReadAt != nil && readAt.Sub(*q.ReadAt) >= attnQueueIncompleteAfter+time.Duration(q.IntervalS)*time.Second {
		q.IncompleteSince = nil
	}
	q.ReadAt = &readAt
	err := s.Store.SaveQueueRead(ctx, *q)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not store the queue read")
	}
	return err == nil
}

// noteIncomplete stores since when no read was complete. The read that began at
// readAt is stored already: what it lacks is worked out from there. Only a fast
// read begins the row, and none before the credential's first full sync, which
// queue_read_stale is for. A full sync ends it when it got what was missing.
func (s *Server) noteIncomplete(ctx context.Context, readAt time.Time, fast bool) {
	q, err := s.Store.QueueRead(ctx)
	if err != nil {
		return
	}
	since := q.IncompleteSince
	switch {
	case q.NeverSynced, store.QueueHoldsStops(&q, s.Now()) == "":
		since = nil
	case fast && (since == nil || store.Ahead(*since, readAt)): // or the clock was set back
		since = &readAt
	}
	if since == q.IncompleteSince {
		return
	}
	q.IncompleteSince = since
	if err := s.Store.SaveQueueRead(ctx, q); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not store the queue read")
	}
}

// confirmLongWaits reads once more, conditionally, the jobs of each run with
// a job that reads as waiting longer than store.LongWait and that this read
// did not see (SPEC.md §3.1 "Queue read"): it started or went away, or it is
// confirmed at this read. A job whose read fails stays as old as it was:
// queueNow then keeps it out of every decision. This alone also reads a run
// that is held for over 72 hours, which the read itself leaves out.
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
			if refusesAll(err) || c.req.Err() != nil {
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
	listed bool       // or its repository's list was not read in full
	failed bool       // the last read could not read its jobs
}

// lastRead is when its jobs were read last, or when its current attempt began
// if that is later or they never were: a run started again keeps its creation.
func (o openRun) lastRead() time.Time {
	at := maxTime(o.stored.JobsReadAt, o.stored.Run.Created)
	if o.stored.Run.Started != nil {
		at = maxTime(at, *o.stored.Run.Started)
	}
	return at
}

// rank orders the job reads. Runs not read at their state come first: nobody
// knows what waits in them, and no machine is stopped until all are read. Then
// what was not read for long, so that every run has its turn; then what
// affects the waiting figure: runs with a job that has not started, runs that
// left the lists, and the rest, which mostly answer 304. A run that could not
// be read last time goes last.
func (o openRun) rank(now time.Time) int {
	switch {
	case o.failed:
		return 6
	case o.stored.Unread:
		return 0
	case now.Sub(o.lastRead()) > queueOverdue:
		return 1
	case o.listed && o.stored.Waiting:
		return 2
	case o.stored.Waiting:
		return 3
	case !o.listed:
		return 4
	}
	return 5
}

// run reads the queue: first the lists of the watched repositories, then the
// jobs of the open runs of all of them in one order, queueParallel at a time. Lists that would leave no
// requests or time for the jobs wait for the next read, which begins with them.
// It is a success although runs or lists were left out: QueueRead.RunsUnread
// and ListCapped say so. false when it failed (c.err or c.pause says why).
func (c *queueCycle) run(repos []string) bool {
	st, jobs := c.server.Store, c.server.jobs
	if i := slices.Index(repos, jobs.queueNext); i > 0 {
		repos = slices.Concat(repos[i:], repos[:i])
	}
	left, half, listing := queueJobReads(c.perRead), c.now.Add(c.until.Sub(c.now)/2), true
	var open []openRun
	for i, name := range repos {
		// Two, queued and in progress: the lists of held runs seldom change, the
		// second queued one almost never, and a read may go over by those four.
		if listing && i > 0 && (c.sent()+2 > c.perRead-left || !c.server.Now().Before(half)) {
			jobs.queueNext, listing = name, false
		}
		var listed map[int64]github.Run
		complete := false
		if listing {
			var ok bool
			if listed, complete, ok = c.list(name); !ok {
				return false
			}
			if complete {
				c.read = append(c.read, name)
			} else {
				c.cutLists = append(c.cutLists, name)
			}
		}
		stored, err := st.QueueRuns(c.ctx, name, c.now)
		if err != nil {
			return c.fail(name, "read open runs", err)
		}
		for _, q := range stored {
			run, in := listed[q.Run.ID]
			if !in && !complete {
				run, in = q.Run, true // it may be on a page that was not read
			}
			if in && run.Older(q.Run) {
				run = q.Run // what the store kept
			}
			open = append(open, openRun{name, q, run, in, jobs.queueFailed[q.Run.ID]})
		}
	}
	// Kept while a run is open, also when a read does not get to it. One that
	// GitHub holds back may get its jobs only once it is let go.
	maps.DeleteFunc(jobs.queueEarly, func(id int64, _ int) bool {
		return !slices.ContainsFunc(open, func(o openRun) bool { return o.stored.Run.ID == id && !o.run.Held() })
	})
	// A long list never takes the job reads' share.
	c.perRead = max(c.perRead, c.sent()+left)
	// Within a rank the run read longest ago first: one this read does not
	// get to (c.more) comes before the others next time.
	slices.SortStableFunc(open, func(a, b openRun) int {
		return cmp.Or(a.rank(c.now)-b.rank(c.now), a.lastRead().Compare(b.lastRead()))
	})
	failed := map[int64]bool{}
	defer func() { jobs.queueFailed = failed }()
	inRow, read := 0, 0
	var early []openRun // their jobs are still to come
	for len(open) > 0 && c.more() {
		group := open[:c.fits(open)]
		open = open[len(group):]
		for i, a := range c.fetch(group) {
			o, run, err := group[i], a.run, a.err
			if run.Held() {
				delete(jobs.queueEarly, run.ID) // also one that is held and in no list
			}
			if !o.listed && run.ID != 0 {
				if saveErr := st.UpsertPollRun(c.ctx, o.repo, run); saveErr != nil {
					return c.fail(o.repo, "store workflow runs", saveErr)
				}
			}
			var failure *github.HTTPError
			if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
				continue // the full sync decides whether the run is gone
			}
			if err != nil && c.cut() {
				continue // first next time
			}
			if errors.As(err, &failure) && failure.Status >= 500 {
				// One run GitHub can't give is no failed read: it counts as unread
				// and goes last next time.
				failed[o.stored.Run.ID] = true
				if !o.failed {
					inRow++
				}
				if inRow >= queueFailedRuns || read == 0 && len(failed) >= queueFailedRuns {
					return c.fail(o.repo, "read workflow jobs", err)
				}
				if err := st.MarkRunUnread(c.ctx, o.repo, o.stored.Run.ID); err != nil {
					return c.fail(o.repo, "store workflow runs", err)
				}
				continue
			}
			if err == nil && a.ended {
				c.finished = append(c.finished, openRun{repo: o.repo, run: run, listed: true})
			} else if err == nil {
				var toCome bool
				if toCome, err = st.SaveOpenRunJobs(c.ctx, o.repo, run, a.jobs, c.now); toCome {
					early = append(early, openRun{repo: o.repo, run: run, listed: true})
				}
			}
			if err != nil {
				return c.fail(o.repo, "read workflow jobs", err)
			}
			inRow, read = 0, read+1
		}
	}
	return c.readEarly(early)
}

// readEarly asks once more for the jobs of runs that GitHub listed without them,
// once for each attempt: a run that is stuck costs no wait at every read, and one
// that is held none. A run that still has none is unread, which holds every stop,
// until a later read. The read of the queue stands whatever comes of this: false
// only when the jobs can't be stored.
func (c *queueCycle) readEarly(runs []openRun) bool {
	jobs, still := c.server.jobs, len(runs)
	if jobs.queueEarly == nil {
		jobs.queueEarly = map[int64]int{}
	}
	var left []openRun
	for _, o := range runs {
		if attempt, ok := jobs.queueEarly[o.run.ID]; !o.run.Held() && (!ok || attempt != o.run.Attempt) {
			left = append(left, o)
		}
	}
	if len(left) > 0 && c.more() && c.server.Now().Add(queueJobsWait).Before(c.until) {
		jobs.wait(c.req, queueJobsWait)
	} else {
		left = nil
	}
	for len(left) > 0 && c.more() {
		group := left[:c.fits(left)]
		left = left[len(group):]
		for i, a := range c.fetch(group) {
			if refusesAll(a.err) {
				left = nil
			}
			if a.err != nil {
				continue
			}
			toCome, err := c.server.Store.SaveOpenRunJobs(c.ctx, group[i].repo, a.run, a.jobs, c.now)
			if err != nil {
				return c.fail(group[i].repo, "store workflow jobs", err)
			}
			jobs.queueEarly[a.run.ID] = a.run.Attempt
			if !toCome {
				still--
			}
		}
	}
	if len(runs) > 0 {
		c.server.Log.Info("GitHub listed open runs without jobs", "runs", len(runs), "still_without", still)
	}
	return true
}

// fits is how many of runs, at least one, are read at once: queueParallel, or
// fewer when they could cost more requests than the read has left. It counts one
// request a job list; one of over 100 jobs has more pages.
func (c *queueCycle) fits(runs []openRun) (n int) {
	left := c.perRead - c.sent()
	for n < min(len(runs), queueParallel) {
		if left--; !runs[n].listed {
			left--
		}
		if left < 0 && n > 0 {
			break
		}
		n++
	}
	return n
}

// runAnswer is what GitHub said of one open run.
type runAnswer struct {
	run   github.Run // zero when it was asked for and not given
	ended bool       // it has finished, and its jobs were not asked for
	jobs  []github.Job
	err   error
}

// fetch asks GitHub for runs, all at once, and stores nothing.
func (c *queueCycle) fetch(runs []openRun) []runAnswer {
	out := make([]runAnswer, len(runs))
	var wg sync.WaitGroup
	for i, o := range runs {
		client := *c.client // one makes one request at a time
		wg.Go(func() {
			a := &out[i]
			a.run = o.run
			if !o.listed {
				// In no list: it finished, or changed between two lists.
				if a.run, a.err = client.Run(c.req, o.repo, o.stored.Run.ID); a.err != nil {
					a.run = github.Run{}
					return
				}
				if a.ended = a.run.Status == "completed"; a.ended {
					return
				}
			}
			a.jobs, a.err = client.Jobs(c.req, o.repo, a.run.ID, true)
		})
	}
	wg.Wait()
	return out
}

// readFinished reads the jobs of the runs that have ended, with the requests
// and the time that the open runs left over: those this read found, then those
// that earlier reads left out. Nothing waits in them, so what it does not get to
// is left to the next read or the full sync, which reads every finished run
// whose jobs were not read since (store.PendingPollRuns). A failure is no
// failed read of the queue.
//
// Those left out earlier are read only outside a full sync, which reads them
// itself, and only up to half of the hour's requests: with none left the read
// pauses, and that holds every stop.
func (c *queueCycle) readFinished() {
	if !c.readEnded(c.finished) || c.inSync || !c.more() {
		return
	}
	b, err := c.server.readGitHubBudget(c.ctx, c.key)
	if err != nil {
		return
	}
	c.perRead = min(c.perRead, c.sent()+c.limit/2-b.fastUsed(c.server.Now()))
	if !c.more() {
		return
	}
	older, err := c.server.Store.EndedRuns(c.ctx, c.repos, endedRunReads)
	if err != nil {
		return
	}
	var runs []openRun
	for _, r := range older {
		if !slices.ContainsFunc(c.finished, func(o openRun) bool { return o.run.ID == r.Run.ID }) {
			runs = append(runs, openRun{repo: r.Repo, run: r.Run, listed: true})
		}
	}
	c.readEnded(runs)
}

// readEnded reads and stores the jobs of runs, which have ended, while there is
// room. false: nothing more can be read or stored now.
func (c *queueCycle) readEnded(runs []openRun) bool {
	for len(runs) > 0 && c.more() {
		group := runs[:c.fits(runs)]
		runs = runs[len(group):]
		for i, a := range c.fetch(group) {
			if refusesAll(a.err) {
				return false
			}
			if a.err != nil {
				continue
			}
			if err := c.server.Store.SavePollJobs(c.ctx, group[i].repo, a.run, a.jobs, c.now); err != nil {
				return false
			}
		}
	}
	return true
}

// refusesAll: err is not of one request. Reads are paused, or there is no App
// token, so the next request would end the same way.
func refusesAll(err error) bool {
	var pause *githubPause
	return errors.As(err, &pause) || errors.Is(err, errAppTokenDown)
}

// queueLists are the lists of one repository's open runs, in the order they are
// asked for; those in one row are asked for at once (at most queueParallel).
// Queued first: a run that starts in between is then in one of them. Then those
// in progress, and those that GitHub holds back: it lists a run with a held job
// there also while its other jobs run or wait for a runner (#962). They go
// together, so that a slow GitHub leaves as much time for the jobs as without
// the held ones. Queued again last, for the other way round: a run in progress
// whose next job waits is queued again, and one that is not stored as open would
// be in neither (#892). That request is conditional like the first, so it is
// free unless the list changed since.
var queueLists = [][]string{{"queued"}, {"requested", "waiting", "pending", "in_progress"}, {"queued"}}

// list reads name's open runs and stores them. Of a run in more than one list
// the newest state counts (github.Run.Replaces). complete: no list was cut at
// queueListPages.
func (c *queueCycle) list(name string) (listed map[int64]github.Run, complete, ok bool) {
	listed, complete = map[int64]github.Run{}, true
	for _, together := range queueLists {
		for i, a := range c.fetchLists(name, together) {
			if a.err != nil {
				return nil, false, c.fail(name, "list "+together[i]+" runs", a.err)
			}
			runs := slices.DeleteFunc(a.runs, func(run github.Run) bool {
				had, ok := listed[run.ID]
				return ok && !run.Replaces(had)
			})
			if len(runs) > 0 {
				if err := c.server.Store.SaveRunPage(c.ctx, name, runs); err != nil {
					return nil, false, c.fail(name, "store workflow runs", err)
				}
			}
			for _, run := range runs {
				listed[run.ID] = run
			}
			complete = complete && a.all
		}
	}
	return listed, complete, true
}

// listAnswer is one list of runs. all: it was not cut at queueListPages.
type listAnswer struct {
	runs []github.Run
	all  bool
	err  error
}

// fetchLists asks GitHub for name's runs of each status, all at once, and stores
// nothing.
func (c *queueCycle) fetchLists(name string, statuses []string) []listAnswer {
	out := make([]listAnswer, len(statuses))
	var wg sync.WaitGroup
	for i, status := range statuses {
		client := *c.client // one makes one request at a time
		wg.Go(func() {
			out[i].runs, out[i].all, out[i].err = client.RunsWithStatus(c.req, name, status, queueListPages)
		})
	}
	wg.Wait()
	return out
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
	// workflow names, and the events of the runs, by the id of a job in Waiting.
	workflow, event map[int64]string
}

// queue reads the queue from the store. gh is the status the caller works
// with (store.JobGitHubStatus), so both are of one moment.
func (s *Server) queue(ctx context.Context, now time.Time, gh api.GitHubStatus, repos ...string) (queueNow, error) {
	out := queueNow{workflow: map[int64]string{}, event: map[int64]string{}}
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
		job := routing.Job{ID: j.ID, Repo: j.Repo, Labels: j.Labels, CreatedAt: j.WaitsSince(), EarlierRead: j.EarlierRead}
		if j.ConfirmedAt != nil {
			job.ReadAt = *j.ConfirmedAt
		}
		job.Unseen = !out.ReadAt.IsZero() && !seenByQueueRead(j, out.ReadAt)
		// Nor is anything started on a job GitHub was last asked for longer ago
		// than any reader may act on, whatever confirmed it since.
		if job.Unseen || !out.ReadAt.IsZero() && (!out.Stale && j.JobsReadAt != nil && store.ReadTooOld(*j.JobsReadAt, now, store.QueueStaleAfter)) {
			job.EarlierRead = true
		}
		out.Waiting = append(out.Waiting, job)
		out.workflow[j.ID], out.event[j.ID] = j.Workflow, j.Event
		if j.Status == "queued" {
			out.Ready = append(out.Ready, job)
		}
	}
	return out, nil
}

// longestWait is the longest wait of jobs in seconds that the last read of the
// queue saw, up to at (openJobsAt). nil: it saw none of them. A job it did not
// see may have started, so its wait is no figure and no warning (#633).
func longestWait(jobs []routing.Job, at time.Time) (longest *int64) {
	for _, j := range jobs {
		if s := int64(max(at.Sub(j.CreatedAt), 0) / time.Second); !j.Unseen && (longest == nil || s > *longest) {
			longest = &s
		}
	}
	return longest
}

// longestWaits is longestWait for each group of jobs that has the same key.
func longestWaits(jobs []routing.Job, at time.Time, key func(routing.Job) string) map[string]*int64 {
	groups, out := map[string][]routing.Job{}, map[string]*int64{}
	for _, j := range jobs {
		groups[key(j)] = append(groups[key(j)], j)
	}
	for k, g := range groups {
		out[k] = longestWait(g, at)
	}
	return out
}

// jobGroup is the key of a job's waiting group.
func jobGroup(j routing.Job) string { return routing.GroupKey(j.Repo, j.Labels) }

// seenByQueueRead, the one rule for every reader: the queue read at readAt saw
// the open job j. It confirmed it, and GitHub was asked for the job itself no
// longer than store.QueueDisplayStaleAfter before: a full sync confirms the
// jobs of an unchanged run without a request for up to 15 minutes, and a wait
// is never carried on from data that old (SPEC.md §3.1 "Queue read").
func seenByQueueRead(j store.JobRecord, readAt time.Time) bool {
	// Reads are stored in seconds.
	if j.ConfirmedAt == nil || j.ConfirmedAt.Unix() < readAt.Unix() {
		return false
	}
	return j.JobsReadAt == nil || readAt.Sub(*j.JobsReadAt) <= store.QueueDisplayStaleAfter
}
