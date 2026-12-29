//go:build !windows

package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A read adds to the wait only when it is whole, shows the labels off, and began
// at most 90 s after the one before. After anything else the 300 s begin again.
// They count from the end of the read that first showed the labels off.
func TestHoldWait(t *testing.T) {
	const min = time.Minute
	type read struct {
		began, took time.Duration
		on          holdWhy
		repos       []string
	}
	ok := func(at time.Duration) read { return read{began: at, took: 5 * time.Second} }
	labels := holdWhy{holdLabelsOn, "build-1-a"}
	failed := holdWhy{holdReadFailed, "acme/web"}
	for name, c := range map[string]struct {
		reads      []read
		off        time.Duration // when the wait began, 0: it did not
		why, again holdWhy
	}{
		"one":                       {[]read{ok(min)}, min + 5*time.Second, holdWhy{}, holdWhy{}},
		"several":                   {[]read{ok(min), ok(2 * min), ok(3 * min)}, min + 5*time.Second, holdWhy{}, holdWhy{}},
		"a slow one":                {[]read{{began: min, took: 40 * time.Second}, ok(2 * min)}, min + 40*time.Second, holdWhy{}, holdWhy{}},
		"90 s apart":                {[]read{ok(min), ok(min + store.QueueStaleAfter)}, min + 5*time.Second, holdWhy{}, holdWhy{}},
		"91 s apart":                {[]read{ok(min), ok(min + store.QueueStaleAfter + time.Second)}, min + store.QueueStaleAfter + 6*time.Second, holdWhy{}, holdWhy{holdReadGap, ""}},
		"never off":                 {[]read{{began: min, on: labels}}, 0, labels, holdWhy{}},
		"on again":                  {[]read{ok(min), {began: 2 * min, on: labels}}, 0, labels, labels},
		"and off again":             {[]read{ok(min), {began: 2 * min, on: labels}, ok(3 * min)}, 3*min + 5*time.Second, holdWhy{}, labels},
		"one that failed":           {[]read{ok(min), {began: 2 * min, on: failed}, ok(3 * min)}, 3*min + 5*time.Second, holdWhy{}, failed},
		"the clock went back":       {[]read{ok(3 * min), ok(2 * min)}, 2*min + 5*time.Second, holdWhy{}, holdWhy{holdClockBack, ""}},
		"it did during a read":      {[]read{ok(min), {began: 2 * min, took: -time.Second}}, 0, holdWhy{holdClockBack, ""}, holdWhy{holdClockBack, ""}},
		"other repositories":        {[]read{ok(min), {began: 2 * min, took: 5 * time.Second, repos: []string{"acme/api", "acme/web"}}}, 2*min + 5*time.Second, holdWhy{}, holdWhy{holdReposChanged, ""}},
		"the same are no other one": {[]read{{began: min, took: 5 * time.Second, repos: []string{"acme/api"}}, {began: 2 * min, took: 5 * time.Second, repos: []string{"acme/api"}}}, min + 5*time.Second, holdWhy{}, holdWhy{}},
	} {
		t.Run(name, func(t *testing.T) {
			w := &holdWatch{}
			for _, x := range c.reads {
				at := judgedAt.Add(x.began)
				w.saw(&holdRead{began: at, ended: at.Add(x.took)}, holdVerdict{on: x.on, listeners: []store.StopListener{{Repos: x.repos}}})
			}
			off := time.Duration(0)
			if !w.off.IsZero() {
				off = w.off.Sub(judgedAt)
			}
			if off != c.off || w.why != c.why || w.again != c.again {
				t.Errorf("off after %v, waits for %+v, began again for %+v; want %v, %+v, %+v", off, w.why, w.again, c.off, c.why, c.again)
			}
		})
	}

	w := &holdWatch{}
	w.saw(&holdRead{began: judgedAt, ended: judgedAt.Add(5 * time.Second)}, holdVerdict{})
	end := judgedAt.Add(5*time.Second + scaler.StopHoldWait)
	w.last = end
	if w.over(end.Add(-time.Second)) || !w.over(end) {
		t.Error("the wait is not over after 300 s from the end of the first read")
	}
	if w.last = end.Add(-store.QueueStaleAfter - time.Second); w.over(end) {
		t.Error("it is over, although GitHub was not read for over 90 s")
	}
}

// Besides GitHub the machine's agent has to show every runner idle, by its last
// list, which is at most 30 s old, and by a look after the wait: 30 s before the
// server got that, at most. What it does not know, it does not show.
func TestAgentShowsIdle(t *testing.T) {
	const long = time.Hour
	for name, c := range map[string]struct {
		with func(l *liveFixture)
		over time.Duration // the wait, so long before the list came in
		want bool
	}{
		"idle":                         {func(*liveFixture) {}, long, true},
		"it looked after the wait":     {func(*liveFixture) {}, 30 * time.Second, true},
		"it looked just before":        {func(*liveFixture) {}, 29 * time.Second, false},
		"its list is 30 s old":         {func(l *liveFixture) { l.e.advance(store.OnlineAfter) }, long, true},
		"its list is older":            {func(l *liveFixture) { l.e.advance(store.OnlineAfter + time.Second) }, long, false},
		"busy":                         {func(l *liveFixture) { l.agent[0] = true; l.beat() }, long, false},
		"no listener":                  {func(l *liveFixture) { l.down[0] = true; l.beat() }, long, false},
		"the second runner is busy":    {func(l *liveFixture) { l.second = &store.RunnerState{Online: true, Busy: true}; l.beat() }, long, false},
		"the second one just got idle": {func(l *liveFixture) { l.second = &store.RunnerState{Online: true}; l.beat() }, long, true},
		"idle, but since when":         {func(l *liveFixture) { l.exec(`UPDATE runners SET quiet_since = NULL WHERE machine_id = ?`, l.id[0]) }, long, false},
		"not its last list":            {func(l *liveFixture) { l.exec(`UPDATE machines SET runner_snapshot_current = 0 WHERE id = ?`, l.id[0]) }, long, false},
		"it has no runners":            {func(l *liveFixture) { l.exec(`DELETE FROM runners WHERE machine_id = ?`, l.id[0]) }, long, false},
		"another machine is busy":      {func(l *liveFixture) { l.agent[1] = true; l.beat() }, long, true},
	} {
		t.Run(name, func(t *testing.T) {
			l := idling(t)
			l.beat()
			since := l.e.now().Add(-c.over)
			c.with(l)
			got, err := l.e.srv.agentIdle(t.Context(), l.id[0], since)
			if err != nil || got != c.want {
				t.Errorf("%v, %v", got, err)
			}
		})
	}
}

// A runner whose service is off on purpose has no listener, and can't get a job.
func TestAgentShowsIdleWithoutStoppedRunners(t *testing.T) {
	l := idling(t)
	l.second = &store.RunnerState{}
	l.beat()
	if idle, err := l.e.srv.agentIdle(t.Context(), l.id[0], l.e.now().Add(-time.Hour)); err != nil || idle {
		t.Fatalf("with a runner that is down: %v, %v", idle, err)
	}
	l.exec(`UPDATE runners SET service_state = ? WHERE name = 'build-1-b'`, api.ServiceDisabled)
	if idle, err := l.e.srv.agentIdle(t.Context(), l.id[0], l.e.now().Add(-time.Hour)); err != nil || !idle {
		t.Errorf("with one that is off on purpose: %v, %v", idle, err)
	}
}
