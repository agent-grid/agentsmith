package server

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// due makes one fast read at t0+at, as the poll loop does. The next one must be
// due in want, counted from the start of this read or, at a pause's end, from
// some time within it: how long the read takes does not matter.
func (e *queueEnv) due(at, want time.Duration) {
	e.Helper()
	start := time.Now()
	e.s.jobs.queueStart = start
	e.read(at)
	took := time.Since(start)
	if got := e.s.jobs.nextQueue(e.s.queueInterval(e.Context())).Sub(start); got < want || got > want+took {
		e.Errorf("after the read at %s, which took %s, the next one is due in %s, want %s", at, took, got, want)
	}
}

// A pause that GitHub asked for ends between two fast reads: the next one is
// made then, not an interval after the read that found the pause (#890).
func TestFastReadWhenAPauseEnds(t *testing.T) {
	e := queueTest(t, "acme/web")
	allow := func(remaining int, reset time.Duration) {
		e.hub.edit(func() { e.hub.remaining, e.hub.reset = remaining, e.t0.Add(reset) })
	}
	step := func(at, next time.Duration, paused bool) {
		t.Helper()
		e.due(at, next)
		if q := e.status().Queue; (q.PauseReason != "") != paused || !paused && q.ListCapped {
			t.Errorf("after the read at %s: %+v, want paused %t", at, q, paused)
		}
	}
	allow(4200, 7*time.Minute)
	step(time.Minute, 2*time.Minute, false)
	allow(syncNowFloor-100, 7*time.Minute)
	e.hub.add("acme/web", 1, e.t0.Add(time.Minute), "queued", selfHosted, "queued")
	step(3*time.Minute, 2*time.Minute, true) // it learns of the pause; the end is further away than the interval
	_, _, before := e.hub.counts()
	step(5*time.Minute, 2*time.Minute, true)
	step(6*time.Minute+10*time.Second, 50*time.Second, true)
	if _, _, n := e.hub.counts(); n != before {
		t.Errorf("%d requests during the pause", n-before)
	}
	// The first answer after the reset is still of the hour that ended.
	step(7*time.Minute, time.Minute, true)
	if _, _, n := e.hub.counts(); n != before+1 {
		t.Errorf("%d requests at the end of the pause, want 1", n-before)
	}
	allow(5000, 67*time.Minute)
	step(8*time.Minute, 2*time.Minute, false)
}

// The fast read's own hourly cap frees one minute's requests at a time.
func TestFastReadAfterItsOwnCap(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.budget(func(b *githubBudget) {
		b.FastMinutes = map[int64]int{e.t0.Add(-59 * time.Minute).Unix(): 1, e.t0.Unix(): 400}
	})
	e.due(time.Minute, 2*time.Minute)
	if q := e.status().Queue; q.PauseReason != api.GitHubPauseBudget {
		t.Errorf("%+v", q)
	}
}

// A pause can end within a second, while a read goes by whole ones: the next
// read comes at the full second after the end, and reads never follow each other
// without a gap.
func TestFastReadWhenAPauseEndsWithinASecond(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.budget(func(b *githubBudget) { b.RetryAt = e.t0.Add(10*time.Minute + 500*time.Millisecond) })
	for at, next := range map[time.Duration]time.Duration{
		9*time.Minute + 50*time.Second:        11 * time.Second,
		10*time.Minute + 200*time.Millisecond: time.Second,
		10*time.Minute + 700*time.Millisecond: time.Second,
	} {
		e.due(at, next)
		if q := e.status().Queue; q.PauseReason != api.GitHubPauseRetry {
			t.Errorf("at %s: %+v", at, q)
		}
	}
}

// The poll loop makes one fast read at once after a start of the server, within
// the first full sync, and one when a pause ends. Neither is followed by more.
func TestPollLoopReadsTheListsAtOnce(t *testing.T) {
	for name, pause := range map[string]time.Duration{"start": 0, "start in a pause": 2500 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			e.read(time.Minute)
			old := e.s
			var err error
			if e.s, err = New(old.Cfg, old.Store, old.Log); err != nil {
				t.Fatal(err)
			}
			began := time.Now()
			at := func() time.Time { return e.t0.Add(10*time.Minute + time.Since(began)) }
			var asked atomic.Int64 // for the time, by the server
			var asking atomic.Bool // the test asks for the status, which needs the time too
			e.s.Now, e.s.jobs.githubBase = func() time.Time {
				if !asking.Load() {
					asked.Add(1)
				}
				return at()
			}, old.jobs.githubBase
			status := func() api.GitHubStatus {
				asking.Store(true)
				defer asking.Store(false)
				return e.status()
			}
			end := at().Add(pause)
			if pause > 0 {
				e.budget(func(b *githubBudget) { b.RetryAt = end })
			}
			var first time.Time
			e.hub.edit(func() {
				e.hub.paths = nil
				e.hub.tick = func(string) {
					if first.IsZero() {
						first = at()
					}
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); e.s.pollLoop(ctx) }()
			defer func() { cancel(); <-done }()
			for q := (api.QueueRead{ListCapped: true}); q.ListCapped || q.Stale || q.PauseReason != "" || !status().LastSuccessAt.After(e.t0); q = *status().Queue {
				if at().After(end.Add(20 * time.Second)) {
					t.Fatalf("the lists are not read %s after the start: %+v", time.Since(began), q)
				}
				time.Sleep(20 * time.Millisecond)
			}
			time.Sleep(300 * time.Millisecond) // time for a second read
			// Reads that stop at the pause ask GitHub nothing, but each asks for
			// the time.
			if n := asked.Load(); n > 200 {
				t.Errorf("the server asked for the time %d times: the loop has no gaps", n)
			}
			e.hub.edit(func() {
				lists := 0
				for _, p := range e.hub.paths {
					if strings.Contains(p, "status=") {
						lists++
					}
				}
				if lists != 2 { // queued and in progress
					t.Errorf("%d lists of open runs were asked for, want one read: %q", lists, e.hub.paths)
				}
				if pause > 0 && first.Before(end) {
					t.Errorf("GitHub was asked %s before the pause ended", end.Sub(first))
				}
			})
		})
	}
}
