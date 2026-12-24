package server

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// setBack notes a queue read at t0+at, as one after the clock was set back
// does, with the lists of repos read by it.
func (e *queueEnv) setBack(at time.Duration, repos ...string) {
	e.Helper()
	e.now = e.t0.Add(at)
	e.lists(at, repos...)
	q, err := e.s.Store.QueueRead(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	q.ReadAt = &e.now
	if err := e.s.Store.SaveQueueRead(e.Context(), q); err != nil {
		e.Fatal(err)
	}
}

// The server's clock is set back 85 s after a queue read (#656): the read is
// then in the future. It is no read to act on, although it is within 90 s.
func TestAQueueReadInTheFutureIsStale(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.read(10 * time.Minute)
	if q := e.status().Queue; q.Stale || e.holds() != "" {
		t.Fatalf("right after the read: %+v, stops held: %q", q, e.holds())
	}
	e.now = e.t0.Add(10*time.Minute - 85*time.Second)
	if q := e.status().Queue; !q.Stale || !store.QueueStale(q, e.now) || e.holds() == "" || !e.queue().Stale {
		t.Fatalf("the clock was set back 85 s: %+v, stops held: %q; want a stale read and a hold", q, e.holds())
	}
	// The clocks of two machines differ a little: a second ahead is no fault.
	e.now = e.t0.Add(10*time.Minute - time.Second)
	if q := e.status().Queue; q.Stale || e.holds() != "" {
		t.Fatalf("a read one second in the future: %+v, stops held: %q; want neither", q, e.holds())
	}
	// The next read is one to act on again.
	e.read(10*time.Minute - 80*time.Second)
	if q := e.status().Queue; q.Stale || q.ListCapped || e.holds() != "" {
		t.Fatalf("after the next read: %+v, stops held: %q", q, e.holds())
	}
}

// A repository's list that was read before the clock was set back has a time
// in the future. When the reads after it do not get to that list, it waits
// its turn, and that holds stops (#656).
func TestAListReadInTheFutureWaitsItsTurn(t *testing.T) {
	e := queueTest(t, "acme/web", "acme/api")
	e.read(20 * time.Minute)
	if q := e.status().Queue; q.ListCapped || e.holds() != "" {
		t.Fatalf("both lists read: %+v, stops held: %q", q, e.holds())
	}
	// Ten minutes back; the read after it gets one list only.
	e.setBack(10*time.Minute, "acme/web")
	if q := e.status().Queue; !q.ListCapped || e.holds() == "" {
		t.Fatalf("one list is from before the clock was set back: %+v, stops held: %q; want list_capped and a hold", q, e.holds())
	}
	// A read that gets both lists stores them at its own time.
	e.read(12 * time.Minute)
	if q := e.status().Queue; q.ListCapped || e.holds() != "" {
		t.Fatalf("both lists read again: %+v, stops held: %q", q, e.holds())
	}
	e.now = e.t0.Add(12*time.Minute + 91*time.Second)
	if e.holds() == "" {
		t.Fatal("91 s after that read nothing holds a stop: the list kept its time in the future")
	}
}

// Nor does a stop rest on the jobs of an open run that were read at a time in
// the future (#656).
func TestJobsReadInTheFutureAreNotRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.hub.add("acme/web", 5, e.t0.Add(19*time.Minute), "queued", selfHosted, "queued")
	e.read(20 * time.Minute)
	if q := e.status().Queue; q.RunsUnread != 0 || e.holds() != "" {
		t.Fatalf("the run was read: %+v, stops held: %q", q, e.holds())
	}
	e.setBack(10*time.Minute, "acme/web")
	if q := e.status().Queue; q.RunsUnread != 1 || e.holds() == "" {
		t.Fatalf("its jobs were read before the clock was set back: %+v, stops held: %q; want one unread run and a hold", q, e.holds())
	}
}

// A list of GitHub's runners read at a time in the future is not recent.
func TestARunnerListInTheFutureIsNotRecent(t *testing.T) {
	now := jobTestNow
	for _, tc := range []struct {
		at   time.Duration
		want bool
	}{{-91 * time.Second, false}, {-90 * time.Second, true}, {0, true}, {time.Second, true}, {85 * time.Second, false}} {
		if got := recent(now, now.Add(tc.at)); got != tc.want {
			t.Errorf("a list read at now%+v: recent %v, want %v", tc.at, got, tc.want)
		}
	}
}

// While the reads after the clock was set back fail, the old ones are
// forgotten: they are not fresh again once the clock gets to their time (#656).
func TestReadsInTheFutureDoNotComeBack(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.hub.add("acme/web", 5, e.t0.Add(19*time.Minute), "queued", selfHosted, "queued")
	e.read(20 * time.Minute)
	e.hub.edit(func() { e.hub.fail = func(string) bool { return true } })
	e.read(10 * time.Minute)
	if q := e.status().Queue; !q.Failed || q.ReadAt.After(e.t0) || e.holds() == "" {
		t.Fatalf("after a failed read: %+v, stops held: %q; want no read but the full sync's", q, e.holds())
	}
	e.setBack(20*time.Minute + 10*time.Second) // a read that gets to no list and no run
	if q := e.status().Queue; q.RunsUnread != 1 || !q.ListCapped {
		t.Fatalf("the clock got to the time of the old reads: %+v; want the run and the list not read", q)
	}
}

// A full sync after the clock was set back is the last read, too (#656).
func TestAFullSyncReplacesAReadInTheFuture(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.read(20 * time.Minute)
	e.now = e.t0.Add(10 * time.Minute)
	e.full()
	q, err := e.s.Store.QueueRead(e.Context())
	if err != nil || q.ReadAt == nil || !q.ReadAt.Equal(e.now) || q.Stale {
		t.Fatalf("after a full sync: %+v, %v; want it read at %v", q, err, e.now)
	}
}

// No machine is stopped on reads from the future. A second is no fault.
func TestScalerStopsNothingOnReadsInTheFuture(t *testing.T) {
	// How many minutes with a decision each come before the first stop.
	before := 0
	for f := newScalerFixture(t); len(f.rows()) == 0; before++ {
		if f.minute(); before > 60 {
			t.Fatal("nothing is ever stopped")
		}
	}
	for back, want := range map[time.Duration][]string{80 * time.Second: {"stop 2 jobs_stale", "stop 1 jobs_stale"}, time.Second: {"stop 2", "stop 1"}} {
		f := newScalerFixture(t)
		for range before - 1 {
			f.minute()
		}
		f.wantRows()
		for range 15 { // long due by now, also after the clock was set back
			f.e.advance(20 * time.Second)
			f.beat()
		}
		f.sync()
		f.e.advance(-back)
		f.ahead = -back
		f.beat() // so only the reads are from the future
		f.e.srv.decideNow(t.Context())
		if got := f.rows(); !slices.Equal(got, want) {
			t.Errorf("clock set back %v: rows %q, want %q", back, got, want)
		}
	}
}

// A heartbeat from the future says nothing of now, and the next one replaces
// it. The runners of a report that is older than the last stay as they were, so
// they are not known to be idle.
func TestAHeartbeatInTheFutureIsNotCurrent(t *testing.T) {
	f := newScalerFixture(t)
	check := func(when string, online, idle int) {
		t.Helper()
		now := f.e.now()
		m, err := f.e.st.GetMachine(t.Context(), f.id[0])
		if err != nil || m.Current(now) != (online > 0) {
			t.Errorf("%s: current %v, %v", when, m.Current(now), err)
		}
		if c, _, err := f.e.st.JobFleetCounts(t.Context(), now); err != nil || c.Online != online {
			t.Errorf("%s: %d online, want %d, %v", when, c.Online, online, err)
		}
		if got, err := f.e.st.RunnerIdleSince(t.Context(), now); err != nil || len(got) != idle {
			t.Errorf("%s: %d idle, want %d, %v", when, len(got), idle, err)
		}
	}
	n := len(f.id)
	check("at first", n, n)
	f.e.advance(-time.Second)
	check("one second back", n, n)
	f.e.advance(-4 * time.Minute)
	check("four minutes back", 0, n)
	f.beat() // the agents' clocks went back too
	check("a report with an older time", n, 0)
	f.ahead = -4*time.Minute - 10*time.Second // the agents' clocks are as before
	f.beat()
	check("a report with a newer time", n, n)
	// So far back that the server takes no such time from an agent.
	f.e.advance(-10 * time.Minute)
	f.ahead -= 10 * time.Minute
	f.beat()
	check("ten more minutes back", n, n)
}

// A machine that went off is known to be off, so it can be started: also when
// its last heartbeat had no list of its runners, and when the clock was set back
// after it. It does not come back once the clock gets to that heartbeat.
func TestAMachineThatWentOffIsKnownToBeOff(t *testing.T) {
	f := newScalerFixture(t)
	f.e.advance(20 * time.Second)
	if code, out := f.e.heartbeat(f.token[0], api.Heartbeat{SentAt: f.e.now(), Host: testHost(buildN(0))}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	f.off(0)
	f.minute()
	f.minute()
	if got := f.state(0); got != scaler.StateOff {
		t.Errorf("after a report without its runners: %q", got)
	}

	f = newScalerFixture(t)
	last := f.e.now()
	f.off(0)
	f.e.advance(-10 * time.Minute)
	if err := f.e.st.ForgetReadsAhead(t.Context()); err != nil { // as each fast read does
		t.Fatal(err)
	}
	f.minute()
	f.minute()
	if got := f.state(0); got != scaler.StateOff {
		t.Errorf("ten minutes back: %q", got)
	}
	if m, err := f.e.st.GetMachine(t.Context(), f.id[0]); err != nil || m.Current(last) {
		t.Errorf("current again at the time of its old heartbeat: %+v, %v", m.LastSeenAt, err)
	}
}

// A list stored before the clock was set back does not hide one read since.
func TestAFreshRunnerListReplacesOneInTheFuture(t *testing.T) {
	f := newScalerFixture(t)
	now := f.e.now()
	done := make(chan struct{})
	close(done)
	f.e.srv.scaler.lists["acme"] = &sharedList{at: now, done: done}
	var p waitPicture
	p.listing.lists = map[string]listRead{"acme": {at: now.Add(10 * time.Minute), fresh: true}}
	f.e.srv.newestLists(now, &p, true)
	if l := p.listing.lists["acme"]; !l.at.Equal(now) || l.old {
		t.Fatalf("list %+v, want the one read at %v", l, now)
	}
}
