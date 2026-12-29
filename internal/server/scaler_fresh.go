package server

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// When the scaler decides, and how old what it decides on may be (SPEC.md §3.10
// "How old it may be"). The waiting jobs come from Server.queue, whose Stale
// ends every start and stop. GitHub's runner lists, and a job behind a start,
// are read here, and only when something is due.

const (
	scalerEvery    = time.Minute
	scalerListAge  = 90 * time.Second // an older runner list says nothing
	scalerAsks     = 5                // jobs asked about in scalerAskAge, by however many decisions
	scalerAskAge   = time.Minute      // so long an answer serves decisions, never the last check
	scalerAskPart  = 10               // scalerReserve
	requestsPerAsk = 2                // the job and its run
	scalerReadTime = 20 * time.Second // for all reads of one decision
)

const (
	refusedLists = "runners_stale"
	// refusedNotAsked: scalerAsks were used up before a job behind the start was
	// found to wait. A later decision goes on.
	refusedNotAsked = "job_not_checked"
	// notCheckedAgain is the detail of a dry run's row while GitHub is read with
	// a person's login: then no read is made for it.
	notCheckedAgain = "not_checked_again"
)

// decideLoop decides once in scalerEvery, and at once when the queue was read.
func (s *Server) decideLoop(ctx context.Context) {
	for {
		s.decideNow(ctx)
		timer := time.NewTimer(s.scaler.every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-s.scaler.wake:
			timer.Stop()
		}
	}
}

func (s *Server) wakeScaler() {
	select {
	case s.scaler.wake <- struct{}{}:
	default:
	}
}

func (s *Server) decideNow(ctx context.Context) {
	now := s.Now().UTC().Truncate(time.Second)
	settings, err := s.Store.Settings(ctx)
	if err == nil && settings.Scaler.Mode == api.ScalerOff {
		return
	}
	var p waitPicture
	if err == nil {
		p, err = s.waitingPicture(ctx, now)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("no scaler decision", "err", err)
		}
		return
	}
	s.scale(ctx, now, p, settings)
}

// notDone is a start or stop that would have been decided, and why it was not.
type notDone struct {
	scaler.Action
	why string
}

// decide is one decision, with what it has to read. An old runner list proves
// nothing, neither that something is due nor that nothing is: when anything
// could be due if it were wrong (couldBeDue), it is read again and the decision
// is made on that. Otherwise nothing is read. refused is the refused tries that d
// was made on: one that ends later counts at the next decision.
func (s *Server) decide(ctx context.Context, now time.Time, p waitPicture, settings api.Settings, last scalerLast) (in scaler.Input, d scaler.Decision, not []notDone, refused map[refusedKey]refusedTry, detail string, err error) {
	failed := map[string]bool{} // jobs GitHub could not say anything about
	unasked := false            // nor was one asked for that had to be
	again := func(p waitPicture) error {
		if in, err = s.scalerInput(ctx, now, p, settings, last); err != nil {
			return err
		}
		for i := range in.Demand {
			in.Demand[i].StopOnly = in.Demand[i].StopOnly || failed[in.Demand[i].ID]
		}
		for i := range in.Machines {
			m := &in.Machines[i]
			from, seen := last.OnSince[m.ID]
			switch {
			case !m.Listed || m.Power == scaler.Off || m.Power == scaler.PowerNotKnown && !seen:
				continue
			case !seen || from.After(now):
				from = now.UTC()
			}
			m.OnFrom = from
		}
		powerSince(&in, last, now)
		refused = s.refusedTries(&in, now)
		d = scaler.Decide(in)
		return nil
	}
	loose := p
	s.newestLists(now, &loose, false)
	s.newestLists(now, &p, true)
	if err = again(p); err != nil {
		return
	}
	// What is over is said by recent lists only.
	sure, ended, short, misses, returned := in, d.Ended, d.Short, d.Misses, d.Returned
	if err = again(loose); err != nil {
		return
	}
	// A list from after the start proves a return at any age, but only a start
	// that stays open needs it. By an old list it may be over: that ends nothing.
	for _, o := range in.Open {
		if o.Stop || o.Failed || !d.Returned[o.ID] && !in.WasBack(o) || slices.ContainsFunc(ended, func(e scaler.End) bool { return e.ID == o.ID }) {
			continue
		}
		if returned == nil {
			returned = map[int64]bool{}
		}
		returned[o.ID] = true
	}
	d.Ended, d.Short, d.Misses, d.Returned = ended, short, misses, returned
	if len(returned) > 0 { // for when the lists are read again below
		last.Returned = maps.Clone(last.Returned)
		if last.Returned == nil {
			last.Returned = map[int64]bool{}
		}
		maps.Copy(last.Returned, returned)
	}
	if in.Stale { // what it would do, for the record only
		// No list is read again now. An old one is no proof that a machine whose
		// agent is silent is on, nor that one is off for which something newer spoke.
		in.Machines = slices.Clone(in.Machines)
		in.Spend.NotRecorded = slices.Clone(in.Spend.NotRecorded)
		for i, m := range in.Machines {
			j := slices.IndexFunc(sure.Machines, func(x scaler.Machine) bool { return x.ID == m.ID })
			doubt := m.BusyWhy == scalerSilent || !m.UnknownFrom.IsZero()
			if doubt && j >= 0 && sure.Machines[j].Power == scaler.PowerNotKnown {
				in.Machines[i] = sure.Machines[j]
				// What it cost is as doubtful.
				if slices.Contains(sure.Spend.NotRecorded, m.ID) && !slices.Contains(in.Spend.NotRecorded, m.ID) {
					in.Spend.NotRecorded = append(in.Spend.NotRecorded, m.ID)
				}
			}
		}
		// How many are on goes with the states.
		sd := scaler.Decide(in)
		d.States, d.On = sd.States, sd.On
		would := in
		would.Stale = false
		// A fast read that fails or is paused holds stops between full syncs and
		// right after one for the same reason, so it is said in the same words.
		if !p.readDown() {
			would.StopsHeld = ""
		}
		wd := scaler.Decide(would)
		// A stop is missed whether the jobs are known or not.
		d.Refusals = slices.DeleteFunc(wd.Refusals, func(r scaler.Refusal) bool {
			return !r.Stop || r.Reason != scaler.QueueNotRead && r.Reason != scaler.PowerUnknown
		})
		for _, a := range wd.Actions {
			not = append(not, notDone{a, scaler.Stale})
		}
		return
	}
	may, any := couldBeDue(sure)
	if len(d.Actions) == 0 && !any {
		return
	}

	first := d.Actions
	client, login := s.scalerClient(ctx)
	readCtx, cancel := context.WithTimeout(ctx, s.scaler.readTime)
	defer cancel()
	if client != nil {
		s.readOldLists(readCtx, client, now, p, settings.Scaler, sure.AwaitingListeners())
	}
	s.newestLists(now, &p, true)
	if err = again(p); err != nil {
		return
	}
	proven, lost := map[string]bool{}, map[string]notDone{}
	triggers := func(a scaler.Action) []string {
		if a.Room != "" {
			return a.Demand
		}
		return a.Takes
	}
	isProven := func(a scaler.Action) bool {
		return a.Stop && a.Room == "" || slices.ContainsFunc(triggers(a), func(id string) bool { return proven[id] })
	}
	// Each start needs its own job. A waiting job may also be the only
	// reason an ordinary stop was withheld, even with no wake available.
	for client != nil {
		changed, n := false, 0
		ask := func(id string) (ok bool) {
			i := slices.IndexFunc(in.Demand, func(w scaler.Demand) bool { return w.ID == id })
			if i < 0 || proven[id] || failed[id] {
				return false
			}
			if s.jobSaidReady(id) {
				proven[id] = true
				return true
			}
			if !s.mayAsk(ctx) {
				unasked = true
				return false
			}
			n++
			said, _, err := s.askJob(readCtx, client, p, in.Demand[i])
			if err != nil {
				s.Log.Warn("GitHub could not say whether a job still waits", "job", id, "err", err)
				failed[id] = true
			}
			proven[id] = err == nil && said.state == jobReady
			changed = changed || !proven[id]
			return true
		}
		for _, a := range d.Actions {
			if isProven(a) {
				continue
			}
			ids := triggers(a)
			for _, id := range ids {
				if ask(id) { // one that waits is enough
					break
				}
			}
			if slices.ContainsFunc(ids, func(id string) bool { return failed[id] }) {
				lost[a.Machine] = notDone{a, refusedGitHub}
			}
		}
		// With all machines on there can be no start to prompt a job
		// read. A run waiting for approval should not pin the whole pool.
		if !changed && len(may) != 0 && !slices.ContainsFunc(in.Demand, func(w scaler.Demand) bool {
			return w.StopOnly && in.LongWait(w)
		}) {
			for _, w := range in.Demand {
				if !in.LongWait(w) {
					continue
				}
				// One unverified wait already holds the stop. A failed
				// read or exhausted allowance cannot release it.
				if !in.CanStart(w) || !ask(w.ID) || failed[w.ID] || proven[w.ID] {
					break
				}
			}
		}
		if changed {
			if err = again(p); err != nil {
				return
			}
		} else if n == 0 {
			break
		}
	}
	d.Actions = slices.DeleteFunc(d.Actions, func(a scaler.Action) bool {
		if (client != nil || a.Room != "") && !isProven(a) {
			if lost[a.Machine].Machine == "" {
				lost[a.Machine] = notDone{a, refusedNotAsked}
			}
			return true
		}
		return false
	})

	decided := func(m string, stop bool) bool {
		return slices.ContainsFunc(d.Actions, func(a scaler.Action) bool { return a.Machine == m && a.Stop == stop })
	}
	for _, id := range slices.Sorted(maps.Keys(lost)) {
		if !decided(id, lost[id].Stop) {
			not = append(not, lost[id])
		}
	}
	for _, a := range first {
		if decided(a.Machine, a.Stop) || lost[a.Machine].Machine != "" || !oldLists(p, a.Machine) {
			continue
		}
		why := refusedLists
		if login && (a.Stop && in.Settings.Stops || !a.Stop && in.Settings.Starts) {
			why = refusedLogin
		}
		not = append(not, notDone{a, why})
	}
	d.Refusals = slices.DeleteFunc(d.Refusals, func(r scaler.Refusal) bool {
		// Of a machine that is not due an old list needs no word.
		return r.Stop && r.Detail == scalerListOld && r.Reason != scaler.PowerUnknown && !may[r.Machine] ||
			slices.ContainsFunc(not, func(n notDone) bool { return n.Machine == r.Machine && n.Stop == r.Stop })
	})
	if client == nil {
		detail = notCheckedAgain
	}
	in.Incomplete = in.Incomplete || client == nil || unasked || len(failed) > 0 ||
		slices.ContainsFunc(settings.Scaler.Machines, func(m api.ScalerMachine) bool { return oldLists(p, m.MachineID) })
	return
}

// couldBeDue: whether anything could be decided now if every runner list that is
// not recent were wrong, and which machines could be stopped. in is made on
// recent lists only. A job over the wait limit may start a machine whatever a
// list says; a machine that its own agent shows idle for long enough may be
// stopped; and a start whose machine is on is over once a list shows its runner.
// A hold label or one for releases counts as last read.
func couldBeDue(in scaler.Input) (stops map[string]bool, any bool) {
	stops = map[string]bool{}
	any = slices.ContainsFunc(in.Demand, in.CanStart)
	open := map[string]bool{}
	for _, o := range in.Open {
		// One of the dry run is over at once when the real thing is on.
		if o.Failed || o.DryRun && (o.Stop && in.Settings.Stops || !o.Stop && in.Settings.Starts) {
			continue
		}
		open[o.Machine] = true
		any = any || !o.Stop && !o.DryRun && slices.ContainsFunc(in.Machines, func(m scaler.Machine) bool { return m.Listed && m.ID == o.Machine && m.Power == scaler.On })
	}
	for _, m := range in.Machines {
		if m.Listed && !open[m.ID] && !m.Draining && !m.HandsOff && m.Hold == "" && !m.Reserved && !m.AgentIdle.IsZero() && in.Now.Sub(m.AgentIdle) >= m.IdleWait(in.Settings) {
			stops[m.ID], any = true, true
		}
	}
	return stops, any
}

// scalerClient reads GitHub for the scaler, from the allowance of the queue
// read: the full sync uses up its own. nil when it may or can not; login says
// that only a person's login or token is there.
func (s *Server) scalerClient(ctx context.Context) (client *github.Client, login bool) {
	cred, ok, err := s.scalerCredential(ctx)
	if err == nil && ok {
		client, err = s.newFastClient(cred, func(int) {})
	}
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("the scaler can't read GitHub", "err", err)
		}
		return nil, false
	}
	return client, !ok && cred.Source != api.SourceAppToken
}

// recent: a list read at at may be concluded from at now.
func recent(now, at time.Time) bool { return !store.ReadTooOld(at, now, scalerListAge) }

// newestLists puts what the scaler read of GitHub's runners over the stored
// lists, where it is newer. With strict every list older than scalerListAge is
// marked old, and nothing is concluded from it.
func (s *Server) newestLists(now time.Time, p *waitPicture, strict bool) {
	p.listing.lists = maps.Clone(p.listing.lists)
	s.scaler.listsMu.Lock()
	for scope, l := range s.scaler.lists {
		select {
		case <-l.done:
			// One stored before the clock was set back is not newer.
			if at := p.listing.lists[scope].at; l.err == nil && recent(now, l.at) && (l.at.After(at) || l.checked && l.at.Equal(at) || store.Ahead(at, now)) {
				p.useList(scope, l.runners, l.at)
				read := p.listing.lists[scope]
				read.checked = l.checked
				p.listing.lists[scope] = read
			}
		default:
		}
	}
	s.scaler.listsMu.Unlock()
	if !strict {
		return
	}
	for scope, l := range p.listing.lists {
		l.old = !recent(now, l.at)
		p.listing.lists[scope] = l
	}
	p.listing.noAgent = slices.Clone(p.listing.noAgent)
	for i := range p.listing.noAgent {
		r := &p.listing.noAgent[i]
		r.old = !recent(now, r.at)
	}
}

// useList replaces what p says of the runners in scope.
func (p *waitPicture) useList(scope string, list []runnerNow, at time.Time) {
	was := p.listing.lists[scope]
	// The list has no groups: whom they allow is as the full sync last read it.
	read := listRead{at: at, fresh: true, noAccess: !strings.Contains(scope, "/") && (was.noAccess || !was.fresh)}
	if p.listing.lists == nil {
		p.listing.lists = map[string]listRead{}
	}
	p.listing.lists[scope] = read
	for _, m := range p.machines {
		for i := range m.runners {
			r := &m.runners[i]
			if strings.ToLower(r.scope) != scope {
				continue
			}
			at := slices.IndexFunc(list, func(n runnerNow) bool {
				return r.githubID != 0 && n.id == r.githubID || r.githubID == 0 && strings.EqualFold(n.name, r.name)
			})
			r.listed = at >= 0
			// Two runners of an organization can share a name: one listed by its own
			// id is itself.
			r.renamed = !r.listed && r.githubID != 0 && slices.ContainsFunc(list, func(n runnerNow) bool { return strings.EqualFold(n.name, r.name) })
			if r.listed {
				r.ghOnline, r.ghBusy, r.labels, r.unknown = list[at].online, list[at].busy, list[at].labels, ""
			}
		}
	}
	var others []listedRunner
	for _, r := range p.listing.noAgent {
		if strings.ToLower(r.scope) == scope {
			i := slices.IndexFunc(list, func(n runnerNow) bool { return n.id == r.id && n.online })
			if i < 0 {
				continue
			}
			r.busy, r.labels, r.listRead = list[i].busy, list[i].labels, read
		}
		others = append(others, r)
	}
	p.listing.noAgent = others
}

// oldLists: a runner of the machine is on a list that is too old.
func oldLists(p waitPicture, id string) bool {
	return slices.ContainsFunc(p.machines, func(m routeMachine) bool {
		return m.row.ID == id && slices.ContainsFunc(m.runners, func(r routeRunner) bool { return p.listing.lists[strings.ToLower(r.scope)].old })
	})
}

// readOldLists refreshes old lists together. Only a confirmed shared
// start awaiting its listener can need an earlier checked read. Failed
// requests retain the full scalerListAge backoff.
func (s *Server) readOldLists(ctx context.Context, client *github.Client, now time.Time, p waitPicture, set api.ScalerSettings, awaiting map[string]bool) {
	// An early release needs stricter evidence than a routine sync.
	// Share one checked read per scope while a confirmed shared start
	// has a current agent but lacks its route.
	checked := map[string]bool{}
	for _, m := range p.machines {
		if awaiting[m.row.ID] {
			for _, r := range m.runners {
				checked[strings.ToLower(r.scope)] = true
			}
		}
	}
	reads := map[string]*sharedList{}
	for _, m := range p.machines {
		if !slices.ContainsFunc(set.Machines, func(c api.ScalerMachine) bool { return c.MachineID == m.row.ID }) {
			continue
		}
		for _, r := range m.runners {
			scope := strings.ToLower(r.scope)
			list := p.listing.lists[scope]
			at := s.Now()
			due := checked[scope] && (!list.checked || at.Sub(list.at) >= time.Minute)
			if scope == "" || reads[scope] != nil || !due && recent(now, list.at) {
				continue
			}
			paused, successful := s.triedList(scope, at)
			// A sync can contradict the first observation but cannot
			// replace it. A failed or incomplete checked read resets it.
			list.deferred = checked[scope] && !list.checked && successful
			if !paused {
				list.checked = false
				reads[scope] = s.sharedList(client, scope, now, checked[scope])
			}
			p.listing.lists[scope] = list
		}
	}
	for scope, l := range reads {
		select {
		case <-l.done:
			if l.err != nil {
				s.Log.Warn("GitHub's runners could not be read for a decision", "scope", scope, "err", l.err)
			}
		case <-ctx.Done():
			return
		}
	}
}

// triedList distinguishes the minute after a successful check from the
// longer failure backoff, even after a routine repo read replaced the list.
func (s *Server) triedList(scope string, now time.Time) (paused, successful bool) {
	s.scaler.listsMu.Lock()
	defer s.scaler.listsMu.Unlock()
	l := s.scaler.lists[scope]
	for ; l != nil; l = l.previousChecked {
		select {
		case <-l.done:
			if l.err != nil && recent(now, l.at) {
				return true, false
			}
			if l.checked && l.err == nil && !l.at.After(now) && now.Sub(l.at) < time.Minute {
				return true, true
			}
		default:
			// sharedList can join a matching read in flight.
		}
	}
	return false, false
}

// jobState is what GitHub says of a waiting job when asked for it alone.
type jobState int

const (
	jobGone  jobState = iota // over, or it asks for something else
	jobHeld                  // its run waits as a whole for a concurrency group or an approval
	jobReady                 // it can be given to a runner right now
	jobTaken                 // like jobGone, and a runner has it
)

// jobSaid is what GitHub said of a job. One that is gone or taken is no demand until it is
// on a list that was read later; one that is held only starts nothing until
// then, and still holds back the one machine it needs. That it is ready serves
// decisions for scalerAskAge.
type jobSaid struct {
	at       time.Time
	state    jobState
	got      time.Time // when the answer was there
	requires string
	held     heldRunWhy // why it is ready although its run is held
}

// jobSaidReady: GitHub said within scalerAskAge that the job waits.
func (s *Server) jobSaidReady(id string) bool {
	n, _ := strconv.ParseInt(id, 10, 64)
	a, ok := s.jobsSaid()[n]
	age := s.Now().Sub(a.at)
	return ok && a.state == jobReady && age >= 0 && age < scalerAskAge
}

// mayAsk counts one more job that a decision asks for, unless scalerAsks were
// asked for in the last scalerAskAge, or the hour has no room for it. The
// allowance is shared with the read of the queue (queueLimit). The last check
// before a start asks in any case.
func (s *Server) mayAsk(ctx context.Context) bool {
	share, err := s.askShare(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not read what is left of GitHub's allowance: no job is asked for", "err", err)
		}
		return false
	}
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	now := s.Now()
	s.scaler.asks = slices.DeleteFunc(s.scaler.asks, func(at time.Time) bool { return now.Sub(at) >= budgetWindow || at.After(now) })
	lately := 0
	for _, at := range s.scaler.asks {
		if now.Sub(at) < scalerAskAge {
			lately++
		}
	}
	if lately >= scalerAsks || (len(s.scaler.asks)+1)*requestsPerAsk > share {
		return false
	}
	s.scaler.asks = append(s.scaler.asks, now)
	return true
}

// scalerReserve is what the queue read leaves of limit, its hourly cap, for
// decisions and for the reads of a hold (fastSpare): 300 of 3,000, enough for 20
// starts whose jobs are asked for and checked again, and for 100 jobs in vain.
// Only a real start or stop needs it: while there is none, nothing is taken from
// the queue read.
func scalerReserve(cred pollCredential, set api.ScalerSettings, limit int) int {
	if set.Mode == api.ScalerOff || !set.StartEnabled && !set.StopEnabled || cred.Source != api.SourceAppToken {
		return 0
	}
	return limit / scalerAskPart
}

// askShare is how many requests an hour decisions may make for jobs: one part in
// scalerAskPart of what the queue read and the scaler have together, and none
// when that, or GitHub's own allowance, is used up. While nothing is reserved for
// them (scalerReserve) they leave that part to the queue read.
func (s *Server) askShare(ctx context.Context) (int, error) {
	cred, err := s.pollingCredential(ctx)
	if err != nil {
		return 0, err
	}
	limit, err := s.hourlyLimit(ctx, cred)
	if err != nil {
		return 0, err
	}
	b, err := s.readGitHubBudget(ctx, cred.BudgetKey)
	if err != nil {
		return 0, err
	}
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return 0, err
	}
	limit, now := cred.queueLimit(limit), s.Now()
	share := limit / scalerAskPart
	spare := share - scalerReserve(cred, set, limit)
	if b.fastUsed(now)+requestsPerAsk > limit-spare {
		return 0, nil
	}
	if left := b.Reset.Sub(now); b.Remaining != nil && left > 0 &&
		*b.Remaining-requestsPerAsk < cred.queueFloor()+int(float64(spare)*min(left, budgetWindow).Hours()) {
		return 0, nil
	}
	return share, nil
}

// askJob asks GitHub for w, and remembers what it said.
func (s *Server) askJob(ctx context.Context, client *github.Client, p waitPicture, w scaler.Demand) (jobSaid, store.ScalerTrigger, error) {
	id, _ := strconv.ParseInt(w.ID, 10, 64)
	var job store.ScalerTrigger
	for _, j := range p.queued {
		if j.ID == id {
			job = store.ScalerTrigger{ID: j.ID, Repo: j.Repo, Labels: j.Labels}
			break
		}
	}
	at := s.Now()
	state, held, err := s.jobWaits(ctx, client, job.Repo, id, w.Requires)
	if err != nil {
		return jobSaid{}, job, err
	}
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	maps.DeleteFunc(s.scaler.said, func(_ int64, a jobSaid) bool { return at.Sub(a.at) > waitingHorizon })
	said := jobSaid{at, state, s.Now(), w.Requires, held}
	s.scaler.said[id] = said
	return said, job, nil
}

// jobsSaid is what askJob remembers.
func (s *Server) jobsSaid() map[int64]jobSaid {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	return maps.Clone(s.scaler.said)
}
