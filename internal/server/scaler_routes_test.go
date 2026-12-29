//go:build !windows

package server

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// lostListener is a shared machine started for a job, before the first check
// after its agent is back without a listener.
func lostListener(t *testing.T, repoRunners bool) *liveFixture {
	t.Helper()
	l := newLiveFixtureN(t, 3)
	l.hub(func() { l.repoRunners = repoRunners })
	l.prices(.01, .02, .03)
	l.live(false, false)
	l.minute()
	for i := range 3 {
		l.off(i)
	}
	l.minute()
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.up[0], l.down[0] = true, true
	return l
}

func (l *liveFixture) lose(i int) { l.hub(func() { l.names[i] = "" }) }

// Every minute is a full sync, so it loses the registration with its labels and
// access before the first check. What it served was recorded with the start.
func TestLostRegistrationIsReplaced(t *testing.T) {
	for scope, repoRunners := range map[string]bool{"organization": false, "repository": true} {
		t.Run(scope, func(t *testing.T) {
			l := lostListener(t, repoRunners)
			name := l.names[0]
			l.lose(0)
			l.minute()
			l.wantSent("start 1") // the first check keeps the job
			l.quiet(20 * time.Second)
			l.e.srv = l.restart() // it has no lists yet: its own first read is now
			l.e.srv.renewAppToken(t.Context())
			l.sync()
			l.decideNow()
			l.wantSent("start 1")
			l.quiet(40 * time.Second)
			l.sync()
			l.decideNow()
			l.wantSent("start 1") // a minute after the first check, 40 s after the last read
			l.quiet(20 * time.Second)
			l.sync()
			l.decideNow()
			l.wantSent("start 1", "start 2")
			if rows := l.auto(); len(rows) != 2 || rows[0].Error != scaler.EndMissing || !slices.Equal(rows[0].Takes, rows[1].Takes) {
				t.Fatalf("replacement %+v", rows)
			}
			l.hub(func() { l.names[0] = name })
			l.down[0] = false
			l.on(0)
			for range 11 { // and the second never calls
				l.minute()
			}
			l.wantSent("start 1", "start 2")
		})
	}
}

// GitHub's last word on the lost registration decides. Without one the job
// waits for the start's own deadline.
func TestLostRegistrationWithoutProof(t *testing.T) {
	docs := func(l *liveFixture) {
		l.hub(func() { l.labels[0] = []string{"self-hosted", "linux", "docs"} })
		l.minute()
		l.lose(0)
	}
	for _, c := range []struct {
		name        string
		repoRunners bool
		change      func(*liveFixture)
	}{
		{"labels changed before it was lost", false, docs},
		{"labels changed, and its agent still reports the old ones", true, func(l *liveFixture) {
			l.managed = "size-s"
			docs(l)
		}},
		{"labels changed after the last decision", false, func(l *liveFixture) {
			l.hub(func() { l.labels[0] = []string{"self-hosted", "linux", "docs"} })
			l.e.advance(20 * time.Second)
			l.beat()
			l.sync() // stored, and nothing decided on it
			l.lose(0)
			l.quiet(scalerListAge + time.Second)
			l.queueRead(l.e.now())
			l.decideNow() // reads the list itself
		}},
		{"its group stopped allowing any watched repository", false, func(l *liveFixture) {
			l.noAccess = true
			l.minute()
			l.lose(0)
			l.minute()
			l.noAccess = false
		}},
		{"nothing recorded", false, func(l *liveFixture) {
			l.lose(0)
			l.exec(`UPDATE state SET value_json = json_remove(value_json, '$.listener_routes') WHERE key = 'scaler'`)
		}},
		{"registered again under another id", false, func(l *liveFixture) {
			l.hub(func() { l.names = append(l.names, l.names[0]); l.labels = append(l.labels, l.labels[0]) })
			l.runner = append(l.runner, l.runner[0])
			l.lose(0)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := lostListener(t, c.repoRunners)
			c.change(l)
			for range 4 {
				l.minute()
			}
			l.wantSent("start 1")
			for range 8 {
				l.minute()
			}
			l.wantSent("start 1", "start 2")
			if rows := l.auto(); rows[0].Error == scaler.EndMissing {
				t.Errorf("released early: %+v", rows[0])
			}
		})
	}
}

// Another runner of the organization with the same name says nothing of one
// that GitHub lists by its own id.
func TestListedRunnerWithANamesake(t *testing.T) {
	l := lostListener(t, false)
	l.hub(func() { l.names = append(l.names, l.names[0]); l.labels = append(l.labels, []string{"docs"}) })
	l.runner = append(l.runner, l.runner[0])
	l.minute()
	l.wantSent("start 1")
	l.minute()
	l.wantSent("start 1", "start 2")
}

// Lose the registration and make another decision during a start. The
// send lock now precedes the final local read. Both hooks run before
// the start row exists, on opposite sides of that read.
// alternative, if set, runs in the second machine's send, before its last check.
func loseDuringStart(t *testing.T, afterRead bool, alternative func(*liveFixture)) *liveFixture {
	t.Helper()
	l := newLiveFixtureN(t, 3)
	l.prices(.01, .02, .03)
	l.live(false, false)
	for i := range 3 {
		l.off(i)
	}
	l.minute()
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	l.job("queued", "", time.Hour)
	done := false
	l.e.srv.scaler.checking = func(inside bool) {
		if done && !inside && alternative != nil {
			alternative(l)
		}
		if inside != afterRead || done {
			return
		}
		done = true
		l.lose(0)
		l.groups(l.e.now())
		l.e.advance(time.Second)
		l.e.srv.decideNow(t.Context())
	}
	l.minute()
	if !done {
		t.Fatal("no decision in between")
	}
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil || !last.At.Equal(l.e.now().Truncate(time.Second)) {
		t.Fatalf("intervening decision not recorded: last %v, now %v, err %v", last.At, l.e.now(), err)
	}
	return l
}

func TestLostRegistrationBeforeFinalRead(t *testing.T) {
	// The final read can no longer prove access for machine 1. Only
	// the alternative selected by the intervening decision may start.
	t.Run("either first", func(t *testing.T) {
		l := loseDuringStart(t, false, nil)
		l.wantSent("start 2")
		l.on(1)
		l.minute()
		l.wantSent("start 2")
	})
	// Machine 2 waits for the end of machine 1's check. So it is the lost
	// registration that refuses machine 1, not a job that is already taken.
	t.Run("lost one first", func(t *testing.T) {
		var why scaler.Refusal
		claims := -1
		l := loseDuringStart(t, false, func(l *liveFixture) {
			sc := &l.e.srv.scaler
			for end := time.Now().Add(10 * time.Second); why.Reason == "" && time.Now().Before(end); time.Sleep(time.Millisecond) {
				sc.actMu.Lock()
				why = sc.refused[refusedKey{l.id[0], false}].why
				sc.actMu.Unlock()
			}
			if err := l.e.st.DB.QueryRow(`SELECT COUNT(*) FROM scaler_actions WHERE kind = 'auto' AND stage <> ''`).Scan(&claims); err != nil {
				t.Error(err)
			}
		})
		if why.Reason != scaler.OffersUnknown || claims != 0 {
			t.Errorf("machine 1: %+v with %d claims", why, claims)
		}
		l.wantSent("start 2")
		if rows := l.auto(); len(rows) != 1 || rows[0].MachineID != l.id[1] || !slices.Equal(rows[0].Takes, []string{"1"}) {
			t.Errorf("rows %+v", rows)
		}
		l.on(1)
		l.minute()
		l.wantSent("start 2")
	})
}

func TestLostRegistrationWhileSending(t *testing.T) {
	// Machine 1 passed the last check. Only its in-flight marker can
	// preserve its route until the row is written.
	l := loseDuringStart(t, true, nil)
	l.wantSent("start 1")
	l.up[0], l.down[0] = true, true
	l.minute()
	l.wantSent("start 1")
	l.minute()
	l.wantSent("start 1", "start 2")
	if rows := l.auto(); len(rows) != 2 || rows[0].Error != scaler.EndMissing || !slices.Equal(rows[0].Takes, rows[1].Takes) {
		t.Fatalf("replacement %+v", rows)
	}
}

func TestRouteFacts(t *testing.T) {
	now := time.Unix(1750000000, 0)
	route := newNeed("acme/web", sizeS)
	needs := map[string]need{route.String(): route}
	open := scaler.Open{Machine: "a", Requires: route.String()}
	old := map[string]map[string]bool{route.String(): {"acme#7/one": true}}
	good := routeRunner{scope: "acme", rootHash: "one", githubID: 7, repos: []string{"acme/web"}, labels: sizeS, listed: true}
	for _, c := range []struct {
		name   string
		runner func(*routeRunner)
		fresh  bool
		open   func(*scaler.Open)
		last   map[string]map[string]bool
		want   map[string]bool
	}{
		{name: "listed", fresh: true, want: map[string]bool{"acme#7/one": true}},
		{name: "listed, serves other work", fresh: true, runner: func(r *routeRunner) { r.labels = []string{"docs"} }, last: old, want: map[string]bool{"acme#7/one": false}},
		{name: "listed, allowed nowhere", fresh: true, runner: func(r *routeRunner) { r.repos, r.accessAt = nil, now }, last: old, want: map[string]bool{"acme#7/one": false}},
		{name: "listed, access not known", fresh: true, runner: func(r *routeRunner) { r.repos = nil }},
		{name: "listed, access not known, recorded", fresh: true, runner: func(r *routeRunner) { r.repos = nil }, last: old, want: old[route.String()]},
		{name: "on an old list", last: nil},
		{name: "not listed", fresh: true, runner: func(r *routeRunner) { r.listed = false }},
		{name: "not listed, recorded", fresh: true, runner: func(r *routeRunner) { r.listed, r.labels = false, []string{"docs"} }, last: old, want: old[route.String()]},
		{name: "not listed, recorded, GitHub gave the same labels", fresh: true, runner: func(r *routeRunner) { r.listed, r.ghLabels = false, sizeS }, last: old, want: old[route.String()]},
		{name: "not listed, recorded, GitHub gave other labels since", fresh: true, runner: func(r *routeRunner) { r.listed, r.labels, r.ghLabels = false, []string{"docs"}, []string{"docs"} }, last: old, want: map[string]bool{"acme#7/one": false}},
		{name: "not listed, recorded, access withdrawn since", fresh: true, runner: func(r *routeRunner) { r.listed, r.ghLabels, r.repos, r.accessAt = false, sizeS, nil, now }, last: old, want: map[string]bool{"acme#7/one": false}},
		{name: "not listed, recorded, access no longer known", fresh: true, runner: func(r *routeRunner) { r.listed, r.ghLabels, r.repos = false, sizeS, nil }, last: old, want: old[route.String()]},
		{name: "not listed, recorded, no start under way", fresh: true, runner: func(r *routeRunner) { r.listed = false }, open: func(o *scaler.Open) { o.Failed = true }, last: old},
		{name: "not listed, recorded, a start for another route", fresh: true, runner: func(r *routeRunner) { r.listed = false }, open: func(o *scaler.Open) { o.Requires = "acme/web: docs" }, last: old},
		{name: "not listed, recorded, a start of another machine", fresh: true, runner: func(r *routeRunner) { r.listed = false }, open: func(o *scaler.Open) { o.Machine = "b" }, last: old},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, o := good, open
			if c.runner != nil {
				c.runner(&r)
			}
			if c.open != nil {
				c.open(&o)
			}
			f := scalerFacts{now: now, lists: map[string]listRead{"acme": {at: now, fresh: c.fresh}}}
			m := scaler.Machine{ID: "a", WakeLabels: []string{"size-s"}}
			rm := routeMachine{runners: []routeRunner{r}}
			if got := f.routeFacts(rm, m, needs, []scaler.Open{o}, c.last, false)[route.String()]; !maps.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
			m.WakeLabels = []string{"docs"}
			if got := f.routeFacts(rm, m, needs, []scaler.Open{o}, c.last, true); len(got) != 0 {
				t.Errorf("a route that can't start it: %v", got)
			}
		})
	}
}

// What was recorded lasts as long as the start it was recorded for.
func TestRouteFactsEnd(t *testing.T) {
	l := lostListener(t, false)
	l.lose(0)
	facts := func() int {
		var last scalerLast
		if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
			t.Fatal(err)
		}
		return len(last.Routes)
	}
	l.minute()
	if facts() != 1 {
		t.Fatal("lost while the start is under way")
	}
	for range 3 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	if facts() != 0 {
		t.Error("kept after the start ended")
	}
}
