//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// lost: machine 1's agent is silent and GitHub's list lacks its runner, so
// nobody can say whether it is on.
func (l *liveFixture) lost() {
	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = false, "", true })
}

// missed is how often a missed stop of machine 1 is recorded.
func (l *liveFixture) missed() (n int) {
	for _, r := range l.rows() {
		if strings.HasPrefix(r, "stop 1 power_unknown") {
			n++
		}
	}
	return n
}

func (l *liveFixture) wantMissed(when string, rows, alerts int) {
	l.t.Helper()
	card, att := l.alertsOf(scaler.PowerUnknown)
	if n := l.missed(); n != rows || len(card) != alerts || len(att) != alerts {
		l.t.Errorf("%s: %d rows, card %q, attention %q, want %d and %d", when, n, card, att, rows, alerts)
	}
}

func (l *liveFixture) minutes(n int) {
	l.t.Helper()
	for range n {
		l.minute()
	}
}

// The stop is recorded once and an alarm names the machine, also when it is
// marked as stopped on purpose. Time alone never stops it.
func TestMissedStop(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.minute()
	l.lost()
	l.exec(`UPDATE machines SET stopped_at = ?, stopped_by = 'user' WHERE id = ?`, l.e.now().Unix(), l.id[0])
	l.minutes(9)
	l.wantMissed("before the time is over", 0, 0)
	l.minutes(4)
	l.wantMissed("after it", 1, 1)
	card, att := l.alertsOf(scaler.PowerUnknown)
	for _, text := range append(card, att...) {
		for _, part := range []string{"build-1 ", "may still be running and costing money", "Not stopped", "power unknown for 12 minutes (runner not listed)."} {
			if !strings.Contains(text, part) {
				t.Errorf("%q lacks %q", text, part)
			}
		}
	}
	if l.e.srv = l.restart(); l.e.srv != nil {
		l.holdsAtOnce()
	}
	l.minutes(2)
	l.wantMissed("after a restart", 1, 1)

	// Another reason is no other stop.
	l.job("in_progress", "build-1-a", time.Minute)
	l.minutes(2)
	l.wantMissed("another detail", 1, 1)
	l.exec(`UPDATE jobs SET status = 'completed'`)

	l.e.advance(24 * time.Hour)
	l.renewTestToken()
	l.minutes(2)
	l.wantMissed("a day later", 1, 1)
	l.wantSent()

	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = true, "build-1-a", false })
	l.minutes(2)
	l.wantMissed("it reports again", 1, 0)
}

// A runner that GitHub shows online for a moment hides nothing.
func TestMissedStopComesAndGoes(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.minute()
	l.lost()
	for range 4 {
		l.minutes(2)
		l.hub(func() { l.names[0], l.gh.gone[101] = "build-1-a", false })
		l.minute()
		l.lost()
	}
	l.minutes(2)
	if card, _ := l.alertsOf(scaler.PowerUnknown); len(card) != 1 {
		t.Errorf("silent all the time: %q", card)
	}
	l.hub(func() { l.names[0], l.gh.gone[101] = "build-1-a", false })
	l.minute()
	if card, _ := l.alertsOf("cant_read"); len(card) != 1 {
		t.Errorf("a list shows its runner online: %q", card)
	}
}

// A machine that was seen off stays off while GitHub only has nothing to say.
func TestSeenOffIsNoMissedStop(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.off(0)
	l.minutes(3)
	if got := l.state(0); got != "off" {
		t.Fatalf("state %s", got)
	}
	l.lost()
	l.minutes(15)
	if got := l.state(0); got != "power_unknown" {
		t.Errorf("state %s", got)
	}
	l.wantMissed("it was off", 0, 0)

	// Somebody turned it on, and only GitHub saw it.
	l.hub(func() { l.names[0], l.runner[0].Online, l.gh.gone[101] = "build-1-a", true, false })
	l.minutes(2)
	l.lost()
	l.minutes(9)
	l.wantMissed("seen on since, too early", 0, 0)
	l.minutes(4)
	l.wantMissed("seen on since", 1, 1)
}

// It was seen off. Somebody turned it on, its agent is dead, and no list had its
// runner online: only a job that is over by now says that it was on.
func TestSeenOffThenAShortJob(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	done := func(began, ended time.Duration) {
		now, id := l.e.now(), l.job("completed", "build-1-a", began)
		l.exec(`UPDATE jobs SET started_at = ?, completed_at = ? WHERE id = ?`, now.Add(-began).Unix(), now.Add(-ended).Unix(), id)
	}
	done(time.Minute, 30*time.Second)
	l.minute()
	l.off(0)
	l.minutes(3)
	l.lost()
	l.minutes(12)
	l.wantMissed("the job was before", 0, 0)

	done(40*time.Second, 10*time.Second)
	l.minutes(9)
	l.wantMissed("a job since, too early", 0, 0)
	l.minutes(4)
	l.wantMissed("a job since", 1, 1)
}

// outage is n minutes in which GitHub can't be read at all.
func (l *liveFixture) outage(n int) {
	l.t.Helper()
	for range n {
		l.e.advance(time.Minute)
		l.beat()
		l.sample()
	}
	if !l.read().Stale {
		l.t.Fatal("the jobs are known")
	}
}

// The newest that spoke for a machine counts in an outage, not the last list.
func TestSeenOffThenOnInAnOutage(t *testing.T) {
	for name, on := range map[string]func(*liveFixture){
		"a job ended": func(l *liveFixture) {
			now, id := l.e.now(), l.job("completed", "build-1-a", 40*time.Second)
			l.exec(`UPDATE jobs SET started_at = ?, completed_at = ? WHERE id = ?`, now.Add(-40*time.Second).Unix(), now.Add(-10*time.Second).Unix(), id)
		},
		"a newer list": func(l *liveFixture) {
			// The scaler read it itself. The stored list is from before that.
			old := l.e.now()
			l.on(0)
			l.up[0] = false
			l.minute()
			l.hub(func() { l.runner[0].Online = false })
			l.groups(old)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			l.agent[1], l.runner[1].Busy = true, true
			l.off(0)
			l.minutes(3)
			l.e.advance(time.Minute)
			// Old lists count for long then.
			if err := l.e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 3600); err != nil {
				t.Fatal(err)
			}
			on(l)
			l.outage(8)
			l.wantMissed("too early", 0, 0)
			l.outage(6)
			l.wantMissed("in the outage", 1, 1)
			// It counts as on, and what it cost as not known.
			if got := l.read(); got.On != 2 || !slices.Contains(got.NotRecorded, l.id[0]) {
				t.Errorf("%d on, want 2; not recorded %q", got.On, got.NotRecorded)
			}
			// Between two outages only the queue is read, and the lists stay old.
			for range 3 {
				l.pass(true)
				if l.read().Stale {
					t.Fatal("the jobs are not known")
				}
				l.wantMissed("the queue is read", 1, 1)
				l.outage(2)
				l.wantMissed("the next outage", 1, 1)
			}
			l.wantSent()
		})
	}
}

// ownList is a list that the scaler read itself, now. Nothing counts by it once
// it is over 90 seconds old.
func (l *liveFixture) ownList(online bool) {
	l.t.Helper()
	v := &sharedList{at: l.e.now(), done: make(chan struct{}), runners: []runnerNow{
		{id: 101, name: "build-1-a", online: online, labels: sizeS},
		{id: 102, name: l.names[1], online: l.runner[1].Online, busy: l.runner[1].Busy, labels: l.labels[1]},
	}}
	close(v.done)
	s := &l.e.srv.scaler
	s.listsMu.Lock()
	s.lists[strings.ToLower(l.scope())] = v
	s.listsMu.Unlock()
}

// The scaler's own list showed it off after a job had ended there. Once that list
// is too old, the stored one from before the job takes nothing of it back.
func TestSeenOffByAListThatIsTooOldNow(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.off(0)
	l.minutes(3)
	if err := l.e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 3600); err != nil {
		t.Fatal(err)
	}
	l.e.advance(time.Minute)
	l.beat()
	now, id := l.e.now(), l.job("completed", "build-1-a", 40*time.Second)
	l.exec(`UPDATE jobs SET started_at = ?, completed_at = ? WHERE id = ?`, now.Add(-40*time.Second).Unix(), now.Add(-10*time.Second).Unix(), id)
	l.ownList(false)
	l.pass(true)
	if off := l.last().OffAt[l.id[0]]; !off.Equal(now) {
		t.Fatalf("seen off at %v, want %v", off, now)
	}
	for range 13 {
		l.pass(true)
		if last := l.last(); last.OffAt[l.id[0]].Before(now) || !last.PowerUnknown[l.id[0]].IsZero() {
			t.Fatalf("seen off at %v, unknown since %v", last.OffAt[l.id[0]], last.PowerUnknown[l.id[0]])
		}
	}
	l.wantMissed("it is off", 0, 0)
}

// The scaler stopped it. Later somebody turned it on, its agent is dead, and only
// a list that is too old by now had its runner online: Azure's word is from before
// that and hides nothing.
func TestOnlineSinceAzureSaidOff(t *testing.T) {
	l := idling(t)
	old := l.e.now()
	l.untilSent("deallocate 1")
	l.off(0)
	l.minutes(8)
	if got := l.state(0); got != "off" {
		t.Fatalf("state %s", got)
	}
	if err := l.e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 3600); err != nil {
		t.Fatal(err)
	}
	l.e.advance(time.Second)
	l.groups(old)
	l.ownList(true)
	l.decideNow()
	if got := l.state(0); got == "off" {
		t.Fatalf("state %s with its runner online", got)
	}
	l.outage(9)
	l.wantMissed("too early", 0, 0)
	l.outage(5)
	l.wantMissed("in the outage", 1, 1)
	if got := l.read(); !slices.Contains(got.NotRecorded, l.id[0]) {
		t.Errorf("not recorded %q", got.NotRecorded)
	}
	l.pass(true)
	l.wantMissed("the queue is read", 1, 1)
}

// It reported while nothing was decided, and is silent again for so long that
// the first decision has another missed stop.
func TestAnotherMissedStop(t *testing.T) {
	for name, online := range map[string]bool{"not listed": false, "GitHub has it online at first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			l.agent[1], l.runner[1].Busy = true, true
			l.minute()
			l.lost()
			l.minutes(13)
			l.wantMissed("the first", 1, 1)
			l.up[0] = true
			l.e.advance(time.Minute)
			l.beat()
			l.up[0] = false
			l.e.advance(12 * time.Minute)
			if online {
				l.hub(func() { l.names[0], l.gh.gone[101] = "build-1-a", false })
				l.minute()
				l.lost()
			}
			l.minute()
			l.wantMissed("the second", 2, 1)
		})
	}
}

// GitHub can't be read at all. The jobs are not known then, but a machine that
// may be on is named all the same, and one that was seen off is not.
func TestMissedStopInAnOutage(t *testing.T) {
	l := newLiveFixture(t)
	l.off(1)
	l.minutes(3)
	l.up[0] = false
	outage := l.outage
	outage(9)
	l.wantMissed("too early", 0, 0)
	outage(5)
	l.wantMissed("in the outage", 1, 1)
	for _, r := range l.rows() {
		if strings.HasPrefix(r, "stop 2") {
			t.Errorf("seen off before: %q", r)
		}
	}
	// One alert names it all the time, whichever fits.
	named := func(when string) {
		t.Helper()
		power, _ := l.alertsOf(scaler.PowerUnknown)
		read, _ := l.alertsOf("cant_read")
		if len(power)+len(read) != 1 {
			t.Errorf("%s: alerts %q and %q, want one", when, power, read)
		}
	}
	for range 3 { // it is online there each time GitHub can be read
		l.minute()
		named("GitHub is back for a moment")
		outage(3)
		named("the next outage")
	}
	l.wantMissed("GitHub comes and goes", 1, 1)
	l.lost()
	l.minutes(2)
	l.wantMissed("GitHub is back", 1, 1)
	outage(3)
	l.wantMissed("another outage", 1, 1)
	inForce := func() (n int) {
		for _, r := range l.read().Refusals {
			if r.MachineID == l.id[0] && r.Action == "stop" {
				n++
			}
		}
		return n
	}
	if n := inForce(); n != 1 {
		t.Errorf("another outage: %d refusals, want 1", n)
	}
	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = true, "build-1-a", false })
	outage(1)
	l.wantMissed("it reports in the outage", 1, 0)
	if n := inForce(); n != 0 {
		t.Errorf("it reports in the outage: %d refusals, want none", n)
	}
	l.wantSent()
}

// One that was dropped right before it was sent is recorded at the next
// decision, not after ten minutes.
func TestDroppedStopIsRecorded(t *testing.T) {
	l := idling(t)
	l.dropStop()
	l.minute()
	l.wantSent()
	l.wantMissed("dropped", 1, 0)
	l.minutes(5)
	l.wantMissed("later", 1, 0)
}

// Its stop was dropped as of unknown power, and it is on again. The next try waits
// for its turn over several decisions. That is one row, not one for each decision,
// also when one still found the machine silent and others found it not due.
func TestDroppedStopThenOnAgain(t *testing.T) {
	for name, silent := range map[string]int{"at once": 0, "after a decision": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := idling(t)
			l.set(func(s *api.ScalerSettings) { l.setUp(s); s.StopEnabled, s.StartEnabled, s.IdleS = true, true, 120 })
			l.dropStop()
			c := &l.e.srv.scaler
			key := refusedKey{l.id[0], true}
			l.minutes(silent)
			l.wantMissed("silent", silent, 0)
			l.back()
			for range cap(c.stops) { // other stops have every turn
				c.stops <- struct{}{}
			}
			defer func() {
				for range cap(c.stops) {
					<-c.stops
				}
				l.e.srv.Wait()
			}()
			due := false
			for range 5 {
				l.scalerFixture.minute()
				c.actMu.Lock()
				_, stands := c.refused[key]
				due = due || stands && c.acting[l.id[0]]
				c.actMu.Unlock()
			}
			if !due {
				t.Error("it was not due while the refusal stood")
			}
			l.wantMissed("on again", 1, 0)
			l.wantSent()
		})
	}
}

// dropStop goes on until a stop of machine 1 is tried and dropped, as its power
// is unknown by then.
func (l *liveFixture) dropStop() {
	l.t.Helper()
	tried := false
	l.az.set(func() {
		l.az.during = func(string) {
			if !tried {
				tried = true
				l.lost()
				l.e.advance(31 * time.Second)
			}
		}
	})
	for range 10 {
		if l.minute(); tried {
			break
		}
	}
	c := &l.e.srv.scaler
	c.actMu.Lock()
	defer c.actMu.Unlock()
	if why := c.refused[refusedKey{l.id[0], true}].why.Reason; why != scaler.PowerUnknown {
		l.t.Fatalf("the stop was refused as %q", why)
	}
}

// back: machine 1 reports again, and GitHub has its runner online.
func (l *liveFixture) back() {
	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = true, "build-1-a", false })
}

// soon is a decision d later.
func (l *liveFixture) soon(d time.Duration) {
	l.t.Helper()
	l.e.advance(d)
	l.beat()
	l.sync()
	l.sample()
	l.e.srv.Wait()
}

// Its stop was dropped, it reported, and it went silent again while the refusal of
// that try still stood. That is no other stop, so it is still one row. When the new
// silence lasts, that is another missed stop.
func TestDroppedStopThenSilentAgain(t *testing.T) {
	l := idling(t)
	l.dropStop()
	l.soon(5 * time.Second)
	l.wantMissed("dropped", 1, 0)
	before := l.unknownFrom()
	l.back()
	l.soon(5 * time.Second)
	if from := l.unknownFrom(); !from.IsZero() {
		t.Fatalf("it reports, but is unknown since %s", from)
	}
	l.lost()
	l.soon(35 * time.Second)
	if from := l.unknownFrom(); !from.After(before) {
		t.Fatalf("silent again, but unknown since %s, before since %s", from, before)
	}
	if !stopMissed(l.last(), l.id[0]) {
		t.Fatal("the refusal of the try doesn't stand any more")
	}
	l.wantMissed("silent again", 1, 0)
	l.minutes(8)
	l.wantMissed("not long enough", 1, 0)
	l.minutes(4)
	l.wantMissed("another silence", 2, 1)
	l.minutes(3)
	l.wantMissed("and it goes on", 2, 1)
	l.wantSent()
}

// Another try that is dropped too is another missed stop.
func TestDroppedStopTwice(t *testing.T) {
	l := idling(t)
	l.set(func(s *api.ScalerSettings) { l.setUp(s); s.StopEnabled, s.StartEnabled, s.IdleS = true, true, 120 })
	l.dropStop()
	l.minute()
	l.wantMissed("the first", 1, 0)
	l.back()
	l.dropStop()
	l.minute()
	l.wantMissed("the second", 2, 0)
	l.minutes(3)
	l.wantMissed("later", 2, 0)
	l.wantSent()
}

// The server is started again right after a stop was dropped, before a decision
// recorded that: the time is kept, so it is recorded when that is over, once.
func TestDroppedStopThenARestart(t *testing.T) {
	l := idling(t)
	l.dropStop()
	l.e.srv = l.restart()
	l.holdsAtOnce()
	l.minutes(14)
	l.wantMissed("after the restart", 1, 1)
	l.minutes(3)
	l.wantMissed("and it goes on", 1, 1)
	l.wantSent()
}

// The jobs can't be read right after a stop was dropped. It is recorded then too.
func TestDroppedStopThenAnOutage(t *testing.T) {
	l := idling(t)
	l.dropStop()
	l.outage(2)
	l.wantMissed("in the outage", 1, 0)
	l.outage(12)
	l.wantMissed("it goes on", 1, 1)
	l.minutes(2)
	l.wantMissed("GitHub is back", 1, 1)
	l.wantSent()
}

// A try that ends while a decision is made counts at the next one: the decision
// has the older one with its own detail, and doesn't mark the newer one as recorded.
func TestDroppedStopDuringADecision(t *testing.T) {
	l := idling(t)
	s, key := l.e.srv, refusedKey{l.id[0], true}
	drop := func(detail string) {
		s.setRefused(api.ScalerAction{MachineID: key.machine, Action: "stop"}, scaler.Refusal{Machine: key.machine, Stop: true, Reason: scaler.PowerUnknown, Detail: detail})
	}
	drop(scalerListOld)
	refused := s.refusedTries(&scaler.Input{Settings: scaler.Settings{Stops: true}}, l.e.now())
	l.e.advance(time.Second)
	drop(scalerNotListed)
	now := refusedNow(refused, []scaler.Action{{Machine: key.machine, Stop: true}})
	if len(now) != 1 || now[0].Detail != scalerListOld {
		t.Errorf("the decision has %+v", now)
	}
	s.stopsTold(map[string]refusedTry{key.machine: refused[key]})
	if r := s.scaler.refused[key]; r.told || r.why.Detail != scalerNotListed {
		t.Errorf("the newer try is %+v", r)
	}
}

func (l *liveFixture) last() (last scalerLast) {
	l.t.Helper()
	if _, err := l.e.st.ScalerState(l.t.Context(), &last); err != nil {
		l.t.Fatal(err)
	}
	return last
}

func (l *liveFixture) unknownFrom() time.Time { return l.last().PowerUnknown[l.id[0]] }

// Draining: a person knows about it.
func TestMissedStopOfADrainedMachine(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	if _, err := l.e.st.SetDrain(t.Context(), l.id[0], api.UntilUndrain, store.DrainActor{Actor: "admin"}, l.e.now(), false); err != nil {
		t.Fatal(err)
	}
	l.minute()
	l.lost()
	l.minutes(13)
	l.wantMissed("draining", 0, 0)
	if !slices.Contains(l.rows(), "stop 1 draining") {
		t.Errorf("rows %q", l.rows())
	}
}

// Each cause has its own detail. With stops off there is a record and no alarm.
func TestMissedStopDetails(t *testing.T) {
	for want, lose := range map[string]func(*liveFixture){
		scalerRefused: func(l *liveFixture) {
			l.lost()
			l.exec(`UPDATE machines SET rejected_reason = 'agent_too_old', rejected_since = ?1, rejected_last_at = ?1 + 55 WHERE id = ?2`, l.e.now().Unix(), l.id[0])
		},
		scalerNoRunners: func(l *liveFixture) {
			l.lost()
			l.exec(`DELETE FROM runners WHERE machine_id = ?`, l.id[0])
		},
		scalerJobRuns: func(l *liveFixture) {
			if l.up[0] {
				l.off(0)
				l.job("in_progress", "build-1-a", time.Minute)
			}
		},
		scalerNeverIdle: func(l *liveFixture) {
			if l.up[0] {
				l.agent[0] = true
				l.beat()
				l.off(0)
			}
		},
		scalerNotListed: (*liveFixture).lost,
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			l.live(false, true)
			l.agent[1], l.runner[1].Busy = true, true
			l.minute()
			for range 23 { // cant_read would come ten minutes after the record
				lose(l)
				l.minute()
			}
			if rows := l.rows(); !slices.Contains(rows, "stop 1 power_unknown "+want) {
				t.Errorf("rows %q", rows)
			}
			for _, code := range []string{scaler.PowerUnknown, "cant_read"} {
				if card, _ := l.alertsOf(code); len(card) != 0 {
					t.Errorf("stops are off: %q", card)
				}
			}
		})
	}
}

// Only the list is old, and a job waits, so that the lists count strictly.
func TestMissedStopOldList(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.agent[1], f.runner[1].Busy = true, true
	old := f.e.now().Add(-time.Second)
	f.job("queued", "", time.Hour)
	for range 13 {
		f.e.advance(time.Minute)
		f.beat()
		f.sync()
		f.groups(old)
		f.sample()
	}
	if rows := f.rows(); !slices.Contains(rows, "stop 1 power_unknown list_old") {
		t.Errorf("rows %q", rows)
	}
}

func TestPowerSince(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	at := func(v time.Time) map[string]time.Time { return map[string]time.Time{"m": v} }
	offAt := func(list time.Time) scaler.Machine {
		return scaler.Machine{Power: scaler.Off, Slots: []scaler.Slot{{ListAt: now}, {ListAt: list}}}
	}
	called := func(m scaler.Machine, at time.Time) scaler.Machine { m.AgentAt = at; return m }
	idleFrom := func(m scaler.Machine, at time.Time) scaler.Machine { m.IdleFrom = at; return m }
	for name, c := range map[string]struct {
		m            scaler.Machine
		last         scalerLast
		known        scaler.Known
		unknown, off time.Time
		missed       bool // it goes on
	}{
		"new":                       {unknown: now},
		"goes on":                   {last: scalerLast{PowerUnknown: at(ago(time.Hour))}, unknown: ago(time.Hour)},
		"the clock was set back":    {last: scalerLast{PowerUnknown: at(now.Add(time.Hour))}, unknown: now},
		"it reported in a gap":      {m: scaler.Machine{AgentAt: ago(time.Minute), ReportAt: ago(time.Minute)}, last: scalerLast{At: ago(47 * time.Hour), PowerUnknown: at(ago(48 * time.Hour)), MissedFrom: at(ago(48 * time.Hour))}, unknown: ago(time.Minute)},
		"it reported, no gap":       {m: scaler.Machine{AgentAt: ago(2 * time.Minute), ReportAt: ago(2 * time.Minute)}, last: scalerLast{At: ago(time.Minute), PowerUnknown: at(ago(time.Hour)), MissedFrom: at(ago(time.Hour))}, unknown: ago(time.Hour), missed: true},
		"it was refused in a gap":   {m: scaler.Machine{AgentAt: ago(4 * time.Minute), ReportAt: ago(2 * time.Hour)}, last: scalerLast{At: ago(6 * time.Minute), PowerUnknown: at(ago(time.Hour)), MissedFrom: at(ago(time.Hour))}, unknown: ago(time.Hour), missed: true},
		"on and silent":             {m: scaler.Machine{Power: scaler.On, BusyWhy: scalerSilent}, last: scalerLast{PowerUnknown: at(ago(time.Hour))}, unknown: ago(time.Hour)},
		"on":                        {m: scaler.Machine{Power: scaler.On}, last: scalerLast{PowerUnknown: at(ago(time.Hour))}},
		"on, it reported in a gap":  {m: scaler.Machine{Power: scaler.On, BusyWhy: scalerSilent, AgentAt: ago(time.Minute), ReportAt: ago(time.Minute)}, last: scalerLast{At: ago(47 * time.Hour), PowerUnknown: at(ago(48 * time.Hour)), MissedFrom: at(ago(48 * time.Hour))}, unknown: ago(time.Minute)},
		"off":                       {m: offAt(ago(time.Minute)), last: scalerLast{PowerUnknown: at(ago(time.Hour))}, off: ago(time.Minute)},
		"off, says the cloud":       {m: offAt(ago(time.Hour)), known: scaler.Known{Off: ago(time.Minute)}, off: ago(time.Minute)},
		"off, by an older list":     {m: offAt(ago(2 * time.Hour)), last: scalerLast{PowerUnknown: at(ago(time.Hour))}, unknown: ago(time.Hour)},
		"off by an older list, gap": {m: scaler.Machine{Power: scaler.Off, Slots: []scaler.Slot{{ListAt: ago(2 * time.Hour)}}, AgentAt: ago(time.Minute), ReportAt: ago(time.Minute)}, last: scalerLast{At: ago(47 * time.Hour), PowerUnknown: at(ago(48 * time.Hour)), MissedFrom: at(ago(48 * time.Hour))}, unknown: ago(time.Minute)},
		"off by a newer list, gap":  {m: scaler.Machine{Power: scaler.Off, Slots: []scaler.Slot{{ListAt: now}}, AgentAt: ago(time.Minute), ReportAt: ago(time.Minute)}, last: scalerLast{At: ago(47 * time.Hour), PowerUnknown: at(ago(48 * time.Hour)), MissedFrom: at(ago(48 * time.Hour))}, off: now},
		"a newer list had it on":    {m: offAt(ago(2 * time.Minute)), last: scalerLast{At: ago(time.Minute), OnlineAt: at(ago(time.Minute))}, unknown: now},
		"its agent was on after it": {m: called(offAt(ago(2*time.Minute)), ago(3*time.Minute)), last: scalerLast{At: ago(time.Minute), OnSince: at(ago(time.Hour)), OnlineAt: at(ago(4 * time.Minute))}, off: ago(2 * time.Minute)},
		"a list from the future":    {m: offAt(ago(2 * time.Minute)), last: scalerLast{At: ago(time.Minute), OnlineAt: at(now.Add(time.Hour))}, off: ago(2 * time.Minute)},
		"off, but just started":     {m: offAt(ago(time.Minute)), known: scaler.Known{Started: ago(2 * time.Minute)}},
		"off, started long ago":     {m: called(offAt(ago(time.Minute)), ago(time.Hour)), known: scaler.Known{Started: ago(2 * time.Hour)}, off: ago(time.Minute)},
		"off, by a newer list":      {m: offAt(ago(3 * time.Minute)), last: scalerLast{At: ago(time.Minute), OffAt: at(ago(2 * time.Minute))}, off: ago(2 * time.Minute)},
		"off, a job before that":    {m: idleFrom(offAt(ago(3*time.Minute)), ago(150*time.Second)), last: scalerLast{At: ago(time.Minute), OffAt: at(ago(2 * time.Minute))}, off: ago(2 * time.Minute)},
		"off, a job after that":     {m: idleFrom(offAt(ago(3*time.Minute)), ago(90*time.Second)), last: scalerLast{At: ago(time.Minute), OffAt: at(ago(2 * time.Minute))}, unknown: now},
		"off, clock set back":       {m: offAt(ago(3 * time.Minute)), last: scalerLast{OffAt: at(now.Add(time.Hour))}, off: ago(3 * time.Minute)},
		"seen off":                  {m: scaler.Machine{BusyWhy: scalerListOld}, last: scalerLast{OffAt: at(ago(time.Hour))}, off: ago(time.Hour)},
		"seen off, a job since":     {m: scaler.Machine{BusyWhy: scalerJobRuns}, last: scalerLast{OffAt: at(ago(time.Hour))}, unknown: now},
		"seen off, a call since":    {m: scaler.Machine{BusyWhy: scalerListOld, AgentAt: ago(time.Minute)}, last: scalerLast{OffAt: at(ago(time.Hour))}, unknown: now},
		"seen off, online since":    {m: scaler.Machine{BusyWhy: scalerListOld, OnlineAt: ago(time.Minute)}, last: scalerLast{OffAt: at(ago(time.Hour))}, unknown: now},
		"seen off, started since":   {m: scaler.Machine{BusyWhy: scalerListOld}, last: scalerLast{OffAt: at(ago(time.Hour))}, known: scaler.Known{Started: ago(time.Minute)}, unknown: now},
		"seen off, clock set back":  {m: scaler.Machine{BusyWhy: scalerListOld}, last: scalerLast{OffAt: at(now.Add(time.Hour))}, unknown: now},
		"seen off, started earlier": {m: scaler.Machine{BusyWhy: scalerNotListed}, last: scalerLast{OffAt: at(ago(time.Hour))}, known: scaler.Known{Off: ago(90 * time.Minute), Started: ago(2 * time.Hour)}, off: ago(time.Hour)},
	} {
		c.m.ID, c.m.Listed = "m", true
		in := scaler.Input{Machines: []scaler.Machine{c.m}, Known: map[string]scaler.Known{"m": c.known}}
		powerSince(&in, c.last, now)
		if got := in.Machines[0]; !got.UnknownFrom.Equal(c.unknown) || !got.OffAt.Equal(c.off) || got.StopMissed != c.missed {
			t.Errorf("%s: unknown from %v, off at %v, missed %v", name, got.UnknownFrom, got.OffAt, got.StopMissed)
		}
		if got := in.Machines[0]; !c.unknown.IsZero() && got.Power == scaler.Off {
			t.Errorf("%s: it counts as off", name)
		}
	}
}

// The scaler starts a machine that never comes up. That GitHub still has its
// runner offline is no proof that it is off again: start_slow names it while the
// start is open, and the time runs for when that is over.
func TestMissedStopAfterAStart(t *testing.T) {
	l := waiting(t)
	l.minute()
	l.wantSent("start 1")
	l.exec(`UPDATE jobs SET status = 'completed'`)
	l.minutes(5)
	l.lost()
	l.minutes(12)
	if card, _ := l.alertsOf("start_slow"); len(card) != 1 {
		t.Errorf("start_slow: %q", card)
	}
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
		t.Fatal(err)
	}
	if _, off := last.OffAt[l.id[0]]; off || last.PowerUnknown[l.id[0]].IsZero() {
		t.Errorf("seen off %v, unknown %v", last.OffAt, last.PowerUnknown)
	}
}
