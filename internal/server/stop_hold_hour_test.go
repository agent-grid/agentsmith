//go:build !windows

package server

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// busyHour plays what shares the requests of an App while runs keep coming: the
// poll loop, one hold after another and a start of 10 requests every 3 minutes. An
// hour of the same has just passed. A request of the poll loop takes 300 ms on the
// server's clock; those for holds and starts are made beside it and take none.
type busyHour struct {
	*testEnv
	hub    *queueHub
	key    string // of the budget
	events []hubEvent
	reset  time.Time // of GitHub's count, once an hour
	before int       // what it had counted by then

	turn     sync.Mutex  // for due: the poll loop makes several requests at once
	beside   atomic.Bool // a hold or a start makes its requests
	nextHold time.Time   // read, zero without holds
	nextAct  time.Time   // decision
	start    time.Time   // when the next one is due

	since time.Time   // of the hold
	whole int         // reads in a row
	over  []time.Time // the ends of those that are not closed
	seen  map[string]map[int64]holdRun

	stops, closed, starts int
	closing, waited       time.Duration // the longest time from a hold's end to its closing, and of a start
	most                  int           // requests that counted at once
}

// newBusyHour has runs come at load percent of the busy hour in SPEC.md §3.1: 300 of
// them with 1,500 jobs.
func newBusyHour(t *testing.T, load int, holds bool) *busyHour {
	t.Helper()
	e, _, _ := appEnv(t, false)
	e.freezeAtNoon()
	// So many requests a minute the queue read made, and the full syncs 7 besides,
	// since GitHub's hour began 35 minutes ago.
	now, pace := e.now(), min(load, 100)*45/100
	b := &busyHour{testEnv: e, hub: &queueHub{runs: map[string][]*hubRun{}, byCreated: true},
		reset: now.Add(25 * time.Minute), before: -35 * (pace + 10), nextAct: now, start: now}
	if holds {
		b.nextHold = now
	}
	b.events = b.hub.traffic(now, load*3, load*15)
	b.hub.tick = func(string) {
		if !b.beside.Load() {
			e.advance(300 * time.Millisecond)
		}
		for !e.now().Before(b.reset) {
			b.reset, b.before = b.reset.Add(time.Hour), b.hub.ok
		}
		b.hub.remaining, b.hub.reset = max(0, 5000-b.hub.ok+b.before), b.reset
	}
	ts := testutil.NewServer(t, b.hub)
	t.Cleanup(ts.Close)
	e.srv.jobs.githubBase = ts.URL
	b.set(store.SettingWatchedRepos, []string{"acme/web", "acme/api"})
	b.set(store.SettingScaler, api.ScalerSettings{Mode: api.ScalerDryRun, StartEnabled: true, StopEnabled: true})
	e.srv.renewAppToken(t.Context())
	cred, ok, err := e.srv.scalerCredential(t.Context())
	if err != nil || !ok {
		t.Fatalf("no App token: %v", err)
	}
	b.key = cred.BudgetKey
	if err := e.srv.editGitHubBudget(t.Context(), b.key, func(g *githubBudget) error {
		g.FastMinutes = map[int64]int{}
		for i := 1; i <= 60; i++ {
			g.FastMinutes[now.Add(-time.Duration(i)*time.Minute).Unix()] = pace + i%3/2*10 // a start every 3 minutes
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.hub.gate = func(string) {
		if !b.beside.Load() {
			b.due()
		}
	}
	return b
}

func (b *busyHour) set(key string, value any) {
	b.t.Helper()
	if err := b.st.PutSetting(b.t.Context(), key, value); err != nil {
		b.t.Fatal(err)
	}
}

// run is the poll loop: a fast read a minute, and after it the full sync that is due.
func (b *busyHour) run(length time.Duration) {
	b.t.Helper()
	began := b.now()
	sync := began
	for read := began; read.Sub(began) < length; read = maxTime(b.now(), read.Add(time.Minute)) {
		for ; b.now().Before(read); b.due() {
			next := minTime(read, b.nextAct)
			if !b.nextHold.IsZero() {
				next = minTime(next, b.nextHold)
			}
			b.advance(max(0, next.Sub(b.now())))
		}
		if _, err := b.srv.queueCycle(b.t.Context()); err != nil {
			b.t.Fatal(err)
		}
		if !sync.After(b.now()) {
			delay, err := b.srv.pollCycle(b.t.Context())
			if err != nil {
				b.t.Fatal(err)
			}
			sync = b.now().Add(delay)
		}
	}
	b.waited = max(b.waited, b.now().Sub(b.start))
	for _, at := range b.over {
		b.closing = max(b.closing, b.now().Sub(at))
	}
}

// due does what comes meanwhile: on GitHub, for the holds and for the starts.
func (b *busyHour) due() {
	b.turn.Lock()
	defer b.turn.Unlock()
	now := b.now()
	for len(b.events) > 0 && !b.events[0].at.After(now) {
		b.events[0].do()
		b.events = b.events[1:]
	}
	b.beside.Store(true)
	defer b.beside.Store(false)
	if !b.nextHold.IsZero() && !b.nextHold.After(now) {
		b.nextHold = now.Add(holdEvery + holdTick/2) // the loop looks every 10 s
		b.hold(now)
	}
	if !b.nextAct.After(now) {
		b.nextAct = now.Add(30 * time.Second)
		b.act(now)
	}
	g, err := b.srv.readGitHubBudget(b.t.Context(), b.key)
	if err != nil {
		b.t.Error(err)
	}
	b.most = max(b.most, g.fastUsed(now))
}

// act makes the start that is due, if it can be made: it needs a queue that was
// read, and its requests.
func (b *busyHour) act(now time.Time) {
	if b.start.After(now) {
		return
	}
	q, err := b.st.QueueRead(b.t.Context())
	if err != nil {
		b.t.Error(err)
	}
	if store.QueueStale(&q, now) {
		return
	}
	client := b.client()
	for range 10 {
		if client.BeforeRequest(b.t.Context(), "/repos/acme/web/actions/jobs/1") != nil {
			return
		}
	}
	b.starts, b.waited, b.start = b.starts+1, max(b.waited, now.Sub(b.start)), b.start.Add(3*time.Minute)
}

func (b *busyHour) client() *github.Client {
	cred, _, err := b.srv.scalerCredential(b.t.Context())
	client, err1 := b.srv.newFastClient(cred, func(int) {})
	if err := errors.Join(err, err1); err != nil {
		b.t.Error(err)
	}
	return client
}

// hold is one read for the holds. A stop takes 8 whole ones in a row and a last
// look, and without one the hold ends after a quarter of an hour. Then the next
// machine is held, while this one waits for its labels.
func (b *busyHour) hold(now time.Time) {
	if b.since.IsZero() {
		b.since, b.whole, b.seen = now, 0, nil
	}
	roster := []scaler.Listener{{Scope: "acme/web", ID: 101, Name: "build-1-a"}, {Scope: "acme/api", ID: 102, Name: "build-1-b"}}
	machines := []heldMachine{{ScalerHold: store.ScalerHold{ID: 1, Phase: store.HoldWanted, Since: b.since, Roster: roster}}}
	for i, at := range b.over {
		machines = append(machines, heldMachine{ScalerHold: store.ScalerHold{ID: int64(2 + i), Phase: store.HoldRelease, Since: at, Roster: roster}})
	}
	r := b.srv.readHolds(b.t.Context(), b.client(), 2, machines, b.seen)
	b.srv.Wait()
	if len(r.runners) == len(roster) {
		b.over = slices.DeleteFunc(b.over, func(at time.Time) bool {
			settled := now.Sub(at) >= scaler.StopHoldSettle
			if settled {
				b.closed, b.closing = b.closed+1, max(b.closing, now.Sub(at))
			}
			return settled
		})
	}
	if b.whole++; len(r.failed) > 0 {
		b.whole = 0
	} else {
		b.seen = r.runs
	}
	stop := b.whole >= 8
	if stop {
		look := b.client()
		look.ETags = nil
		stop = len(b.srv.readHolds(b.t.Context(), look, 4, machines, b.seen).failed) == 0
		b.srv.Wait()
		b.whole = 0
	}
	if stop {
		b.stops++
	}
	if stop || now.Sub(b.since) >= store.HoldSendFor {
		b.over, b.since = append(b.over, now), time.Time{}
	}
}

// The holds take only what the queue read and the starts leave. At 60 % of a busy
// hour's load machines are stopped, and no start waits 2 minutes. At twice the load
// hardly one is stopped, but every hold is closed soon after its end, and no start
// waits 2 minutes longer than without holds. AGENTSMITH_MEASURE=1 measures more
// loads, and each without holds too.
func TestHoldsInABusyHour(t *testing.T) {
	const length = 30 * time.Minute
	measure := os.Getenv("AGENTSMITH_MEASURE") != ""
	for _, c := range []struct {
		load, stops int
		checked     bool
	}{{40, 0, false}, {60, 2, true}, {80, 0, false}, {100, 0, false}, {200, 0, true}} {
		t.Run(fmt.Sprintf("%d %% of its load", c.load), func(t *testing.T) {
			if !c.checked && !measure {
				t.Skip("measured only: set AGENTSMITH_MEASURE=1")
			}
			t.Parallel() // each hour has its own server, GitHub and clock
			play := func(holds bool) *busyHour {
				b := newBusyHour(t, c.load, holds)
				b.run(length)
				t.Logf("holds %v: %d stops, %d holds closed, %v after their end at most, %d starts, the longest wait %v, at most %d requests in an hour",
					holds, b.stops, b.closed, b.closing.Round(time.Second), b.starts, b.waited.Round(time.Second), b.most)
				return b
			}
			none := new(busyHour)
			if c.load >= 100 || measure {
				none = play(false)
			}
			holds := play(true)
			if holds.stops < c.stops || holds.closed == 0 || holds.closing > 3*time.Minute || holds.waited > none.waited+2*time.Minute || holds.most > queueRequestsOwn {
				t.Error("the holds, or the queue read and the starts beside them, don't get what they need")
			}
		})
	}
}
