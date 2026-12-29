package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// While the last read may have missed waiting jobs, the on-demand decision
// gives no VM up (#658): it stays at the last recorded count until a read is
// complete, across reads, and says what it keeps.
func TestBurstGivesNoVMUpOnAnIncompleteRead(t *testing.T) {
	// start has three overdue jobs, a VM each, and then two of them started.
	start := func(t *testing.T) *queueEnv {
		e := newQueueEnv(t, "acme/web")
		e.appPace()
		b := burstDryRun()
		b.Pools = []api.BurstPool{{Repos: []string{"acme/web"}, Group: "ci", Labels: []string{"self-hosted", "linux", "big"}}}
		if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
			t.Fatal(err)
		}
		var runs []*hubRun
		for i := range 3 {
			runs = append(runs, e.hub.add("acme/web", int64(i+1), e.t0.Add(-20*time.Minute), "queued", b.Pools[0].Labels, "queued"))
		}
		e.full()
		e.read(time.Minute)
		e.wants(3, 0, "")
		e.hub.start(runs[0], 0, e.now.Add(time.Second))
		e.hub.start(runs[1], 0, e.now.Add(time.Second))
		return e
	}
	t.Run("complete", func(t *testing.T) {
		e := start(t)
		e.read(2 * time.Minute)
		e.wants(1, 0, "")
	})
	t.Run("a run whose jobs were not read", func(t *testing.T) {
		e := start(t)
		for i := range 130 { // more than two reads reach
			e.hub.add("acme/web", int64(100+i), e.now.Add(time.Second), "queued", selfHosted, "queued")
		}
		for at := 2 * time.Minute; at <= 3*time.Minute; at += time.Minute {
			e.read(at)
			if q := e.status().Queue; q.RunsUnread == 0 {
				t.Fatalf("every run was read: %+v", q)
			}
			// At first the two that started may be among the runs not read.
			if b := e.burst(); b.Wanted != 3 || b.Kept == 0 {
				t.Fatalf("at %s: %+v", at, b)
			}
		}
		for at := 4 * time.Minute; e.holds() != ""; at += time.Minute {
			if at > 10*time.Minute {
				t.Fatal("the reads never got to every run")
			}
			e.read(at)
		}
		e.wants(1, 0, "")
	})
	t.Run("a list that was cut", func(t *testing.T) {
		e := start(t)
		e.hub.edit(func() { e.hub.morePages = true })
		e.read(2 * time.Minute)
		if q := e.status().Queue; !q.ListCapped || q.RunsUnread != 0 {
			t.Fatalf("the list is whole: %+v", q)
		}
		e.wants(3, 2, "")
	})
	t.Run("the last count, not the highest", func(t *testing.T) {
		e := start(t)
		e.read(2 * time.Minute)
		e.wants(1, 0, "")
		e.hub.add("acme/web", 100, e.now.Add(time.Second), "queued", selfHosted, "queued") // the list has changed
		e.hub.edit(func() { e.hub.morePages = true })
		e.read(3 * time.Minute)
		if e.holds() == "" {
			t.Fatalf("the read is complete: %+v", e.status().Queue)
		}
		e.wants(1, 0, "")
	})
	t.Run("switched off and on again", func(t *testing.T) {
		e := start(t)
		mode := func(m string) {
			if err := e.s.Store.UpdateBurstSettings(t.Context(), "", store.ActorDashboard, e.now,
				func(cur api.BurstSettings, _ func() (bool, error)) (api.BurstSettings, error) {
					cur.Mode = m
					return cur, nil
				}); err != nil {
				t.Fatal(err)
			}
		}
		e.hub.add("acme/web", 100, e.now.Add(time.Second), "queued", selfHosted, "queued") // the list has changed
		e.hub.edit(func() { e.hub.morePages = true })
		e.now = e.now.Add(10 * time.Second)
		mode(api.BurstOn) // not from off: the count stays
		e.read(2 * time.Minute)
		e.wants(3, 2, "")
		e.now = e.now.Add(10 * time.Second)
		mode(api.BurstOff)
		mode(api.BurstDryRun)
		e.wants(1, 0, "") // none of before
		e.hub.add("acme/web", 101, e.now.Add(time.Second), "queued", selfHosted, "queued")
		e.read(3 * time.Minute)
		if e.holds() == "" {
			t.Fatalf("the read is complete: %+v", e.status().Queue)
		}
		e.wants(1, 0, "")
	})
	t.Run("the clock is set back after switching on", func(t *testing.T) {
		e := start(t)
		on := func(m string) func(api.BurstSettings, func() (bool, error)) (api.BurstSettings, error) {
			return func(cur api.BurstSettings, _ func() (bool, error)) (api.BurstSettings, error) {
				cur.Mode = m
				return cur, nil
			}
		}
		for _, m := range []string{api.BurstOff, api.BurstDryRun} { // by a clock two minutes ahead
			if err := e.s.Store.UpdateBurstSettings(t.Context(), "", store.ActorDashboard, e.now.Add(2*time.Minute), on(m)); err != nil {
				t.Fatal(err)
			}
		}
		e.hub.add("acme/web", 100, e.now.Add(time.Second), "queued", selfHosted, "queued") // the list has changed
		e.hub.edit(func() { e.hub.morePages = true })
		e.wants(3, 0, "")
		e.now = e.now.Add(100 * time.Second) // no read since, so that time is still stored
		e.wants(3, 3, api.BurstReasonStale)
		for m := 2; m <= 4; m++ { // the clock gets to that time in between
			e.hub.add("acme/web", int64(100+m), e.now.Add(time.Second), "queued", selfHosted, "queued")
			e.read(time.Duration(m) * time.Minute)
			e.wants(3, 2, "")
		}
	})
	t.Run("runs that only the last read skipped", func(t *testing.T) {
		const n = 40
		e := newQueueEnv(t, "acme/web")
		e.appPace()
		b := burstDryRun()
		b.MaxVMs, b.MaxVMHoursPerDay, b.MaxUSDPerDay = n, 1000, 1000
		b.Pools = []api.BurstPool{{Repos: []string{"acme/web"}, Group: "ci", Labels: []string{"self-hosted", "linux", "big"}}}
		if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			e.hub.add("acme/web", int64(i+1), e.t0.Add(-20*time.Minute), "queued", b.Pools[0].Labels, "queued")
		}
		e.full()
		e.read(time.Minute)
		e.wants(n, 0, "")
		// GitHub is slow, so the read ends at its time limit. What it skipped
		// is 60 s old, which holds no stop.
		e.hub.edit(func() { e.hub.gate = func(string) { e.pass(2500 * time.Millisecond) } })
		e.read(2 * time.Minute)
		if b := e.burst(); e.holds() != "" || b.EarlierRead == nil || b.Wanted != n || b.Kept != b.EarlierRead.Jobs {
			t.Fatalf("stops held: %q, %+v, earlier read %+v", e.holds(), b, b.EarlierRead)
		}
	})
	t.Run("a list that was skipped", func(t *testing.T) {
		e := start(t)
		// A second repository is watched, and the lists of the first take over
		// half of the read's time.
		if err := e.s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{"acme/web", "acme/zoo"}); err != nil {
			t.Fatal(err)
		}
		e.hub.edit(func() {
			e.hub.paths = nil
			e.hub.gate = func(p string) {
				if strings.HasPrefix(p, "/repos/acme/web/actions/runs?") {
					e.pass(2500 * time.Millisecond)
				}
			}
		})
		e.read(2 * time.Minute)
		if q := e.status().Queue; !q.ListCapped || q.RunsUnread != 0 || slices.ContainsFunc(e.hub.paths, func(p string) bool { return strings.HasPrefix(p, "/repos/acme/zoo/") }) {
			t.Fatalf("the second list was not skipped: %+v, %q", q, e.hub.paths)
		}
		e.wants(3, 2, "")
	})
	t.Run("stale", func(t *testing.T) {
		e := start(t)
		e.now = e.now.Add(store.QueueStaleAfter + time.Second)
		e.wants(3, 3, api.BurstReasonStale)
	})
}

func (e *queueEnv) burst() *api.BurstState {
	e.Helper()
	ov, err := e.s.computeOverview(e.Context(), "1h", time.Hour)
	if err != nil || ov.Burst == nil {
		e.Fatalf("no decision: %v", err)
	}
	return ov.Burst
}

func (e *queueEnv) wants(wanted, kept int, reason string) {
	e.Helper()
	if b := e.burst(); b.Wanted != wanted || b.Kept != kept || b.Reason != reason {
		e.Fatalf("burst %+v, want %d with %d kept, reason %q", b, wanted, kept, reason)
	}
}
