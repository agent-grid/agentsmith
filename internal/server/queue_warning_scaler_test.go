//go:build !windows

package server

import (
	"strings"
	"testing"
	"time"
)

// queueFixture is the scaler's fixture on a queueHub, with a fast read and a
// full sync that the test makes itself.
func queueFixture(t *testing.T, l *liveFixture) (hub *queueHub, fast func(fails bool), full func()) {
	hub = &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
	l.hub(func() { l.runs = hub })
	fast = func(fails bool) {
		t.Helper()
		hub.edit(func() {
			hub.fail = func(path string) bool { return fails && strings.HasSuffix(path, "/actions/runs") }
		})
		if _, err := l.e.srv.queueCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		hub.edit(func() { hub.fail = nil })
	}
	full = func() {
		t.Helper()
		if _, err := l.e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		l.groups(l.e.now())
	}
	return hub, fast, full
}

// The fast read is paused for over 15 minutes, with a full sync every 6
// (#673): the scaler gives one reason throughout and warns after 10 minutes.
// A full sync does not start the 10 minutes again, and the warning stays
// while the last sync is too old to act on.
func TestScalerWarnsSteadilyWhileTheQueueReadIsPaused(t *testing.T) {
	l := idling(t)
	l.live(false, false)
	hub, fast, full := queueFixture(t, l)
	full()
	fast(false)
	hub.edit(func() { hub.remaining = syncNowFloor - 100 })
	for range 2 { // the first learns the count from its answer; the second pauses
		l.pass(false)
		fast(false)
	}
	if q, err := l.e.st.QueueRead(t.Context()); err != nil || q.PauseReason == "" {
		t.Fatalf("the fast read is not paused: %+v, %v", q, err)
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.live(true, true)
	began := l.e.now()
	seen := map[bool]int{}
	for i := range 18 {
		if i%6 == 5 {
			full()
			l.e.advance(time.Second)
		}
		l.pass(false)
		seen[l.read().Stale]++
		if got := l.refusal(0, "stop"); got != "queue_not_read the queue read is paused" {
			t.Errorf("minute %d: refusal %q", i+1, got)
		}
		want := []string{}
		if i >= 10 {
			want = append(want, "queue_not_read")
		}
		l.wantAlerts(want...)
		if len(want) > 0 && len(l.read().Alerts) == 1 {
			if a := l.read().Alerts[0]; !strings.Contains(a.Text, "the queue read is paused. It holds back 1 machine.") || strings.Contains(a.Text, "could not be read for") || a.Since == nil || a.Since.Sub(began) > 2*time.Minute {
				t.Errorf("minute %d: alert %+v", i+1, a)
			}
		}
		fast(false)
		l.wantAlerts(want...)
	}
	if seen[true] < 6 || seen[false] < 2 {
		t.Errorf("decisions on a stale and on a new queue: %v", seen)
	}
	l.wantSent()
}

// Reads fail while a job waits over the limit (#673): the start that is held
// back is said at once, not after 10 minutes, and the alert names the
// repository GitHub could not be read for.
func TestAHeldStartIsSaidAtOnceWhileReadsFail(t *testing.T) {
	l := waiting(t)
	_, fast, full := queueFixture(t, l)
	full()
	fast(false)
	l.e.advance(100 * time.Second) // the last read gets over 90 s old
	fast(true)
	l.pass(false)
	st := l.read()
	if !st.Stale {
		t.Fatalf("the queue is not stale: %+v", st)
	}
	l.wantAlerts("jobs_stale")
	// Both machines could start, but the one waiting job can justify
	// only one wake. The alert counts that assignment, not the step limit.
	if a, n := l.refusedRow("jobs_stale"); n != 1 || a.Action != "start" || len(a.Takes) != 1 || len(a.Demand) != 1 || a.Takes[0] != a.Demand[0] {
		t.Errorf("want a single held start for the waiting job, got %d, %+v", n, a)
	}
	if len(st.Alerts) == 1 {
		if a := st.Alerts[0]; !strings.Contains(a.Text, "It holds back 1 machine.") || !strings.Contains(a.Text, "GitHub could not be read for acme/web.") {
			t.Errorf("alert %+v; want the held machines and the repository", a)
		}
	}
	l.wantSent()
}
