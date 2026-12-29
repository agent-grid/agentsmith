//go:build !windows

package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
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

// quiet lets d pass with every agent reporting: after a longer silence the idle
// clocks begin again, since these agents don't say how long they are up.
func (l *liveFixture) quiet(d time.Duration) {
	l.t.Helper()
	for ; d > 0; d -= 20 * time.Second {
		l.e.advance(min(d, 20*time.Second))
		l.beat()
	}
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
	l.wantSent("start 1")
	if d := l.auto()[0].SentAt.Sub(from); d < 2*time.Minute || d > 3*time.Minute+time.Second {
		t.Errorf("sent after %s", d)
	}
}

// The list still says queued, the job itself says otherwise: nothing starts,
// nobody is asked again before a later read lists it again. A confirmed
// completion also lets a decision stop a machine that the long wait kept on. The
// stop itself is not sent while GitHub still lists the job: two answers are none.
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
		before, lists := l.asked(), l.reads()
		for range 3 {
			l.pass(true)
		}
		if n := l.asked() - before - (l.reads() - lists); n == 0 {
			t.Errorf("live %v: no check of a job holding back a stop", live)
		}
		l.wantSent()
		if !live {
			l.wantRows("stop 1")
		} else if got := l.refusal(0, "stop"); got != scaler.WorkWaits {
			t.Errorf("the stop was refused for %q", got)
		}
	}
}

// The run waits for its concurrency group: nothing starts for its job, and a
// decision keeps on the one machine that the job needs, not all. No machine is
// really stopped that the job could go to.
func TestScalerHeldRunKeepsOne(t *testing.T) {
	l := waiting(t)
	l.hub(func() { l.gh.runs = "pending" })
	l.pass(true)
	l.wantSent()
	l.wantRows()

	for _, live := range []bool{true, false} {
		l = idling(t)
		l.live(live, live)
		l.hub(func() { l.labels[1] = sizeS })
		l.groups(l.e.now())
		l.job("queued", "", time.Hour)
		l.hub(func() { l.gh.runs = "pending" })
		for range 3 {
			l.pass(true)
		}
		l.wantSent()
		stops := 0
		for i := range l.id {
			if l.refusal(i, "stop") == scaler.WorkWaits {
				stops++
			}
		}
		if rows := l.rows(); !live {
			stops = len(rows)
		}
		if stops != 1 {
			t.Errorf("live %v: %d stops were tried, want one: %q", live, stops, l.rows())
		}
	}
}

// GitHub lists a run as held while one of its jobs is, and gives its others to
// runners all the same. So a queued job starts a machine when another of the same
// attempt explains the status of the run or shows that it was let go. The start is
// in the log with the reason, one for any other job is not.
func TestScalerStartsForAHeldRun(t *testing.T) {
	const line = "start for a queued job of a held run"
	for name, c := range map[string]struct {
		run, beside, runner string
		change              string // of the job beside it
		why                 string // in the log; "": nothing starts
		plain               bool   // it starts as ever, without that line
		read                string // the last read of the run: "with" the job beside it, "without" it; "": not known
	}{
		"one is pending":             {run: "pending", beside: "pending", why: siblingHeld},
		"one waits for an approval":  {run: "waiting", beside: "waiting", why: siblingHeld},
		"one is requested":           {run: "requested", beside: "requested", why: siblingHeld},
		"one runs":                   {run: "pending", beside: "in_progress", runner: "build-9-a", why: siblingRan},
		"one had a runner":           {run: "waiting", beside: "completed", runner: "build-9-a", why: siblingRan},
		"all are queued":             {run: "pending", beside: "queued"},
		"one never had a runner":     {run: "pending", beside: "completed"},
		"one of the attempt before":  {run: "pending", beside: "completed", runner: "build-9-a", change: "run_attempt = 1"},
		"held in the attempt before": {run: "pending", beside: "pending", change: "run_attempt = 1"},
		"a copy from the attempt before": {run: "pending", beside: "completed", runner: "build-9-a",
			change: "started_at = created_at - 600"},
		"one of another run":                         {run: "pending", beside: "pending", change: "run_id = 3"},
		"held, says the last read":                   {run: "pending", beside: "pending", read: "with", why: siblingHeld},
		"held, but the last read left it out":        {run: "pending", beside: "pending", read: "without"},
		"one runs, though the last read left it out": {run: "pending", beside: "in_progress", runner: "build-9-a", read: "without", why: siblingRan},
		"the run is queued":                          {run: "queued", beside: "pending", plain: true},
		"the run is in progress":                     {run: "in_progress", beside: "pending", plain: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := waiting(t)
			job := l.jobs
			beside := l.job(c.beside, c.runner, time.Hour)
			l.exec(`UPDATE jobs SET run_attempt = 2`)
			if c.beside == "completed" || c.beside == "in_progress" {
				l.exec(`UPDATE jobs SET started_at = created_at + 5 WHERE id = ?`, beside)
			}
			if c.change != "" {
				l.exec(`UPDATE jobs SET `+c.change+` WHERE id = ?`, beside)
			}
			l.hub(func() { l.gh.runs, l.gh.attempt = c.run, 2 })
			var out bytes.Buffer
			l.e.srv.Log = slog.New(slog.NewTextHandler(&out, nil))
			for range 3 {
				l.e.advance(20 * time.Second)
				l.beat()
			}
			now := l.e.now().Unix()
			l.exec(`UPDATE jobs SET synced_at = ? WHERE status <> 'completed'`, now)
			if c.read != "" {
				l.exec(`INSERT INTO runs (id, repo, workflow_name, status, run_attempt, created_at, updated_at, jobs_synced_updated_at, jobs_synced_attempt, jobs_read_at)
					VALUES (1, 'acme/web', 'CI', ?1, 2, ?2, ?2, ?2, 2, ?2)`, c.run, now)
			}
			if c.read == "without" {
				l.exec(`UPDATE jobs SET synced_at = ? WHERE id = ?`, now-60, beside)
			}
			l.queueRead(l.e.now())
			l.decideNow()
			l.e.srv.Wait()
			if c.why == "" && !c.plain {
				l.wantSent()
				l.wantRows()
			} else {
				l.wantSent("start 1")
			}
			log := out.String()
			if c.why == "" {
				if strings.Contains(log, line) {
					t.Errorf("log %q", log)
				}
				return
			}
			rows := l.auto()
			if len(rows) != 1 {
				t.Fatalf("rows %+v", rows)
			}
			want := fmt.Sprintf("%s\" row=%d machine_id=%s try=1 job=%d run=1 run_status=%s ready_because=%s\n", line, rows[0].ID, l.id[0], job, c.run, c.why)
			if strings.Count(log, line) != 1 || !strings.Contains(log, want) {
				t.Errorf("log %q, want one line with %q", log, want)
			}
		})
	}
}

// A job over the limit that is ready keeps every ordinary machine on for as long as
// it waits, also one that can't serve it. The queued job of a held run does so too
// once it counts as ready. While the run waits as a whole it keeps only the one
// machine that it needs.
func TestScalerReadyJobOfAHeldRunKeepsAll(t *testing.T) {
	for beside, sent := range map[string][]string{"": {"deallocate 1"}, "pending": nil} {
		l := idling(t)
		l.hub(func() {
			l.labels[0], l.labels[1] = []string{"self-hosted", "linux", "docs"}, sizeS
			l.gh.runs = "pending"
		})
		l.job("queued", "", time.Hour)
		if beside != "" {
			l.job(beside, "", time.Hour)
		}
		for range 3 {
			l.minute()
		}
		l.wantSent(sent...)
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
				l.wantSent("start 1")
			case c.ok:
				l.wantRows("start 1")
			case n != 1 || a.Action != "start" || a.MachineID == "" || len(a.Demand) != 1 || a.WaitedS == nil || a.EndedAt == nil:
				t.Errorf("%s, live %v: %d rows, %+v", c.age, live, n, a)
			}
			if !c.ok {
				l.wantSent()
				if !live {
					l.wantAlerts() // nothing would have been done anyway
				}
				if st := l.read(); !st.Stale || st.QueueReadAt == nil || st.QueueAgeS == nil || *st.QueueAgeS < int64(c.age/time.Second) || st.DryRunUSD != 0 {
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
	l.queueState(api.QueueRead{ReadAt: &at, Failed: true, LastError: "acme/web: list queued runs: HTTP 403"})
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
			l.queueRead(l.e.now().Add(-store.QueueStaleAfter - time.Second))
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
		l.groups(l.e.now().Add(-time.Minute)) // too old when the stop is due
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
			// Whom the groups allow comes from the full sync alone, and that is
			// known for some minutes only: it read them, too long ago for the rest.
			l.groups(l.e.now().Add(-scalerListAge - time.Second))
			l.hub(func() { l.gh.down = false })
			before := l.reads()
			l.pass(true) // a list is asked for once in 90 s, also when that failed
			l.pass(true)
			l.wantSent("deallocate 1")
			if l.reads() == before {
				t.Error("stopped on an old list")
			}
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
	f.wantRows("start 1")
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
	// Only the first machine had an assignment before the lists aged out.
	f.wantRows("start 2 power_unknown", "start 1 runners_stale")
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

// lastTwo is a fixture whose machines are both due to be stopped, while one has
// to stay on, and the stops of both, as if decided without each other.
func lastTwo(t *testing.T) (*liveFixture, []api.ScalerAction) {
	l := idling(t)
	l.hub(func() { l.labels[1] = sizeS })
	l.live(true, false)
	l.job("completed", "", time.Hour)
	l.quiet(2 * time.Minute)
	l.sync()
	rows := []api.ScalerAction{}
	for _, id := range l.id {
		rows = append(rows, api.ScalerAction{At: l.e.now(), MachineID: id, Action: "stop", Kind: api.ScalerAuto})
	}
	return l, rows
}

func (l *liveFixture) refusedWhy() []string {
	why := []string{}
	for _, r := range l.e.srv.scaler.refused {
		why = append(why, r.why.Reason)
	}
	return why
}

// Two machines are held at once and only one may go: a held one is no capacity
// for the other, so neither goes.
func TestScalerTwoStopsAtOnce(t *testing.T) {
	for want, change := range map[string]func(*liveFixture){
		"last_on": func(*liveFixture) {},
		"min_on": func(l *liveFixture) {
			l.set(func(s *api.ScalerSettings) {
				l.setUp(s)
				s.StopEnabled, s.MinOn = true, []api.ScalerMinOn{{Labels: []string{"linux"}, On: 1}}
			})
		},
		"work_waits": func(l *liveFixture) { l.job("queued", "", 90*time.Second) },
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			l, rows := lastTwo(t)
			change(l)
			for _, id := range l.id {
				if _, err := l.heldID(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			l.e.srv.act(rows)
			l.e.srv.Wait()
			l.wantSent()
			if why := l.refusedWhy(); len(why) != 2 || !slices.Contains(why, want) {
				t.Errorf("refused %q", why)
			}
		})
	}
}

// twoAtOnce has both rows checked at the same moment: one is sent, and the
// other refused for want.
func twoAtOnce(l *liveFixture, rows []api.ScalerAction, want string) {
	t := l.t
	t.Helper()
	var before, locked atomic.Int32
	meet := func(n *atomic.Int32, tries int) {
		n.Add(1)
		for i := 0; i < tries && n.Load() < 2; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}
	l.e.srv.scaler.checking = func(inside bool) {
		if inside {
			meet(&locked, 30)
		} else {
			meet(&before, 1000)
		}
	}
	l.e.srv.act(rows)
	l.e.srv.Wait()
	if got := l.az.calls(); len(got) != 1 || before.Load() != 2 {
		t.Errorf("sent %q, want one; %d were checked at once", got, before.Load())
	}
	if why := l.refusedWhy(); !slices.Equal(why, []string{want}) {
		t.Errorf("refused %q", why)
	}
}

// The read of the queue gets too old while the stop waits for its turn.
func TestScalerJobsStaleAtTheLock(t *testing.T) {
	l, rows := lastTwo(t)
	l.queueRead(l.e.now().Add(-store.QueueStaleAfter + time.Second))
	l.exec(`UPDATE jobs SET synced_at = synced_at - 1000`)
	l.e.srv.scaler.checking = func(inside bool) {
		if !inside {
			l.e.advance(2 * time.Second)
		}
	}
	l.e.srv.act(rows[:1])
	l.e.srv.Wait()
	l.wantSent()
	if why := l.refusedWhy(); !slices.Equal(why, []string{"jobs_stale"}) {
		t.Errorf("refused %q", why)
	}
}

// The queue read is new, but the list of a repository or the jobs of an open run
// that it left out get over 90 seconds old while the stop waits for its turn.
func TestScalerOldPartOfTheReadAtTheLock(t *testing.T) {
	for name, change := range map[string]func(l *liveFixture, at int64){
		"list": func(l *liveFixture, at int64) {
			l.exec(`UPDATE state SET value_json = json_set(value_json, '$.read_at."acme/web"', ?) WHERE key = 'github_queue_lists'`, at)
		},
		"run": func(l *liveFixture, at int64) {
			l.exec(`INSERT INTO runs (id, repo, workflow_name, status, run_attempt, created_at, updated_at, jobs_synced_updated_at, jobs_synced_attempt, jobs_read_at)
				VALUES (901, 'acme/web', 'CI', 'in_progress', 1, ?1, ?1, ?1, 1, ?1)`, at)
		},
	} {
		for wait, want := range map[time.Duration]string{0: "", 2 * time.Second: "queue_not_read"} {
			l, rows := lastTwo(t)
			change(l, l.e.now().Add(-store.QueueStaleAfter+time.Second).Unix())
			l.e.srv.scaler.checking = func(inside bool) {
				if !inside {
					l.e.advance(wait)
				}
			}
			l.e.srv.act(rows[:1])
			l.e.srv.Wait()
			why := l.refusedWhy()
			if want == "" {
				l.wantSent("deallocate 1")
			} else if l.wantSent(); !slices.Equal(why, []string{want}) {
				t.Errorf("%s: refused %q", name, why)
			}
		}
	}
}

// A runner list is used for 90 seconds and read again after that, once.
func TestScalerListAge(t *testing.T) {
	for age, want := range map[time.Duration]int{scalerListAge - time.Second: 0, scalerListAge + time.Second: 1} {
		l := idling(t)
		l.live(false, false)
		l.quiet(2 * time.Minute)
		l.sync()
		l.groups(l.e.now().Add(-age))
		before := l.reads()
		l.decideNow()
		if n := l.reads() - before; n != want {
			t.Errorf("a list %s old: read %d times, want %d", age, n, want)
		}
		if !slices.Contains(l.rows(), "stop 1") {
			t.Errorf("a list %s old: rows %q", age, l.rows())
		}
		l.quiet(scalerListAge - time.Second)
		l.queueRead(l.e.now())
		l.exec(`DELETE FROM scaler_actions`) // due again
		before = l.reads()
		l.decideNow()
		if n := l.reads() - before; want == 1 && n != 0 {
			t.Errorf("read again after %s", scalerListAge-time.Second)
		}
	}
}

// An old list says neither that a runner without an agent can take over, nor
// that it can't take the job that waits.
func TestScalerOldListWithoutAgent(t *testing.T) {
	l := newLiveFixture(t)
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for age, online := range map[time.Duration]bool{scalerListAge: true, scalerListAge + time.Second: false} {
		p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
		if err != nil {
			t.Fatal(err)
		}
		p.listing.noAgent = []listedRunner{{scope: "acme/web", id: 900, name: "own-1", labels: sizeS, listRead: listRead{at: l.e.now().Add(-age), fresh: true}}}
		l.e.srv.newestLists(l.e.now(), &p, true)
		in, err := l.e.srv.scalerInput(t.Context(), l.e.now(), p, settings, scalerLast{})
		if err != nil {
			t.Fatal(err)
		}
		s := in.Machines[len(in.Machines)-1].Slots
		if len(s) != 1 || s[0].Online != online || !s[0].Free {
			t.Errorf("a list %s old: %+v", age, s)
		}
	}
}

// A job that did not wait when it was asked for is demand again once a later
// read lists it.
func TestScalerJobWaitsAgain(t *testing.T) {
	l := waiting(t)
	l.hub(func() { l.gh.job[l.jobs] = "completed" })
	l.pass(true)
	l.wantSent()
	l.hub(func() { delete(l.gh.job, l.jobs) })
	l.pass(true)
	l.wantSent("start 1")
}

// GitHub can't say whether the job still waits: nothing starts, the row says
// what would have been, and the next decision asks again.
func TestScalerJobUnreadable(t *testing.T) {
	for _, live := range []bool{true, false} {
		l := waiting(t)
		l.live(live, live)
		l.hub(func() { l.gh.noJobs = true })
		l.pass(true)
		l.pass(true)
		l.wantSent()
		a, n := l.refusedRow("github_unreadable")
		if n == 0 || a.Action != "start" || a.MachineID == "" || len(a.Demand) != 1 || a.EndedAt == nil {
			t.Errorf("live %v: %d rows, %+v", live, n, a)
		}
		l.hub(func() { l.gh.noJobs = false })
		l.pass(true)
		if live {
			l.wantSent("start 1")
		} else if rows := l.rows(); !slices.Contains(rows, "start 1") {
			t.Errorf("rows %q", rows)
		}
	}
}

// At most 5 jobs are asked for in a minute, however many wait and however many
// decisions there are.
func TestScalerAsksForFewJobs(t *testing.T) {
	l := waiting(t)
	l.live(false, false)
	for range 30 {
		id := l.job("queued", "", time.Hour)
		l.hub(func() { l.gh.job[id] = "completed" })
	}
	l.hub(func() { l.gh.job[1] = "completed" })
	l.e.advance(time.Second)
	before, lists := l.asked(), l.reads()
	l.decideNow()
	if n := l.asked() - before - (l.reads() - lists); n != scalerAsks {
		t.Errorf("asked for %d jobs, want %d", n, scalerAsks)
	}
	if a, n := l.refusedRow("job_not_checked"); n == 0 || a.Action != "start" || slices.Contains(l.rows(), "start 1") {
		t.Errorf("started for a job nobody confirmed: %q", l.rows())
	}
	l.e.advance(30 * time.Second)
	before = l.asked()
	l.decideNow()
	if n := l.asked() - before; n != 0 {
		t.Errorf("%d requests more in the same minute", n)
	}
	l.e.advance(31 * time.Second)
	before, lists = l.asked(), l.reads()
	l.decideNow()
	if n := l.asked() - before - (l.reads() - lists); n != scalerAsks {
		t.Errorf("asked for %d jobs a minute later, want %d", n, scalerAsks)
	}
}

// A job whose run is held back was asked for, so it is being handed out to
// nobody: it keeps on one machine at once, not all for its first minute.
func TestScalerHeldRunIsNotJustReady(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.labels[1], l.gh.runs = sizeS, "pending" })
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.WaitS = 30 })
	l.quiet(2 * time.Minute)
	l.sync()
	l.job("queued", "", 40*time.Second)
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stops := func() (n int) {
		p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
		if err != nil {
			t.Fatal(err)
		}
		var last scalerLast
		if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
			t.Fatal(err)
		}
		in, err := l.e.srv.scalerInput(t.Context(), l.e.now(), p, settings, last)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range scaler.Decide(in).Actions {
			if a.Stop {
				n++
			}
		}
		return n
	}
	if n := stops(); n != 0 {
		t.Errorf("%d stops while the job may be handed out", n)
	}
	l.e.srv.scaler.said[l.jobs] = jobSaid{at: l.e.now(), state: jobHeld}
	if n := stops(); n != 1 {
		t.Errorf("%d stops with the run held back, want 1", n)
	}
}

// The full sync has used up its hourly allowance: the scaler reads from the
// queue read's.
func TestScalerReadsWithoutTheSyncsAllowance(t *testing.T) {
	l := idling(t)
	cred, _, err := l.e.srv.scalerCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.e.srv.editGitHubBudget(t.Context(), cred.BudgetKey, func(b *githubBudget) error {
		b.Minutes = map[int64]int{l.e.now().Truncate(time.Minute).Unix(): 1000000}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		l.pass(true)
	}
	l.wantSent("deallocate 1")
}

// A real start needs the App's token: with a login and an old list it says so.
func TestScalerLiveWithALogin(t *testing.T) {
	f := newScalerFixture(t)
	f.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) {
		return &fakePower{ends: f.e.now().Add(1000 * time.Hour)}, nil
	}
	f.off(0)
	f.off(1)
	f.minute()
	f.set(func(s *api.ScalerSettings) { (&liveFixture{scalerFixture: f}).setUp(s); s.StartEnabled = true })
	f.job("queued", "", time.Hour)
	f.e.advance(2 * time.Minute)
	f.exec(`UPDATE jobs SET synced_at = ?`, f.e.now().Unix())
	f.queueRead(f.e.now())
	f.e.srv.decideNow(t.Context())
	f.e.srv.Wait()
	f.wantRows("start 2 power_unknown", "start 1 github_login")
}

// The loop decides at its start, then once in every, and at once when the queue
// was read.
func TestScalerDecideLoop(t *testing.T) {
	for _, by := range []string{"timer", "read"} {
		f := newScalerFixture(t)
		srv := f.e.srv
		if srv.scaler.every != time.Minute {
			t.Fatalf("every %s", srv.scaler.every)
		}
		if srv.scaler.every = time.Hour; by == "timer" {
			srv.scaler.every = 10 * time.Millisecond
		}
		select { // of the fixture's own reads
		case <-srv.scaler.wake:
		default:
		}
		decided := func() {
			t.Helper()
			for range 1000 {
				if at := f.read().AsOf; at != nil && at.Equal(f.e.now()) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("%s: no decision", by)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		f.e.advance(time.Second)
		go func() { defer close(done); srv.decideLoop(ctx) }()
		defer func() { cancel(); <-done }() // also when a check stops the test
		decided()
		f.e.advance(time.Second)
		if by == "read" {
			if err := srv.recordQueueSample(t.Context(), f.e.now()); err != nil {
				t.Error(err)
			}
		}
		decided()
		cancel()
		<-done
	}
}

// The full sync is paused, and the fast reads go on: what it last read of the
// runners is read again, or nothing is done.
func TestScalerWhileTheSyncIsPaused(t *testing.T) {
	paused := func() *liveFixture {
		l := idling(t)
		l.status(func(g *api.GitHubStatus) { g.PauseReason = api.GitHubPauseBudget })
		l.quiet(2 * time.Minute)
		l.queueRead(l.e.now())
		if gh, err := l.e.st.JobGitHubStatus(t.Context()); err != nil || !gh.Stale || gh.Queue.Stale {
			t.Fatalf("%+v %v", gh, err)
		}
		return l
	}
	l := paused()
	before := l.reads()
	l.decideNow()
	l.wantSent("deallocate 1")
	if l.reads() == before {
		t.Error("stopped on the sync's runner list")
	}

	l = paused()
	l.hub(func() { l.gh.busy[101] = true }) // since the sync's list
	l.decideNow()
	l.wantSent()

	l = paused()
	l.hub(func() { l.gh.down = true })
	l.decideNow()
	l.wantSent()
	if _, n := l.refusedRow("runners_stale"); n == 0 {
		t.Errorf("rows %q", l.rows())
	}

	// A job starts a machine on a fresh read of the list and of the job.
	l = waiting(t)
	l.status(func(g *api.GitHubStatus) { g.PauseReason = api.GitHubPauseBudget })
	l.hub(func() { l.gh.job[l.jobs] = "in_progress" })
	l.pass(true)
	l.pass(true)
	l.wantSent()
	l.hub(func() { delete(l.gh.job, l.jobs) })
	l.pass(true)
	l.wantSent("start 1")

	// So long that nobody knows any more whom the runner groups allow.
	l = idling(t)
	l.status(func(g *api.GitHubStatus) { g.PauseReason = api.GitHubPauseBudget })
	l.az.set(func() { l.az.quiet = true })
	l.live(false, false)
	for range 30 {
		l.pass(true)
	}
	l.live(true, true)
	l.pass(true)
	l.wantSent()
	if got := l.refusal(0, "stop"); got != "offers_unknown" {
		t.Errorf("refusal %q", got)
	}
}

// A fast read whose run listing is cut fails as a whole. The read before it
// counts for its 90 seconds, then nothing is done.
func TestScalerFastReadFails(t *testing.T) {
	l := idling(t)
	hub := &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
	l.hub(func() { l.runs = hub })
	if _, err := l.e.srv.pollCycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.live(false, false) // the machine gets due meanwhile
	hub.edit(func() { hub.fail = func(path string) bool { return strings.HasSuffix(path, "/actions/runs") } })
	for i := range 3 {
		l.pass(false)
		if _, err := l.e.srv.queueCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		gh, err := l.e.st.JobGitHubStatus(t.Context())
		if err != nil || !gh.Queue.Failed || gh.Queue.Stale != (i > 0) {
			t.Fatalf("read %d: %+v %v", i, gh.Queue, err)
		}
	}
	l.live(true, true)
	l.e.advance(time.Second)
	l.decideNow()
	l.wantSent()
	if a, n := l.refusedRow("queue_not_read"); n == 0 || a.Action != "stop" || a.Detail != "the last queue read failed" {
		t.Errorf("rows %q", l.rows())
	}
}

// The last read did not get to the job: only one before saw it. It starts
// nothing until a read has seen it again, and holds back the stop.
func TestScalerJobTheReadDidNotReach(t *testing.T) {
	for _, stop := range []bool{false, true} {
		l := waiting(t)
		if stop {
			l = idling(t)
			l.hub(func() { l.agent[1], l.runner[1].Busy = true, true }) // so it can only go to 1
			l.job("queued", "", time.Hour)
		}
		l.exec(`UPDATE jobs SET synced_at = synced_at - 60`)
		for range 3 { // the list itself is current
			for range 3 {
				l.e.advance(20 * time.Second)
				l.beat()
			}
			l.queueRead(l.e.now())
			l.decideNow()
		}
		l.wantSent()
		if st := l.read(); st.Stale {
			t.Error("the queue is stale")
		}
		if !stop {
			l.pass(true)
			l.wantSent("start 1")
		}
	}
}
