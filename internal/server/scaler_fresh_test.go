//go:build !windows

package server

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// pass is a minute with a decision of the loop's own, and no full sync: the
// runner lists stay as old as they are. read: the queue was read right before.
func (l *liveFixture) pass(read bool) {
	l.t.Helper()
	for range 3 {
		l.e.advance(20 * time.Second)
		l.beat()
	}
	if read {
		l.exec(`UPDATE jobs SET synced_at = ? WHERE status <> 'completed'`, l.e.now().Unix())
		l.queueRead(l.e.now())
	}
	l.decideNow()
}

func (l *liveFixture) decideNow() {
	l.t.Helper()
	l.e.srv.decideNow(l.t.Context())
	l.e.srv.Wait()
	l.look()
}

// asked is how many requests GitHub got.
func (l *liveFixture) asked() (n int) {
	l.hub(func() { n = l.gh.asked })
	return n
}

// seen is a job that the read of the queue made now is the first to see.
func (l *liveFixture) seen() int64 {
	l.t.Helper()
	id := l.job("queued", "", 0)
	l.exec(`UPDATE state SET value_json = json_remove(value_json, '$.ready."'||?||'"') WHERE key = 'scaler'`, id)
	return id
}

// refusedRow is the newest row with that reason.
func (l *liveFixture) refusedRow(why string) (a api.ScalerAction, n int) {
	l.t.Helper()
	for _, r := range l.read().Actions {
		if r.Refused == why {
			if n++; n == 1 {
				a = r
			}
		}
	}
	return a, n
}

// The full sync does not come: a stop goes within a minute of being due, and
// GitHub is asked for nothing before.
func TestScalerStopsOnItsOwnTimer(t *testing.T) {
	l := idling(t)
	before := l.asked()
	for range 4 {
		if len(l.az.calls()) == 0 && l.asked() != before {
			t.Fatal("GitHub was asked with nothing due")
		}
		l.pass(true)
	}
	l.wantSent("deallocate 1")
	a := l.auto()[0]
	if late := a.SentAt.Sub(*a.DueAt); late < 0 || late > scalerEvery {
		t.Errorf("sent %s after it was due", late)
	}
}

// A job first seen at a read is started for two to three minutes later.
func TestScalerStartsOnItsOwnTimer(t *testing.T) {
	l := waiting(t)
	l.exec(`DELETE FROM jobs`)
	l.pass(true)
	l.e.advance(time.Second)
	l.seen()
	from := l.e.now()
	l.queueRead(from)
	l.decideNow()
	before := l.asked()
	for range 2 {
		l.pass(true)
	}
	if n := l.asked() - before; n != 0 {
		t.Errorf("%d requests before the wait was over", n)
	}
	l.wantSent()
	l.pass(true)
	l.wantSent("start 1", "start 2")
	if d := l.auto()[0].SentAt.Sub(from); d < 2*time.Minute || d > 3*time.Minute+time.Second {
		t.Errorf("sent after %s", d)
	}
}

// The list still says queued, the job itself says otherwise: nothing starts,
// nobody is asked again before a later read lists it again, and it holds back
// no stop. In a dry run too.
func TestScalerFalseWait(t *testing.T) {
	for _, live := range []bool{true, false} {
		l := waiting(t)
		l.live(live, live)
		l.hub(func() { l.gh.job[l.jobs] = "in_progress" })
		l.pass(true)
		before := l.asked()
		l.pass(false) // no read since
		if n := l.asked() - before; n != 0 {
			t.Errorf("live %v: asked %d times more", live, n)
		}
		l.wantSent()
		l.wantRows()

		// 2 works, so the job could only go to 1.
		l = idling(t)
		l.live(live, live)
		l.hub(func() { l.agent[1], l.runner[1].Busy = true, true })
		id := l.job("queued", "", time.Hour)
		l.hub(func() { l.gh.job[id] = "completed" })
		for range 3 {
			l.pass(true)
		}
		if live {
			l.wantSent("deallocate 1")
		} else if l.wantRows("stop 1"); len(l.az.calls()) != 0 {
			t.Error("a dry run sent something")
		}
	}
}

// The run waits for its concurrency group: nothing starts for its job, and the
// job keeps on the one machine it needs, not all.
func TestScalerHeldRunKeepsOne(t *testing.T) {
	l := waiting(t)
	l.hub(func() { l.gh.runs = "pending" })
	l.pass(true)
	l.wantSent()
	l.wantRows()

	l = idling(t)
	l.hub(func() { l.labels[1] = sizeS })
	l.groups(l.e.now())
	l.job("queued", "", time.Hour)
	l.hub(func() { l.gh.runs = "pending" })
	for range 3 {
		l.pass(true)
	}
	if got := l.az.calls(); len(got) != 1 {
		t.Errorf("sent %q, want one stop", got)
	}
}

// What waits was read too long ago: no start and no stop, however current the
// full sync calls itself. The record says what would have been done, once.
func TestScalerJobsStale(t *testing.T) {
	slowed := func(l *liveFixture) {
		until := l.e.now().Add(time.Hour)
		l.status(func(g *api.GitHubStatus) { g.CurrentUntil = &until })
		if gh, err := l.e.st.JobGitHubStatus(t.Context()); err != nil || gh.Stale {
			t.Fatalf("the full sync is stale: %v", err)
		}
	}
	for _, c := range []struct {
		age time.Duration
		ok  bool
	}{{store.QueueStaleAfter - time.Second, true}, {store.QueueStaleAfter + time.Second, false}, {7 * time.Minute, false}} {
		for _, live := range []bool{true, false} {
			l := waiting(t)
			l.live(live, live)
			for range 7 {
				l.e.advance(time.Minute)
			}
			slowed(l)
			l.queueRead(l.e.now().Add(-c.age))
			l.exec(`UPDATE jobs SET synced_at = ?`, l.e.now().Add(-c.age).Unix())
			l.decideNow()
			l.e.advance(time.Second)
			l.decideNow()
			a, n := l.refusedRow("jobs_stale")
			switch {
			case c.ok && live:
				l.wantSent("start 1", "start 2")
			case c.ok:
				l.wantRows("start 1", "start 2")
			case n != 2 || a.Action != "start" || a.MachineID == "" || len(a.Demand) != 1 || a.WaitedS == nil || a.EndedAt == nil:
				t.Errorf("%s, live %v: %d rows, %+v", c.age, live, n, a)
			}
			if !c.ok {
				l.wantSent()
				if st := l.read(); !st.Stale || st.GitHubAsOf == nil || !st.AsOf.After(st.GitHubAsOf.Add(c.age-time.Second)) || st.DryRunUSD != 0 {
					t.Errorf("status %+v", st)
				}
			}
		}
	}

	l := idling(t)
	for range 5 { // due after one; the last read gets too old
		l.pass(false)
		if len(l.az.calls()) > 0 {
			break
		}
	}
	if len(l.az.calls()) > 0 {
		l = idling(t)
		l.queueRead(l.e.now().Add(-store.QueueStaleAfter))
		for range 3 {
			l.pass(false)
		}
	}
	l.wantSent()
	if a, n := l.refusedRow("jobs_stale"); n != 1 || a.Action != "stop" || a.MachineID != l.id[0] || a.IdleS == nil || *a.IdleS < 600 || a.Kind != api.ScalerAuto {
		t.Errorf("%d rows, %+v", n, a)
	}
	l.wantAlerts("jobs_stale")
	at := l.e.now().Add(-7 * time.Minute)
	if err := l.e.st.SaveQueueRead(t.Context(), api.QueueRead{ReadAt: &at, Failed: true, LastError: "acme/web: list queued runs: HTTP 403"}); err != nil {
		t.Fatal(err)
	}
	if text := l.read().Alerts[0].Text; !strings.Contains(text, "7 minutes") || !strings.Contains(text, "for acme/web.") || !strings.Contains(text, "1 machine.") {
		t.Errorf("alert %q", text)
	}
	l.queueRead(l.e.now())
	l.wantAlerts() // at once
	l.pass(true)
	l.wantSent("deallocate 1")
}

// Nobody can tell what waits for ten minutes: that is said although nothing is
// known to be held back.
func TestScalerBlindAlert(t *testing.T) {
	l := newLiveFixture(t)
	l.live(false, true) // no stop is wanted, and nothing waits
	l.queueRead(l.e.now().Add(-store.QueueStaleAfter))
	for range 9 {
		l.pass(false)
	}
	l.wantAlerts()
	for range 3 {
		l.pass(false)
	}
	l.wantAlerts("jobs_stale")
	l.queueRead(l.e.now())
	l.wantAlerts()
}

// The read of the queue gets too old between the decision and the stop.
func TestScalerJobsStaleBeforeTheStop(t *testing.T) {
	l := idling(t)
	l.az.set(func() {
		l.az.during = func(string) {
			at := l.e.now().Add(-store.QueueStaleAfter - time.Second)
			if err := l.e.st.SaveQueueRead(t.Context(), api.QueueRead{ReadAt: &at}); err != nil {
				t.Error(err)
			}
		}
	})
	for range 3 {
		l.pass(true)
	}
	l.wantSent()
	if got := l.refusal(0, "stop"); got != "jobs_stale" {
		t.Errorf("refusal %q", got)
	}
}

// An old runner list says nothing, and it can't be read again: no action, and
// the row says which one it would have been.
func TestScalerRunnersStale(t *testing.T) {
	for _, live := range []bool{true, false} {
		l := idling(t)
		l.live(live, live)
		l.hub(func() { l.gh.down = true })
		for range 5 {
			l.pass(true)
		}
		l.wantSent()
		a, n := l.refusedRow("runners_stale")
		if n < 1 || a.Action != "stop" || a.IdleS == nil || *a.IdleS < 600 || a.EndedAt == nil {
			t.Errorf("live %v: %d rows, %+v", live, n, a)
		}
		if live {
			l.wantAlerts("runners_stale 1")
			l.hub(func() { l.gh.down = false })
			l.pass(true)
			l.wantSent("deallocate 1")
			l.wantAlerts()
		}
	}
	// The fresh list says that the machine works.
	l := idling(t)
	l.hub(func() { l.gh.busy[101] = true })
	for range 5 {
		l.pass(true)
	}
	l.wantSent()
	if _, n := l.refusedRow("runners_stale"); n != 0 {
		t.Errorf("%d rows for a list that was read", n)
	}
	l = waiting(t)
	l.hub(func() { l.gh.down = true })
	for range 3 {
		l.pass(true)
	}
	l.wantSent()
	if a, _ := l.refusedRow("runners_stale"); a.Action != "start" || len(a.Demand) != 1 {
		t.Errorf("%+v", a)
	}
}

// With a person's login a dry run reads nothing more, and says so.
func TestScalerDryRunWithALogin(t *testing.T) {
	f := newScalerFixture(t)
	f.off(0)
	f.off(1)
	f.minute()
	f.job("queued", "", time.Hour)
	f.minute()
	f.wantRows("start 1", "start 2")
	for _, a := range f.read().Actions {
		if a.Detail != notCheckedAgain {
			t.Errorf("%+v", a)
		}
	}
	f.exec(`DELETE FROM scaler_actions`)
	f.e.advance(2 * time.Minute)
	f.exec(`UPDATE jobs SET synced_at = ?`, f.e.now().Unix())
	f.queueRead(f.e.now())
	f.e.srv.decideNow(t.Context())
	f.wantRows("start 1 runners_stale", "start 2 runners_stale")
}

// Two old runs that GitHub lists as queued and that have no jobs (#646): they
// are no demand, whatever read them. Through the poller.
func TestScalerRunsWithoutJobs(t *testing.T) {
	for _, live := range []bool{true, false} {
		l := idling(t)
		l.live(live, live)
		hub := &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
		for i, name := range []string{"CI", "Auto-merge"} {
			at := l.e.now().Add(-time.Duration(3+i) * time.Hour)
			hub.add("acme/web", int64(50+i), at, "queued", nil).run.Name = name
		}
		l.hub(func() { l.runs = hub })
		srv := l.e.srv
		if _, err := srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		l.groups(l.e.now())
		for range 4 {
			l.pass(false)
			if _, err := srv.queueCycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			l.e.advance(time.Second)
			l.decideNow()
		}
		var n int
		if err := l.e.st.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE id IN (50, 51) AND status = 'queued'`).Scan(&n); err != nil || n != 2 {
			t.Fatalf("%d of the runs are stored, %v", n, err)
		}
		gh, err := l.e.st.JobGitHubStatus(t.Context())
		if err != nil || gh.Stale || gh.Queue == nil || gh.Queue.Stale || gh.LastError != "" || gh.Queue.LastError != "" {
			t.Errorf("the sync: %+v %+v %v", gh, gh.Queue, err)
		}
		if live {
			l.wantSent("deallocate 1")
		} else {
			l.wantSent()
			if !slices.Contains(l.rows(), "stop 1") {
				t.Errorf("rows %q", l.rows())
			}
		}
		for _, a := range l.read().Actions {
			if a.Action == "start" || a.Refused == "work_waits" {
				t.Errorf("live %v: %+v", live, a)
			}
		}
	}
}

// Two stops are being checked at the same moment, each found right without the
// other, and only one may go.
func TestScalerTwoStopsAtOnce(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.labels[1] = sizeS })
	l.groups(l.e.now())
	l.live(true, false) // one of the two has to stay on
	l.job("completed", "", time.Hour)
	l.e.advance(2 * time.Minute)
	l.beat()
	l.sync()
	var both atomic.Int32
	l.e.srv.scaler.checking = func() {
		both.Add(1)
		for i := 0; i < 500 && both.Load() < 2; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}
	rows := []api.ScalerAction{}
	for _, id := range l.id {
		rows = append(rows, api.ScalerAction{At: l.e.now(), MachineID: id, Action: "stop", Kind: api.ScalerAuto})
	}
	l.e.srv.act(rows)
	l.e.srv.Wait()
	if got := l.az.calls(); len(got) != 1 || both.Load() != 2 {
		t.Errorf("sent %q, want one stop; %d were checked at once", got, both.Load())
	}
	why := []string{}
	for _, r := range l.e.srv.scaler.refused {
		why = append(why, r.why.Reason)
	}
	if !slices.Equal(why, []string{"last_on"}) {
		t.Errorf("refused %q", why)
	}
}
