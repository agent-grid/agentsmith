package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

const backfillRequestsPerCycle = 8
const liveJobHorizon = time.Hour

// openRunRefreshesPerRepo caps, per repository and cycle, the runs still
// open locally that are re-read from GitHub by id because the recent-runs
// listing does not cover them (SPEC.md §3.1). The rest wait their turn: each
// cycle goes on where the last one stopped (openFrom).
const openRunRefreshesPerRepo = 50

// openRunBase is openRunRefreshesPerRepo for an hourly request cap: a re-read
// costs up to two requests, and pacing turns them into delay, so a lower cap
// takes fewer or the next live sync would come too late to stay current.
func openRunBase(limit int) int { return min(openRunRefreshesPerRepo, max(1, limit/24)) }

// jobsRereadAfter bounds how long an open run GitHub shows unchanged
// (same updated_at and run_attempt) confirms its stored jobs without its
// jobs being read again (SPEC.md §3.1 "Open runs are re-read until final").
// A run whose jobs wait for a runner can sit unchanged for an hour: reading
// its jobs every cycle spent the hourly request budget, the budget paused
// the poller, and once the last sync was stale every waiting job turned
// unconfirmed and the queue read 0.
const jobsRereadAfter = 5 * time.Minute

// jobsRereadAfterLow is the same bound once the shared quota is down to the
// reserve; in between it grows as optional work shrinks (optionalShare).
const jobsRereadAfterLow = 15 * time.Minute

// goneAfterNotFound is how many 404s in a row make a run gone, when the
// repository itself still lists: with the retry delays (1, 5, 15 minutes)
// the fourth comes about 21 minutes after the first.
const goneAfterNotFound = 4

// pollLoop runs the full sync and, between two of them, the fast queue read
// (queue_read.go), one at a time. A full sync makes the fast reads that come
// due while it runs between its own requests (pollCycle.queueTurn). A wake
// runs the full sync, unless it is a sync on request that asked for the fast
// read.
func (s *Server) pollLoop(ctx context.Context) {
	var nextFull, nextQueue time.Time // zero: due now
	woken := true
	// The first full sync makes a fast read: the lists of open runs are as old as
	// the server was off, and only a fast read reads them.
	s.jobs.queueStart = time.Now()
	s.jobs.queueBy = s.jobs.queueStart
	for ctx.Err() == nil {
		start := time.Now()
		switch {
		case s.fastTurn(woken, start, nextFull):
			s.jobs.queueStart = start
			delay, err := s.queueCycle(ctx)
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("could not run GitHub queue read")
			}
			nextQueue = s.jobs.nextQueue(delay)
		default:
			delay, err := s.pollCycle(ctx)
			if err != nil && ctx.Err() == nil {
				s.Log.Warn("could not run GitHub poll cycle")
			}
			// From the last fast read, before this sync or within it: a full sync
			// never puts one off.
			nextFull, nextQueue = time.Now().Add(delay), s.jobs.nextQueue(s.queueInterval(ctx))
		}
		if s.jobs.retry.wantsFull() {
			woken = true // asked for while that read ran
			continue
		}
		timer := time.NewTimer(max(0, time.Until(minTime(nextFull, nextQueue))))
		select {
		case <-ctx.Done():
		case <-s.jobs.wake:
			woken = true
		case <-timer.C:
			woken = false
		}
		timer.Stop()
	}
}

// fastTurn: the poll loop's turn at start is a fast queue read, not a full
// sync. A full sync that was asked for comes first whatever ended the wait: the
// timer can win against the request's wake.
func (s *Server) fastTurn(woken bool, start, nextFull time.Time) bool {
	if s.jobs.retry.wantsFull() {
		return false
	}
	return woken && s.jobs.retry.pending() != "" || !woken && start.Before(nextFull)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

type pollCycle struct {
	server    *Server
	ctx       context.Context
	client    *github.Client
	now       time.Time
	readAt    time.Time // stamps the jobs it asks GitHub for: now, or the start of its last fast read (queueTurn)
	status    api.GitHubStatus
	budgetKey string
	requests  int
	liveOK    bool
	// unreadable: the repositories whose run listing answered 404.
	unreadable map[string]bool
	limit      int // the hourly request cap this cycle works with
	// queueInterval is the fast read's interval in effect (queueTurn).
	queueInterval time.Duration
	// Per-cycle caps on optional work, lowered as the hourly budget fills
	// (optionalCap) and as GitHub's remaining count falls (optionalShare).
	openRunCap, backfillCap, notTakenCap int
	share                                float64
	jobsReread                           time.Duration
}

// shed sets the cycle's room for optional work from the budget as it is now.
func (p *pollCycle) shed() error {
	b, err := p.server.readGitHubBudget(p.ctx, p.budgetKey)
	if err != nil {
		return err
	}
	now := p.server.Now().UTC()
	if !b.Reset.After(now) {
		b.Remaining = nil // the count was of an hour that is over
	}
	p.share = optionalShare(b.Remaining)
	used := b.used(now)
	scaled := func(n int) int { return int(math.Ceil(float64(n) * p.share)) }
	p.openRunCap = scaled(optionalCap(openRunBase(p.limit), used, p.limit, 1))
	p.backfillCap = scaled(optionalCap(backfillRequestsPerCycle, used, p.limit, 0))
	p.notTakenCap = scaled(optionalCap(notTakenPerCycle, used, p.limit, 0))
	p.jobsReread = jobsRereadAfter + time.Duration((1-p.share)*float64(jobsRereadAfterLow-jobsRereadAfter))
	return nil
}

// roomForLists: the lists refreshed on a schedule (runners, runner groups,
// default branches) wait once half of the optional share is gone.
func (p *pollCycle) roomForLists() bool { return p.share >= 0.5 }

// queueTurn makes the fast queue read that came due during this full sync,
// between two of its requests: a sync of many runs takes longer than the queue
// may go unread (store.QueueStaleAfter). A job list the sync asks for after it
// is no older than that read, and is stored so. A run it confirms without a
// request is not: the read may have been cut before that run.
func (p *pollCycle) queueTurn() {
	s := p.server
	if s.jobs.queueStart.IsZero() || p.ctx.Err() != nil || time.Now().Before(s.jobs.nextQueue(p.queueInterval)) {
		return
	}
	s.jobs.queueStart = time.Now()
	// Also when it fails: the jobs it reached are stored with this time, and
	// what the sync asks for from here on is no older.
	// One clock reading for both: a second later the read would be newer than
	// the jobs the sync stores after it.
	now := s.Now().UTC().Truncate(time.Second)
	p.readAt = maxTime(p.readAt, now)
	if _, err := s.fastRead(p.ctx, now, true); err != nil && p.ctx.Err() == nil {
		s.Log.Warn("could not run GitHub queue read")
	}
}

func (s *Server) pollCycle(ctx context.Context) (time.Duration, error) {
	retry := s.jobs.retry.pending()
	if retry != "" {
		defer s.jobs.retry.finish()
		// A timer can win the select just as Retry wakes us. This cycle
		// serves both signals and reads Settings after consuming the wake.
		select {
		case <-s.jobs.wake:
		default:
		}
	}
	if s.tokens != nil {
		s.renewAppToken(ctx) // this cycle uses what it brought: no wake
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return time.Minute, err
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return time.Duration(max(settings.PollIntervalS, 1)) * time.Second, err
	}
	interval := cred.pollIntervalS(settings.PollIntervalS)
	delay := time.Duration(interval) * time.Second
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		return delay, err
	}
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return delay, err
	}
	status.Stale, status.Queue = false, nil // computed on every read, never stored
	now := s.Now().UTC().Truncate(time.Second)
	repos := store.CanonicalJobRepos(settings.WatchedRepos)
	status.Configured, status.WatchedRepos = cred.usable(), len(repos) // as githubStatus says it
	status.Source, status.Connection = "", ""
	status.PauseReason = ""
	status.PollIntervalS, status.RequestsPerHour = interval, limit
	status.SlowedBy, status.NextSyncAt, status.CurrentUntil = "", nil, nil // of the last cycle
	if status.Configured {
		status.Source = cred.Source
	}
	if cred.Source == api.SourceApp {
		status.Connection = api.GitHubAppConnected
	}
	if cred.Problem != nil {
		// The app connection exists but cannot be used: stop calling GitHub
		// until the admin reconnects. No fallback to the poll token. The same
		// for a GitHub App token with no login to fall back to.
		if cred.Source == api.SourceApp {
			status.Connection = api.GitHubAppReconnectNeeded
		}
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, cred.Problem.Error()
		return delay, s.Store.PutState(ctx, "github_status", status)
	}
	manual := retry != "" && retry == cred.GroupKey
	if cred.Source == api.SourceNone || (len(repos) == 0 && !manual) {
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		return delay, s.Store.PutState(ctx, "github_status", status)
	}
	key := cred.BudgetKey
	var previous string
	if _, err := s.Store.GetState(ctx, "github_poll_budget_key", &previous); err != nil {
		return delay, err
	}
	if previous != key {
		s.jobs.etags.Clear()
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		// What the queue is known from was another credential's (SPEC.md §3.1
		// "Queue read").
		last, err := s.Store.QueueRead(ctx)
		if err != nil {
			return delay, err
		}
		if err := s.Store.QueueNewCredential(ctx); err != nil {
			return delay, err
		}
		s.logPause(ctx, last, api.QueueRead{}, now, key)
		// The replaced credential's budget row goes with the key change (#44),
		// unless a stored token still uses it (retiredBudgetKey).
		retired, err := s.retiredBudgetKey(ctx, previous)
		if err != nil {
			return delay, err
		}
		s.jobs.budgetMu.Lock()
		err = s.Store.ReplaceState(ctx, "github_poll_budget_key", key, retired)
		s.jobs.budgetMu.Unlock()
		if err != nil {
			return delay, err
		}
	}
	// An edit, not a read: a budget pause persists its resume time.
	var budget githubBudget
	var pause *githubPause
	pauseOf := func(b *githubBudget) *githubPause {
		// A manual check before the first watch is for repo discovery, which
		// leaves the whole reserve.
		if len(repos) == 0 {
			if pause := b.limitPause(now, githubRateReserve); pause != nil {
				return pause
			}
		}
		return b.pause(now, limit, cred.rateFloor())
	}
	if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
		pause, budget = pauseOf(b), *b
		return nil
	}); err != nil {
		return delay, err
	}
	if manual && pause != nil && pause.kind == api.GitHubPauseReserve {
		// The pause ends at the reset GitHub's headers gave. A manual retry may
		// check that with one real request.
		if pause, budget, err = s.retryReserve(ctx, cred, repos, limit, pauseOf); err != nil {
			return delay, err
		}
	}
	if len(repos) == 0 {
		// A manual check before the first watch can unblock discovery,
		// but there are no jobs to sync or confirm.
		status.NextRetryAt, status.RateRemaining, status.LastError = nil, nil, ""
		return delay, s.Store.PutState(ctx, "github_status", status)
	}
	if pause != nil {
		// An earlier pause's message (its resume time may have moved) is
		// replaced; a real error from the last cycle is kept. Compared with
		// the stored resume time, before it is overwritten.
		if status.LastError == "" || strings.HasSuffix(status.LastError, pausedSuffix(status.NextRetryAt)) {
			status.LastError = pause.Error()
		}
		status.NextRetryAt, status.RateRemaining, status.PauseReason = &pause.at, budget.Remaining, pause.kind
		return pause.wake(now), s.Store.PutState(ctx, "github_status", status)
	}
	status.NextRetryAt, status.LastError, status.PauseReason = nil, "", ""
	cycle := pollCycle{server: s, ctx: ctx, now: now, readAt: now, status: status, budgetKey: key, limit: limit, unreadable: map[string]bool{},
		queueInterval: time.Duration(cred.queueIntervalS(settings.QueueIntervalS)) * time.Second}
	if err := cycle.shed(); err != nil {
		return delay, err
	}
	client, err := s.newGitHubClient(cred, func(n int) { cycle.requests += n })
	if err != nil {
		return delay, err
	}
	cycle.client = client
	s.jobs.cycles++
	cycle.run(repos, settings.BackfillHours)
	if cred.Source == api.SourceAppToken && len(repos) > 0 && len(cycle.unreadable) == len(repos) {
		s.tokens.checked("") // the next cycle asks GitHub whether the App still has access
	}
	if cycle.liveOK {
		cycle.status.LastSuccessAt = &now
		recent := append([]time.Time{now}, cycle.status.RecentSyncs...)
		cycle.status.RecentSyncs = recent[:min(len(recent), store.ConfirmedSyncs)]
	}
	delay = pacedDelay(delay, cycle.requests, limit)
	if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error {
		pause, budget = b.pause(s.Now().UTC(), limit, cred.rateFloor()), *b
		return nil
	}); err != nil {
		return delay, err
	}
	cycle.status.RateRemaining = budget.Remaining
	if pause != nil {
		cycle.status.NextRetryAt, cycle.status.PauseReason = &pause.at, pause.kind
		if cycle.status.LastError == "" {
			cycle.status.LastError = pause.Error()
		}
		delay = pause.wake(s.Now().UTC())
	} else if cycle.status.LastError == "" && budget.SecondaryFailures > 0 {
		if err := s.editGitHubBudget(ctx, key, func(b *githubBudget) error { b.SecondaryFailures = 0; return nil }); err != nil {
			return delay, err
		}
	}
	if err := s.Store.PutState(ctx, "github_status", cycle.status); err != nil {
		return delay, err
	}
	// The live runs were read and this sync is published: only now do the
	// jobs it read count as confirmed, so only now is the queue known
	// (#170 review: sampling before the status was saved stored a false 0).
	if cycle.liveOK {
		// It read or confirmed every open run it lists: a queue read as well.
		// The next fast read stays due when it was: a run confirmed without a
		// request is only as new as its last read, and holds every stop once
		// that is over store.QueueStaleAfter old.
		// Nor did it read the lists of open runs: it lists the runs of the last
		// 24 hours, and an older one may have been started again.
		if err := s.Store.SaveQueueLists(ctx, now, true, nil, nil); err != nil {
			return delay, err
		}
		s.queueWasRead(ctx, now, nil)
		s.noteIncomplete(ctx, now, false)
		at := s.Now().UTC().Truncate(time.Second)
		if err := s.recordQueueSample(ctx, at); err == nil {
			s.offerBurstSample(ctx, at)
		} else if ctx.Err() == nil {
			s.Log.Warn("could not record queue sample")
		}
	}
	if cycle.status.NextRetryAt == nil {
		if cycle.roomForLists() {
			s.refreshRunnerGroups(ctx, client, cred, repos, delay)
		}
		// Runner group reads count in cycle.requests too: pace them.
		if budget, err = s.readGitHubBudget(ctx, key); err != nil {
			return delay, err
		}
		end := s.Now().UTC()
		paced, quota := pacedDelay(delay, cycle.requests, limit), quotaDelay(cycle.requests, budget, cred.rateFloor(), end)
		if !cred.userLogin() {
			quota = max(quota, queueRoomDelay(cycle.requests, budget, cred.queueLimit(limit), cred.queueFloor(), end))
		}
		if delay = max(paced, quota); delay > time.Duration(interval)*time.Second {
			// Later than the interval in effect: say so now, not only once the
			// numbers have become last known.
			cycle.status.SlowedBy = api.GitHubPauseBudget
			if quota > paced {
				cycle.status.SlowedBy = api.GitHubPauseReserve
			}
			next := end.Add(delay)
			cycle.status.NextSyncAt = &next
			if cycle.liveOK {
				until := next.Add(slowedMargin(interval))
				cycle.status.CurrentUntil = store.CapCurrentUntil(&until, cycle.status.LastSuccessAt)
			}
			return delay, s.Store.PutState(ctx, "github_status", cycle.status)
		}
	}
	return delay, nil
}

type repoCycle struct {
	name                          string
	info                          store.RepoPoll
	liveFrom                      time.Time
	live, history                 github.RunListing
	historyDone, recoveredMissing bool
	active, recent, old, retries  []runPollWork
	refresh                       []runPollWork
	open                          []github.Run // open runs the live listing missed
	openAfter                     int64        // the last of them re-read (repoListingState.OpenAfter)
	listed, missing               map[int64]bool
	// listedOK: the live listing advanced this cycle, so the repository
	// itself is readable and a 404 on one run means that run is gone.
	listedOK bool
	gone     []int64
}

type runPollWork struct {
	run      github.Run
	refresh  bool
	failures store.JobRunFailures
}

var errRunNotFound = errors.New("not found or no access")

type repoListingState struct {
	Live, History  github.RunListing
	HistoryStarted bool
	// OpenAfter is the id of the open run re-read last outside the listing:
	// the next cycle goes on after it.
	OpenAfter int64 `json:",omitempty"`
}

// openFrom orders open runs, newest id first, to go on after the run with id
// after and wrap around, so that each has its turn once in as many cycles as
// it takes to read them all, also when runs come and go between them.
func openFrom(open []github.Run, after int64) []github.Run {
	slices.SortFunc(open, func(a, b github.Run) int { return cmp.Compare(b.ID, a.ID) })
	i := slices.IndexFunc(open, func(r github.Run) bool { return r.ID < after })
	if after == 0 || i < 0 {
		return open
	}
	return slices.Concat(open[i:], open[:i])
}

func (p *pollCycle) run(names []string, backfillHours int) {
	st := p.server.Store
	repos := make([]*repoCycle, 0, len(names))
	// Rotate the starting repo so one consistently busy repo cannot monopolize
	// the next opportunity after a shared quota reset.
	for i := range names {
		name := names[(i+p.server.jobs.cycles-1)%len(names)]
		info, err := st.JobRepo(p.ctx, name)
		if p.record(name, "read repository poll state", err) {
			return
		}
		if err != nil {
			continue
		}
		if info.FirstPoll == nil {
			err = st.SaveRepoPoll(p.ctx, name, p.now, "")
			if p.record(name, "anchor repository history", err) {
				return
			}
			if err != nil {
				continue
			}
			info.FirstPoll = &p.now
		}
		// The live window starts on the hour so its listing URL stays the same
		// for an hour and can be answered 304 (SPEC.md §3.1).
		repo := &repoCycle{name: name, info: info, listed: make(map[int64]bool), missing: make(map[int64]bool), liveFrom: p.now.Add(-24 * time.Hour).Truncate(time.Hour)}
		if err := p.loadListings(repo, backfillHours); err != nil {
			if p.record(name, "load listing progress", err) {
				return
			}
			continue
		}
		repos = append(repos, repo)
	}
	// Persist one page at a time, sharing turns across repositories.
	for more := true; more; {
		more = false
		for _, repo := range repos {
			if len(repo.live.Slices) == 0 {
				continue
			}
			stop, advanced := p.listPage(repo, false)
			if stop {
				return
			}
			if advanced {
				repo.listedOK = true
			}
			if !advanced {
				// A permission/transport failure retries the persisted cursor
				// on the next cycle, while other repos continue this cycle.
				repo.live.Slices = nil
			} else if len(repo.live.Slices) > 0 {
				more = true
			}
		}
	}
	for _, repo := range repos {
		runs, err := st.PendingPollRuns(p.ctx, repo.name)
		if p.record(repo.name, "read pending runs", err) {
			return
		}
		// The jobs of these runs were open when they were last read, and hold
		// stops and drains until they are read again. Once each: a job that
		// GitHub never closes is left to the backfill.
		ended, err := st.EndedRuns(p.ctx, []string{repo.name}, -1)
		if p.record(repo.name, "read ended runs", err) {
			return
		}
		holds := map[int64]bool{}
		for _, r := range ended {
			holds[r.Run.ID] = true
		}
		var open []github.Run
		for _, run := range runs {
			if run.Status != "completed" {
				if !repo.listed[run.ID] {
					open = append(open, run)
				} else if p.queueRun(repo, &repo.active, run, false) {
					return
				}
			} else if holds[run.ID] || !run.Created.Before(repo.liveFrom) &&
				!maxTime(run.Created, run.Updated).Before(p.now.Add(-liveJobHorizon)) {
				if p.queueRun(repo, &repo.recent, run, false) {
					return
				}
			} else {
				if p.queueRun(repo, &repo.old, run, false) {
					return
				}
			}
		}
		repo.open = openFrom(open, repo.openAfter)
	}
	if p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.active }, noLimit) ||
		p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.recent }, noLimit) {
		return
	}

	for _, repo := range repos {
		if p.refreshBranch(repo) {
			return
		}
	}
	p.liveOK = p.status.LastError == ""
	// The live reads brought GitHub's current count: decide on the rest now.
	if err := p.shed(); err != nil {
		p.record("", "read request budget", err)
		return
	}
	// Optional work from here on: a budget stop no longer undoes the sync.
	// Open runs the live listing does not cover are re-read by id, up to
	// openRunCap per repository, in turns so a backlog is worked through.
	queued := make([][]runPollWork, len(repos))
	for i, repo := range repos {
		repo.open = repo.open[:min(len(repo.open), p.openRunCap)]
		for _, run := range repo.open {
			if p.queueRun(repo, &repo.refresh, run, true) {
				return
			}
		}
		queued[i] = repo.refresh
	}
	stop := p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.refresh }, noLimit)
	for i, repo := range repos {
		if p.saveOpenAfter(repo, queued[i]) {
			return
		}
	}
	if stop {
		return
	}
	if p.server.jobs.cycles%runnerListCycles == 1 && p.roomForLists() {
		for _, repo := range repos {
			if p.refreshRunners(repo.name) {
				return
			}
		}
	}
	// Repos with order-created runners: still private, no fork-PR
	// workflows (SPEC.md §3.5). Hourly per repo, before the backfill, and as
	// long as there is any room for optional work: it is a safety check.
	if p.share > 0 && p.checkExposure() {
		return
	}
	if p.readNotTaken(repos) {
		return
	}
	p.backfill(repos)
	for _, repo := range repos {
		if !repo.listedOK {
			continue
		}
		for _, id := range repo.gone {
			if p.record(repo.name, "mark run gone", p.server.Store.MarkRunGone(p.ctx, repo.name, id, p.now)) {
				return
			}
			delete(repo.missing, id)
			repo.recoveredMissing = true
		}
	}
	for _, repo := range repos {
		if repo.recoveredMissing && len(repo.missing) == 0 && repo.info.LastError == errRunNotFound.Error() {
			p.record(repo.name, "clear run access status", st.SaveRepoPoll(p.ctx, repo.name, p.now, ""))
		}
	}
}

// saveOpenAfter stores where the next cycle's re-reads go on: after the last
// open run this one read of queued, what it meant to read. A run whose read
// was refused is still in repo.refresh (syncQueues), so it keeps its turn.
func (p *pollCycle) saveOpenAfter(repo *repoCycle, queued []runPollWork) bool {
	after := repo.openAfter
	switch read := len(queued) - len(repo.refresh); {
	case len(repo.open) > 0 && len(repo.refresh) == 0:
		after = repo.open[len(repo.open)-1].ID // also past runs that wait for a retry
	case read > 0:
		after = queued[read-1].run.ID
	}
	if after == repo.openAfter {
		return false
	}
	var state repoListingState
	if _, err := p.server.Store.GetState(p.ctx, listingKey(repo.name), &state); err != nil {
		return p.record(repo.name, "read listing progress", err)
	}
	state.OpenAfter = after
	return p.record(repo.name, "save listing progress", p.server.Store.PutState(p.ctx, listingKey(repo.name), state))
}

// pausedSuffix ends githubPause.Error() for a pause until at.
func pausedSuffix(at *time.Time) string {
	if at == nil {
		return "\x00"
	}
	return ", resuming at " + at.UTC().Format(time.RFC3339)
}

func listingKey(repo string) string { return "github_run_listing/" + repo }

func (p *pollCycle) loadListings(repo *repoCycle, hours int) error {
	var state repoListingState
	if _, err := p.server.Store.GetState(p.ctx, listingKey(repo.name), &state); err != nil {
		return err
	}
	backfillFrom := repo.info.FirstPoll.Add(-time.Duration(min(max(hours, 1), 168)) * time.Hour)
	repo.liveFrom = maxTime(repo.liveFrom, backfillFrom)
	if len(state.Live.Slices) == 0 {
		state.Live = github.NewRunListing(repo.liveFrom, p.now.Truncate(time.Hour).Add(time.Hour))
	}
	if !state.HistoryStarted {
		historyEnd := repo.info.FirstPoll.Add(-24*time.Hour - time.Second)
		state.History = github.NewRunListing(backfillFrom, historyEnd)
		state.HistoryStarted = true
	}
	repo.live, repo.history, repo.openAfter = state.Live, state.History, state.OpenAfter
	return p.server.Store.PutState(p.ctx, listingKey(repo.name), state)
}

func (p *pollCycle) listPage(repo *repoCycle, historical bool) (stop, advanced bool) {
	p.queueTurn()
	listing := &repo.live
	if historical {
		listing = &repo.history
	}
	runs, err := p.client.RunPage(p.ctx, repo.name, listing)
	if len(runs) > 0 {
		saveErr := p.server.Store.SaveRunPage(p.ctx, repo.name, runs)
		if saveErr != nil {
			p.record(repo.name, "store workflow run page", saveErr)
			return true, false
		}
	}
	if !historical {
		for _, run := range runs {
			repo.listed[run.ID] = true
		}
	}
	if err != nil {
		var he *github.HTTPError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			p.unreadable[repo.name] = true
		}
		return p.record(repo.name, "list workflow runs", err), false
	}
	// During a failed live listing keep its saved cursor while history advances.
	var state repoListingState
	if _, err := p.server.Store.GetState(p.ctx, listingKey(repo.name), &state); err != nil {
		p.record(repo.name, "read listing progress", err)
		return true, false
	}
	if historical {
		state.History = *listing
	} else {
		state.Live = *listing
	}
	if err := p.server.Store.PutState(p.ctx, listingKey(repo.name), state); err != nil {
		p.record(repo.name, "save listing progress", err)
		return true, false
	}
	var note string
	if listing.Truncated {
		note = "workflow runs truncated in a five-minute listing window"
		p.status.LastError = repo.name + ": " + note
	}
	if note != "" || (!historical && len(listing.Slices) == 0) {
		problem := note
		if problem == "" && repo.info.LastError == errRunNotFound.Error() {
			problem = repo.info.LastError
		}
		if err := p.server.Store.SaveRepoPoll(p.ctx, repo.name, p.now, problem); err != nil {
			p.record(repo.name, "store repository poll result", err)
			return true, false
		}
		repo.info.LastError = problem
	}
	return false, true
}

func (p *pollCycle) queueRun(repo *repoCycle, queue *[]runPollWork, run github.Run, refresh bool) bool {
	if run.Conclusion == "gone" {
		return false
	}
	work := runPollWork{run: run, refresh: refresh}
	_, err := p.server.Store.GetState(p.ctx, store.JobRunFailureKey(run.ID), &work.failures)
	if err != nil {
		return p.record(repo.name, "read run retry state", err)
	}
	if work.failures.NotFound {
		repo.missing[run.ID] = true
	}
	if work.failures.Count == 0 {
		*queue = append(*queue, work)
	} else if !work.failures.NextRetryAt.After(p.now) {
		repo.retries = append(repo.retries, work)
	}
	return false
}

func (p *pollCycle) backfill(repos []*repoCycle) {
	end := p.requests + p.backfillCap
	for _, repo := range repos {
		slices.SortStableFunc(repo.retries, func(a, b runPollWork) int { return a.failures.NextRetryAt.Compare(b.failures.NextRetryAt) })
	}
	if p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.retries }, p.requests+p.backfillCap/2) {
		return
	}
	// Drain stored historical jobs and page through old listings in separate
	// slices so a large backlog cannot starve discovery (or the reverse).
	if p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.old }, min(end, p.requests+p.backfillCap/4)) {
		return
	}
	for p.requests < end {
		more := false
		for _, repo := range repos {
			if p.requests >= end {
				return
			}
			if repo.historyDone || len(repo.history.Slices) == 0 {
				continue
			}
			stop, advanced := p.listPage(repo, true)
			if stop {
				return
			}
			if !advanced {
				repo.historyDone = true
			} else {
				more = true
			}
		}
		if !more {
			break
		}
	}
	_ = p.syncQueues(repos, func(r *repoCycle) *[]runPollWork { return &r.old }, end)
}

// noLimit is syncQueues' request end for work that is not capped. A computed
// end is a cap even when it is 0 or already reached.
const noLimit = -1

func (p *pollCycle) syncQueues(repos []*repoCycle, queue func(*repoCycle) *[]runPollWork, requestEnd int) bool {
	for more := true; more; {
		more = false
		for _, repo := range repos {
			pending := queue(repo)
			if len(*pending) == 0 {
				continue
			}
			if requestEnd != noLimit && p.requests >= requestEnd {
				return false
			}
			more = true
			if p.syncRun(repo, (*pending)[0]) {
				return true // not read, so still pending: refused, or the cycle ended
			}
			*pending = (*pending)[1:]
		}
	}
	return false
}

func (p *pollCycle) refreshBranch(repo *repoCycle) bool {
	st := p.server.Store
	key := "github_branch_refreshed/" + repo.name
	var refreshed time.Time
	_, err := st.GetState(p.ctx, key, &refreshed)
	if p.record(repo.name, "read branch refresh state", err) {
		return true
	}
	if err != nil || (repo.info.DefaultBranch != "" && (p.now.Sub(refreshed) < 24*time.Hour || !p.roomForLists())) {
		return false
	}
	info, err := p.client.Repo(p.ctx, repo.name)
	if err != nil {
		return p.record(repo.name, "get repository default branch", err)
	}
	if err := st.SaveJobRepoBranch(p.ctx, repo.name, info.DefaultBranch); err != nil {
		return p.record(repo.name, "store repository default branch", err)
	}
	return p.record(repo.name, "store branch refresh state", st.PutState(p.ctx, key, p.now))
}

// runnerPollStatus is the state github_runners_status/<repo>: the last
// definitive answer to reading a repo's runner list. Error and Status are set
// when GitHub refused it (403 or 404); Status is 0 in one stored before #501.
type runnerPollStatus struct {
	CheckedAt time.Time
	Error     string
	Status    int `json:",omitempty"`
}

const runnerPollStatusKey = "github_runners_status/"

// runnerListCycles: each repo's runner list is read every this many cycles.
const runnerListCycles = 5

func (p *pollCycle) refreshRunners(repo string) bool {
	p.queueTurn()
	st := p.server.Store
	runners, err := p.client.Runners(p.ctx, repo)
	checked := runnerPollStatus{CheckedAt: p.now}
	var failure *github.HTTPError
	if errors.As(err, &failure) {
		_, throttled := failure.RetryAt(p.now)
		if !throttled && (failure.Status == 403 || failure.Status == 404) {
			checked.Error, checked.Status = failure.Error(), failure.Status
			// Drop stale metadata on a definitive permission or missing-repo
			// response so readers do not display it as fresh.
			if err := st.ClearGitHubRunners(p.ctx, repo); err != nil {
				return p.record(repo, "clear inaccessible runners", err)
			}
			return p.record(repo, "save runner capability", st.PutState(p.ctx, runnerPollStatusKey+repo, checked))
		}
	}
	if err != nil {
		return p.record(repo, "list repository runners", err)
	}
	if err := st.SaveGitHubRunners(p.ctx, repo, runners, p.now); err != nil {
		return p.record(repo, "store repository runners", err)
	}
	return p.record(repo, "save runner capability", st.PutState(p.ctx, runnerPollStatusKey+repo, checked))
}

func (p *pollCycle) syncRun(repo *repoCycle, work runPollWork) bool {
	p.queueTurn()
	st := p.server.Store
	run := work.run
	if work.refresh {
		var err error
		run, err = p.client.Run(p.ctx, repo.name, work.run.ID)
		if err != nil {
			return p.failRun(repo, work, "get workflow run", err)
		}
		if err := st.UpsertPollRun(p.ctx, repo.name, run); err != nil {
			return p.failRun(repo, work, "store workflow run", err)
		}
	}
	if work.failures.Count == 0 {
		confirmed, err := st.ConfirmUnchangedRunJobs(p.ctx, repo.name, run, p.now.Add(-p.jobsReread), p.now)
		if err != nil {
			return p.failRun(repo, work, "confirm workflow jobs", err)
		}
		if confirmed {
			delete(repo.missing, work.run.ID)
			return false
		}
	}
	jobs, err := p.client.Jobs(p.ctx, repo.name, run.ID, run.Status != "completed")
	if err != nil {
		return p.failRun(repo, work, "list workflow jobs", err)
	}
	if err := st.SavePollJobs(p.ctx, repo.name, run, jobs, p.readAt); err != nil {
		return p.failRun(repo, work, "store workflow jobs", err)
	}
	delete(repo.missing, work.run.ID)
	if work.failures.NotFound {
		repo.recoveredMissing = true
	}
	return false
}

func (p *pollCycle) failRun(repo *repoCycle, work runPollWork, operation string, err error) bool {
	st := p.server.Store
	failure := work.failures
	var httpErr *github.HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == 404 {
		failure.NotFound = true
		repo.missing[work.run.ID] = true
		err = errRunNotFound
	}
	if p.record(repo.name, operation, err) {
		return true
	}
	delays := [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}
	if failure.NotFound && errors.Is(err, errRunNotFound) {
		failure.NotFoundRun++
		if failure.NotFoundRun >= goneAfterNotFound {
			repo.gone = append(repo.gone, work.run.ID)
		}
	} else {
		failure.NotFoundRun = 0
	}
	failure.Count = min(failure.Count+1, len(delays))
	failure.NextRetryAt = p.server.Now().UTC().Add(delays[failure.Count-1])
	if stateErr := st.PutState(p.ctx, store.JobRunFailureKey(work.run.ID), failure); stateErr != nil {
		return p.record(repo.name, "save run retry state", stateErr)
	}
	if errors.Is(err, errRunNotFound) {
		repo.info.LastError = errRunNotFound.Error()
		return p.record(repo.name, "save run access status", st.SaveRepoPoll(p.ctx, repo.name, p.now, repo.info.LastError))
	}
	return false
}

func (p *pollCycle) record(repo, operation string, err error) bool {
	if err == nil {
		return false
	}
	if p.ctx.Err() != nil {
		return true
	}
	if isAppCredentialErr(err) {
		p.status.LastError = repo + ": " + operation + ": " + err.Error()
		return true
	}
	var pause *githubPause
	if errors.As(err, &pause) {
		p.status.LastError = repo + ": " + pause.Error()
		p.status.NextRetryAt = &pause.at
		return true
	}
	var failure *github.HTTPError
	category := "storage or internal error"
	switch {
	case errors.As(err, &failure):
		category = failure.Error()
		if _, throttled := failure.RetryAt(p.now); throttled {
			if budget, err := p.server.readGitHubBudget(p.ctx, p.budgetKey); err == nil {
				pause = &githubPause{budget.RetryAt, budget.RetryReason, api.GitHubPauseRetry}
				p.status.LastError = fmt.Sprintf("%s: %s: %s", repo, operation, pause)
				p.status.NextRetryAt = &pause.at
			}
			return true
		}
	case errors.Is(err, github.ErrPagination), errors.Is(err, github.ErrDecode), errors.Is(err, github.ErrTransport),
		errors.Is(err, store.ErrInvalidPollRun), errors.Is(err, store.ErrInvalidPollJob), errors.Is(err, errRunNotFound):
		category = err.Error()
	}
	p.status.LastError = fmt.Sprintf("%s: %s: %s", repo, operation, category)
	return false
}
