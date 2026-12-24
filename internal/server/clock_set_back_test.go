package server

import (
	"testing"
	"time"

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
