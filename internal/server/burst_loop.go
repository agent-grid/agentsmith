package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The loops of on-demand VMs (SPEC.md §3.8 "In the server"): what runs
// burst.Engine, and with which clients.

const (
	burstPassEvery = time.Minute
	burstReapEvery = 5 * time.Minute
	burstLogEvery  = time.Hour // for the same error

	stateBurstInstall = "burst_install_id"
)

// burstSeen is what attentionBurst needs of the past: when the loops first saw
// what is still so, zero when it is not. None lies in the future.
type burstSeen struct {
	on       time.Time // the mode is on
	ready    time.Time // on, and nothing is missing for a client
	noClient time.Time // no client is in use, also no older one
	failing  time.Time // the clients can't be made, or what is stored for them not be read
	failed   time.Time // the last of those tries
	clock    time.Time // the evaluations find the clock set back (burst.ErrClock)
	// looked is when an evaluation last did its work, or began after one that
	// had; at first when the loops started. worked: the last one did.
	looked time.Time
	worked bool
}

// since keeps the first time of what is so.
func since(t *time.Time, so bool, now time.Time) {
	if !so {
		*t = time.Time{}
	} else if t.IsZero() {
		*t = now
	}
}

// tried notes the end of a burstReady.
func (n *burstSeen) tried(client bool, err error, now time.Time) {
	since(&n.noClient, !client, now)
	since(&n.failing, err != nil, now)
	since(&n.failed, false, now)
	since(&n.failed, err != nil, now)
	for _, t := range []*time.Time{&n.on, &n.ready, &n.noClient, &n.failing, &n.clock, &n.looked} {
		if t.After(now) { // the clock was set back
			*t = now
		}
	}
}

// burstState is what the loops share.
type burstState struct {
	// engine lives as long as the server: a pause that could not be stored and
	// what the reaper could not finish are only in its memory. Resume and
	// PauseState need no client; for the rest ask burstReady first.
	engine *burst.Engine
	open   func(base string, a burstAccess) (*burstClients, error) // openBurst; tests replace it
	// ticks gives a loop its times to run again, until stop; tests replace it.
	ticks func(every time.Duration) (c <-chan time.Time, stop func())

	// closed: this version has no way out. Tests that replace open clear it.
	closed bool

	samples chan burst.Sample // the newest one not evaluated yet

	mu   sync.Mutex
	base context.Context // ends with the server
	// stopped: base has ended, and nothing may join what Server.Wait waits for.
	stopped bool
	// failed: burstReady's last try ended with an error.
	failed bool
	seen   burstSeen
	// access is what the engine's clients were made from, zero when they are
	// not to be used.
	access burstAccess
	// made is what they were made from, also when they are not to be used.
	made       burstAccess
	checkGroup func(ctx context.Context, poll *github.Client, org, name string, repos []string) (int64, error)
	// attention is what the last run of the reaper could not finish.
	attention []burst.Attention
	// young is what failed in it and isn't in attention; reaped: that run was made
	// with what is stored now.
	young  []burst.Trouble
	reaped bool

	logMu  sync.Mutex
	logged map[string]time.Time // error text → when it was logged
}

func (s *Server) initBurst() {
	b := &burstState{open: openBurst, closed: !burstMayCallOut, base: context.Background(), samples: make(chan burst.Sample, 1), logged: map[string]time.Time{}}
	b.ticks = func(every time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(every)
		return t.C, t.Stop
	}
	b.engine = &burst.Engine{Ledger: burstLedger{s.Store, b}, CheckGroup: s.checkBurstGroup, Control: s.burstControl,
		Now: func() time.Time { return s.Now() }}
	s.burst = b
	s.initBurstAPI()
}

// startBurst starts the loops. The demo has no cloud, and a development server
// may run on a copy of a real database: its reaper would delete the VMs that
// only the original knows.
func (s *Server) startBurst(ctx context.Context) {
	s.burst.mu.Lock()
	s.burst.base = ctx
	s.burst.mu.Unlock()
	if s.Cfg.Demo || s.Cfg.Dev {
		return
	}
	s.burst.mu.Lock()
	s.burst.seen.looked = s.Now()
	s.burst.mu.Unlock()
	// While stopped is false this one is waited for, so a Wait that is about to
	// return can't meet a new one.
	s.goBackground(func() {
		<-ctx.Done()
		s.burst.mu.Lock()
		s.burst.stopped = true
		s.burst.mu.Unlock()
	})
	every := func(d time.Duration, run func(context.Context)) {
		s.goBackground(func() {
			again, stop := s.burst.ticks(d)
			defer stop()
			for {
				run(ctx)
				select {
				case <-ctx.Done():
					return
				case <-again:
				}
			}
		})
	}
	every(burstPassEvery, s.passBurst)
	every(burstReapEvery, s.reapBurst)
	// Apart from the poller: a start takes minutes.
	s.goBackground(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case smp := <-s.burst.samples:
				s.evaluateBurst(ctx, smp)
			}
		}
	})
}

// burstReady gives the engine clients for what is stored now and says whether
// there are any: not without the Azure settings and both credentials, not in a
// demo or development server, and not while openBurst gives none.
func (s *Server) burstReady(ctx context.Context) (ready bool, err error) {
	b := s.burst
	if s.Cfg.Demo || s.Cfg.Dev {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := s.Now()
	defer func() {
		b.failed = err != nil
		b.seen.tried(b.access != burstAccess{}, err, now)
	}()
	set, err := s.Store.BurstSettings(ctx)
	if err != nil {
		return false, err
	}
	on := set.Mode == api.BurstOn
	since(&b.seen.on, on, now)
	if set.Azure == nil {
		since(&b.seen.ready, false, now)
		b.access = burstAccess{}
		return false, nil
	}
	a := burstAccess{azure: *set.Azure}
	a.azureSecret, _, err = s.Store.GetSecret(ctx, store.SecretBurstAzure)
	hub, _, hubErr := s.Store.GetSecret(ctx, store.SecretBurstGitHub)
	a.github = hub
	if err == nil && a.azureSecret == "" || hubErr == nil && hub == "" {
		since(&b.seen.ready, false, now)
		b.access = burstAccess{}
		return false, nil
	}
	if err := errors.Join(err, hubErr); err != nil {
		return false, err
	}
	since(&b.seen.ready, on, now)
	if _, err := s.Store.GetState(ctx, stateBurstInstall, &a.install); err != nil {
		return false, err
	}
	if a.install == "" {
		a.install = burst.NewInstallID()
		if err := s.Store.PutState(ctx, stateBurstInstall, a.install); err != nil {
			return false, err
		}
	}
	if a == b.access {
		return true, nil // keeps the Azure token they hold
	}
	b.access = burstAccess{} // the old ones are not for what is stored now
	c, err := b.open(s.jobs.githubBase, a)
	if err != nil || c == nil {
		return false, err
	}
	if b.engine.Install == "" { // before its first run; it never changes
		b.engine.Install = a.install
	}
	changed := burst.Changed{Account: !sameAzureAccount(&a.azure, &b.made.azure), CloudCredential: a.azureSecret != b.made.azureSecret, GitHubToken: a.github != b.made.github}
	b.engine.UseClients(c.cloud, c.runners, changed)
	// A list that was refused says nothing about the new credential or account. The next
	// run of the reaper does, and still knows since when it fails.
	b.attention = slices.DeleteFunc(slices.Clone(b.attention), func(t burst.Attention) bool {
		return t.Refused && (t.Org == "" && (changed.CloudCredential || changed.Account) || t.Org != "" && changed.GitHubToken)
	})
	b.reaped = false
	b.access, b.made, b.checkGroup = a, a, c.checkGroup
	return true, nil
}

// burstCanEnd is burstReady for what ends VMs and starts none. When what is
// stored can't be read, the clients made before still serve.
func (s *Server) burstCanEnd(ctx context.Context) (bool, error) {
	ready, err := s.burstReady(ctx)
	if err != nil {
		s.burst.mu.Lock()
		defer s.burst.mu.Unlock()
		ready = s.burst.access != burstAccess{}
	}
	return ready, err
}

// burstLedger is the store, and a new row only for the account that the
// clients reach.
type burstLedger struct {
	*store.Store
	b *burstState
}

func (l burstLedger) InsertBurstVM(ctx context.Context, r burst.Row) error {
	l.b.mu.Lock() // the clients stay the same until the row is there
	defer l.b.mu.Unlock()
	return l.InsertBurstVMIf(ctx, r, func(cur api.BurstSettings) error {
		if !sameAzureAccount(cur.Azure, &l.b.access.azure) {
			return errors.New("the Azure account changed while a VM was about to start")
		}
		return nil
	})
}

func (s *Server) burstControl(ctx context.Context) (burst.Control, error) {
	set, err := s.Store.BurstSettings(ctx)
	if err != nil {
		return burst.Control{}, err
	}
	return burst.Control{On: set.Mode == api.BurstOn, MaxVMs: set.MaxVMs, MaxVMHoursPerDay: set.MaxVMHoursPerDay, MaxUSDPerDay: set.MaxUSDPerDay,
		IdleTimeout: time.Duration(set.IdleTimeoutS) * time.Second}, nil
}

// checkBurstGroup is burst.Engine.CheckGroup. The repositories are read with
// the polling credential, by a client of its own that keeps to the poller's
// budget and reserve.
func (s *Server) checkBurstGroup(ctx context.Context, spec burst.StartSpec) (int64, error) {
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return 0, err
	}
	for _, repo := range spec.PoolRepos {
		if !store.JobWatched(settings.WatchedRepos, repo) {
			return 0, fmt.Errorf("%w: a repository of the pool is not watched", burst.ErrGroupOpen)
		}
	}
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return 0, err
	}
	if !cred.usable() {
		return 0, errors.New("no usable polling credential to check the repositories with")
	}
	poll, err := s.newGitHubClient(cred, nil)
	if err != nil {
		return 0, err
	}
	s.burst.mu.Lock()
	check := s.burst.checkGroup
	s.burst.mu.Unlock()
	return check(ctx, poll, spec.Org, spec.Group, spec.PoolRepos)
}

func (s *Server) passBurst(ctx context.Context) {
	ready, err := s.burstCanEnd(ctx)
	if ready {
		err = errors.Join(err, s.burst.engine.Pass(ctx))
	}
	s.logBurst(ctx, "pass", err)
}

func (s *Server) reapBurst(ctx context.Context) {
	ready, err := s.burstCanEnd(ctx)
	s.logBurst(ctx, "reaper", err)
	if !ready {
		return
	}
	set, err := s.Store.BurstSettings(ctx)
	s.logBurst(ctx, "reaper", err) // the ledger knows the organizations with VMs
	var orgs []string
	for _, p := range set.Pools {
		orgs = append(orgs, poolOrg(p))
	}
	out, err := s.burst.engine.Reap(ctx, orgs)
	s.logBurst(ctx, "reaper", err)
	if out.Skipped {
		return
	}
	s.burst.mu.Lock()
	s.burst.attention, s.burst.young, s.burst.reaped = out.Attention, out.Young, true
	s.burst.mu.Unlock()
}

// poolOrg is the owner of the pool's repos, all of which have the same.
func poolOrg(p api.BurstPool) string {
	if len(p.Repos) == 0 {
		return ""
	}
	org, _, _ := strings.Cut(p.Repos[0], "/")
	return org
}

// offerBurstSample hands the queue sample at at to the evaluation, in place of
// one that still waits. The poller calls it after each it recorded.
func (s *Server) offerBurstSample(ctx context.Context, at time.Time) {
	ready, err := s.burstReady(ctx)
	if ready {
		var smp burst.Sample
		if smp, err = s.burstSample(ctx, at); err == nil {
			select {
			case <-s.burst.samples:
			default:
			}
			s.burst.samples <- smp // never waits: only the poller sends
		}
	}
	s.logBurst(ctx, "evaluation", err)
}

// burstSample is what the last sync says about the VMs that ended. It wants no
// VM: how many a backlog needs is #520.
func (s *Server) burstSample(ctx context.Context, at time.Time) (burst.Sample, error) {
	out := burst.Sample{At: at}
	gh, err := s.Store.JobGitHubStatus(ctx)
	if err != nil || gh.LastSuccessAt == nil {
		return out, err
	}
	out.SyncedAt = *gh.LastSuccessAt // when that sync began
	unjudged, err := s.Store.UnjudgedBurstVMs(ctx)
	if err != nil || len(unjudged) == 0 {
		return out, err // the rest is only about those
	}
	if out.Ran, err = s.Store.BurstJobRunners(ctx); err != nil {
		return out, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return out, err
	}
	q, err := s.queue(ctx, at, gh)
	if err != nil {
		return out, err
	}
	queued := q.Ready
	in := burst.Input{Now: openJobsAt(at, gh), Settings: settings.Burst}
	public := s.publicRepos(ctx, at)
	for _, j := range queued {
		// Whatever the sync state: a sync that succeeds and then pauses is stale
		// at once, and no job says EarlierRead then. Reads are stored in seconds.
		if j.ReadAt.Unix() < out.SyncedAt.Unix() {
			continue // it may have run since, on the very VM to be judged
		}
		if public[strings.ToLower(j.Repo)] {
			continue // no VM is meant for it, so none failed it
		}
		in.Groups = append(in.Groups, burst.Group{Repo: j.Repo, Labels: j.Labels, Jobs: []time.Time{j.CreatedAt}})
	}
	for _, g := range burst.Decide(in).Groups {
		if i := burst.PoolFor(settings.Burst.Pools, g.Repo, g.Labels); i >= 0 && g.Overdue > 0 {
			p := settings.Burst.Pools[i]
			out.Overdue = append(out.Overdue, burst.Pool{Org: poolOrg(p), Group: p.Group, Labels: p.Labels})
		}
	}
	return out, nil
}

// evaluateBurst judges the VMs that ended and starts those that are wanted,
// none while what waits is not known (burstStale).
func (s *Server) evaluateBurst(ctx context.Context, smp burst.Sample) {
	ready, err := s.burstReady(ctx)
	if ready {
		var known bool
		if known, err = s.burstQueueKnown(ctx); !known {
			smp.Wanted = nil
		}
		s.burstLooks(known)
		out, evalErr := s.burst.engine.Evaluate(ctx, smp)
		for _, r := range out.Failed { // fixed codes only; no error need come with it
			s.Log.Warn("on-demand VM failed", "vm", r.Name, "org", r.Org, "group", r.Group, "labels", r.Labels, "reason", r.EndReason)
		}
		// With an error it still did its work if it could say more of any VM
		// than that something was not known.
		worked := evalErr == nil || len(out.Started) > 0 || slices.ContainsFunc(out.Held, func(h burst.Held) bool { return h.Reason != burst.HeldUnknown })
		s.burstLooked(known, worked, evalErr)
		err = errors.Join(err, evalErr)
	}
	s.logBurst(ctx, "evaluation", err)
}

// burstLooks notes that an evaluation begins. After one that worked that is a
// look at the waiting jobs too: this one may take minutes. After one that did
// not it is none, or tries that fail back to back would look like work. known:
// what waits is.
func (s *Server) burstLooks(known bool) {
	b, now := s.burst, s.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if known && b.seen.worked {
		b.seen.looked = now
	}
}

// burstLooked notes its end.
func (s *Server) burstLooked(known, worked bool, err error) {
	b, now := s.burst, s.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	since(&b.seen.clock, errors.Is(err, burst.ErrClock), now)
	b.seen.worked = worked
	if known && worked {
		b.seen.looked = now
	}
}

func (s *Server) burstQueueKnown(ctx context.Context) (bool, error) {
	known, _, err := s.burstQueueRead(ctx)
	return known, err
}

// burstQueueRead is burstQueueKnown with the read of the queue it judged.
func (s *Server) burstQueueRead(ctx context.Context) (known bool, q *api.QueueRead, err error) {
	gh, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return false, nil, err
	}
	settings, err := s.Store.Settings(ctx)
	return err == nil && !gh.Stale && !burstStale(gh, settings.PollIntervalS, s.Now()), gh.Queue, err
}

// logBurst logs each error in err, one that was logged in the last hour not
// again. For an audit row that is missing this is the only sign.
func (s *Server) logBurst(ctx context.Context, what string, err error) {
	if err == nil {
		return
	}
	// errors.Join joins with line breaks; an error that wraps two does not.
	if many, ok := err.(interface{ Unwrap() []error }); ok {
		var text []string
		for _, e := range many.Unwrap() {
			text = append(text, e.Error())
		}
		if err.Error() == strings.Join(text, "\n") {
			for _, e := range many.Unwrap() {
				s.logBurst(ctx, what, e)
			}
			return
		}
	}
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return // the server is stopping
	}
	b, now := s.burst, s.Now()
	b.logMu.Lock()
	defer b.logMu.Unlock()
	for text, at := range b.logged {
		if now.Sub(at) >= burstLogEvery || now.Before(at) {
			delete(b.logged, text)
		}
	}
	if _, ok := b.logged[err.Error()]; ok {
		return
	}
	b.logged[err.Error()] = now
	s.Log.Error("on-demand VMs: "+what+" failed", "err", err)
}
