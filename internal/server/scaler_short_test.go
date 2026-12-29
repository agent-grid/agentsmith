//go:build !windows

package server

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// halfBack is build-1 with two runners, started for two jobs. One runner is
// back and has the first job.
func halfBack(t *testing.T, change func(*api.ScalerSettings)) (l *liveFixture, first, second int64) {
	t.Helper()
	l = newLiveFixtureN(t, 5)
	l.prices(.01, .02, .03, .04, .05)
	l.live(false, false)
	l.hub(func() { l.second = &store.RunnerState{OS: "Linux"} })
	l.beat()
	for i := range 5 {
		l.off(i)
	}
	l.minute()
	l.minute()
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); change(s) })
	first, second = l.job("queued", "", time.Hour), l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.on(0)
	l.hub(func() { l.agent[0], l.runner[0].Busy = true, true })
	l.exec(`UPDATE jobs SET status = 'in_progress', runner_name = ?, machine_id = ?, started_at = ? WHERE id = ?`, l.names[0], l.id[0], l.e.now().Add(30*time.Second).Unix(), first)
	return l, first, second
}

// The second job gets another machine at the deadline, and only that one, also
// after a restart.
func TestStartWithOneOfTwoRunners(t *testing.T) {
	l, first, second := halfBack(t, func(*api.ScalerSettings) {})
	id := func(n int64) string { return strconv.FormatInt(n, 10) }
	if got := slices.Sorted(slices.Values(l.auto()[0].Takes)); !slices.Equal(got, []string{id(first), id(second)}) {
		t.Fatalf("takes %q", got)
	}
	for range 8 {
		l.minute()
	}
	l.wantSent("start 1")
	for range 4 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	rows := l.auto()
	if a := rows[0]; a.Ended != scaler.EndOn || a.Error != scaler.ErrShort || !slices.Equal(a.Takes, []string{id(first)}) || len(a.Demand) != 2 {
		t.Errorf("first start %+v", a)
	}
	if b := rows[1]; !slices.Equal(b.Takes, []string{id(second)}) {
		t.Errorf("second start %+v", b)
	}
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool { return strings.Contains(a.Text, "no free runner for every job") }) {
		t.Errorf("alerts %+v", l.read().Alerts)
	}
	l.on(1)
	l.restart()
	for range 3 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
}

// With the mode off nothing decides which job is covered: the start is closed as
// done, not as failed, and its jobs are released.
func TestStartWithOneOfTwoRunnersModeOff(t *testing.T) {
	for name, labels := range map[string][]string{"ordinary": nil, "shared": {"size-s"}} {
		t.Run(name, func(t *testing.T) {
			shared := func(s *api.ScalerSettings) { s.Machines[0].LinuxWakeLabels = labels }
			l, _, _ := halfBack(t, shared)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); shared(s); s.Mode = api.ScalerOff })
			for range 12 {
				l.minute()
			}
			l.wantSent("start 1")
			if a := l.auto()[0]; a.Ended != scaler.EndDone || a.Error != "" {
				t.Errorf("start %+v", a)
			}
		})
	}
}

// step is one minute, with a change right before the decision.
func (l *liveFixture) step(change func()) {
	l.t.Helper()
	for range 3 {
		l.e.advance(20 * time.Second)
		l.beat()
	}
	l.e.advance(time.Second)
	l.sync()
	change()
	l.sample()
	l.e.srv.Wait()
	l.look()
}

func (l *liveFixture) running(id int64, runner string) {
	l.t.Helper()
	l.exec(`UPDATE jobs SET status = 'in_progress', runner_name = ?, machine_id = ?, started_at = ? WHERE id = ?`, runner, l.id[0], l.e.now().Unix(), id)
}

// A shared start whose runner is at work holds back no other job of its route.
func TestStartWithOneOfTwoRunnersFreesItsRoute(t *testing.T) {
	l, _, _ := halfBack(t, func(s *api.ScalerSettings) {
		s.Machines[0].LinuxWakeLabels, s.Machines[1].LinuxWakeLabels = []string{"size-s"}, []string{"size-s"}
	})
	third := l.job("queued", "", time.Hour)
	l.minute()
	l.minute()
	l.wantSent("start 1", "start 2")
	rows := l.auto()
	if rows[0].EndedAt != nil || len(rows) != 2 || !slices.Equal(rows[1].Takes, []string{strconv.FormatInt(third, 10)}) {
		t.Errorf("rows %+v", rows)
	}
}

// Both runners have a job. That the second job does is not read before the
// deadline: the start waits for that, and nothing went wrong.
func TestStartWithBothRunnersAndAnOldRead(t *testing.T) {
	l, _, second := halfBack(t, func(*api.ScalerSettings) {})
	for range 7 {
		l.minute()
	}
	l.hub(func() { *l.second = store.RunnerState{OS: "Linux", Online: true, Busy: true} })
	for range 3 {
		l.step(func() {
			l.exec(`UPDATE jobs SET synced_at = ? WHERE id = ?`, l.e.now().Add(-2*time.Minute).Unix(), second)
		})
	}
	if a := l.auto()[0]; a.EndedAt != nil || l.e.now().Sub(*a.ConfirmedAt) < scaler.StartTimeout {
		t.Errorf("start %+v at %s", a, l.e.now())
	}
	l.running(second, "build-1-b")
	l.minute()
	if a := l.auto()[0]; a.Ended != scaler.EndOn || a.Error != "" || len(a.Takes) != 2 {
		t.Errorf("start %+v", a)
	}
	l.wantSent("start 1")
	l.wantAlerts()
}

// The read of the queue has the first job on the runner, and neither the runner
// list nor the heartbeat does yet: the runner stands for that job alone.
func TestStartWithOneOfTwoRunnersFreeOnTheList(t *testing.T) {
	l, first, second := halfBack(t, func(*api.ScalerSettings) {})
	l.hub(func() { l.agent[0], l.runner[0].Busy = false, false })
	for range 12 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	id := func(n int64) string { return strconv.FormatInt(n, 10) }
	if rows := l.auto(); !slices.Equal(rows[0].Takes, []string{id(first)}) || !slices.Equal(rows[1].Takes, []string{id(second)}) {
		t.Errorf("rows %+v", rows)
	}
}

// The start is late and still open when the runner list read right before the
// next sends shows one runner back: one job is covered, the other is not.
func TestStartWithOneOfTwoRunnersBackAtTheSend(t *testing.T) {
	l := newLiveFixtureN(t, 3)
	l.prices(.01, .02, .03)
	l.live(false, false)
	l.hub(func() { l.second = &store.RunnerState{OS: "Linux"} })
	l.beat()
	for i := range 3 {
		l.off(i)
	}
	l.minute()
	l.minute()
	l.set(l.liveSet)
	l.job("queued", "", time.Hour)
	l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.up[0], l.down[0] = true, true
	for l.e.now().Sub(*l.auto()[0].ConfirmedAt) < scaler.StartTimeout-61*time.Second {
		l.minute()
	}
	l.wantSent("start 1")
	l.down[0] = false
	l.hub(func() { l.gh.during = func() { l.runner[0].Online = true } })
	l.step(func() { l.groups(l.e.now().Add(-time.Minute)) })
	got := l.az.calls()
	if len(got) != 2 {
		t.Errorf("sent %q, want one more start", got)
	}
	if a := l.auto()[0]; a.EndedAt != nil {
		t.Errorf("the first start is over: %+v", a)
	}
}

// A job of an open start keeps its spent replacement in the picture, also while
// nothing may be started for it: that start can still release it.
func TestReplacementOfAJobThatCannotStartNow(t *testing.T) {
	l := waiting(t)
	l.set(l.liveSet)
	l.minute()
	l.wantSent("start 1")
	l.exec(`UPDATE scaler_actions SET ended_at = ?, ended = 'failed', error = 'listener_missing'`, l.e.now().Unix())
	l.minute()
	l.wantSent("start 1", "start 2")
	job := l.auto()[1].Takes[0]
	n, err := strconv.ParseInt(job, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	l.ready(n, l.e.now())
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
		t.Fatal(err)
	}
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	in, err := l.e.srv.scalerInput(t.Context(), l.e.now(), p, settings, last)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Demand) != 1 || in.CanStart(in.Demand[0]) || in.Replace[job] != l.id[0] || !in.Woken[job] {
		t.Errorf("demand %+v, replaces %v, woken %v", in.Demand, in.Replace, in.Woken)
	}
}

// Azure left the start unresolved, so its jobs were released with one
// alternative each. Then it comes back by half, and no other machine gets a
// runner: the second job still wakes only one, whenever that one can start.
func TestReleasedStartWithOneOfTwoRunners(t *testing.T) {
	for name, wait := range map[string]int{"at once": 0, "after the deadline": 14} {
		t.Run(name, func(t *testing.T) {
			l, _, _ := halfBack(t, func(s *api.ScalerSettings) { s.MaxOn = 5 })
			l.exec(`UPDATE scaler_actions SET start_released = 1 WHERE kind = 'auto'`)
			max := func(n int) {
				l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = n })
			}
			if wait > 0 {
				max(1)
			}
			for range wait {
				l.minute()
			}
			if a := l.auto()[0]; a.EndedAt != nil {
				t.Errorf("over before the job had its alternative: %+v", a)
			}
			l.wantSent("start 1")
			max(5)
			for range 40 {
				l.minute()
			}
			l.wantSent("start 1", "start 2")
			if a := l.auto()[0]; a.Ended != scaler.EndOn || len(a.Takes) != 2 {
				t.Errorf("first start %+v", a)
			}
		})
	}
}

// The runner had the first job, and is offline from before the deadline on. It
// was back, so the start did not fail, also when the server restarted since.
func TestStartWhoseRunnerWasBack(t *testing.T) {
	for _, name := range []string{"decisions", "mode off", "mode off before it was back", "mode off and on again"} {
		off := strings.HasPrefix(name, "mode off") && name != "mode off and on again"
		t.Run(name, func(t *testing.T) {
			shared := func(s *api.ScalerSettings) { s.Machines[0].LinuxWakeLabels = []string{"size-s"} }
			l, first, second := halfBack(t, shared)
			mode := func(mode string) {
				l.set(func(s *api.ScalerSettings) { l.liveSet(s); shared(s); s.Mode = mode })
			}
			if name == "mode off before it was back" || name == "mode off and on again" {
				mode(api.ScalerOff)
			}
			l.minute()
			l.exec(`UPDATE jobs SET status = 'completed', conclusion = 'success', completed_at = ? WHERE id = ?`, l.e.now().Unix(), first)
			l.hub(func() { l.agent[0], l.runner[0].Busy, l.runner[0].Online = false, false, false })
			l.minute()
			if a := l.auto()[0]; a.EndedAt != nil {
				t.Fatalf("over before the deadline: %+v", a)
			}
			l.e.srv = l.restart() // the new server goes on
			l.e.srv.scaler.holdOf = l.held
			l.e.srv.renewAppToken(t.Context())
			if name == "mode off and on again" {
				mode(api.ScalerDryRun)
			}
			want, why := scaler.EndOn, scaler.ErrShort
			if off {
				mode(api.ScalerOff)
				want, why = scaler.EndDone, ""
			}
			for range 12 {
				l.minute()
			}
			rows := l.auto()
			if a := rows[0]; a.Ended != want || a.Error != why || slices.Contains(a.Takes, strconv.FormatInt(second, 10)) != off {
				t.Errorf("start %+v", a)
			}
			if off {
				l.wantSent("start 1")
			} else {
				l.wantSent("start 1", "start 2")
			}
		})
	}
}

// By an old list the start would be over, but only a recent one ends it. Until
// then its return is not forgotten.
func TestReturnIsKeptWithAnOldList(t *testing.T) {
	l, first, _ := halfBack(t, func(*api.ScalerSettings) {})
	l.exec(`UPDATE jobs SET status = 'completed', conclusion = 'success', completed_at = ? WHERE id = ?`, l.e.now().Unix(), first)
	l.hub(func() { l.agent[0], l.runner[0].Busy = false, false })
	l.quiet(20 * time.Second) // the list is from after the start
	l.sync()
	l.quiet(scalerListAge + 20*time.Second)
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	if !p.queue.Stale {
		t.Fatal("the queue is not old")
	}
	id := l.auto()[0].ID
	for _, was := range []map[int64]bool{nil, {id: true}} {
		_, d, _, _, err := l.e.srv.decide(t.Context(), l.e.now(), p, settings, scalerLast{Returned: was})
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Ended) != 0 || !d.Returned[id] {
			t.Errorf("kept %v: ended %+v, then kept %v", was, d.Ended, d.Returned)
		}
	}
	// By the old list it is back, which is kept also when the lists are read
	// again in the same decision and no longer have it.
	for name, client := range map[string]bool{"they can't be read": false, "read again": true, "it would be over, read again": true} {
		l, first, _ := halfBack(t, func(*api.ScalerSettings) {})
		if strings.HasPrefix(name, "it would") {
			l.exec(`UPDATE jobs SET status = 'completed', conclusion = 'success', completed_at = ? WHERE id = ?`, l.e.now().Unix(), first)
			l.hub(func() { l.agent[0], l.runner[0].Busy = false, false })
		}
		l.quiet(40 * time.Second)
		l.sync()
		l.quiet(scalerListAge + time.Second)
		l.status(func(g *api.GitHubStatus) { now := l.e.now(); g.LastSuccessAt = &now })
		l.queueRead(l.e.now())
		l.hub(func() { l.runner[0].Online, l.gh.down = false, !client })
		p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
		if err != nil || p.queue.Stale {
			t.Fatal(name, "the queue is old", err)
		}
		settings, err := l.e.st.Settings(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		asked := l.asked()
		_, d, _, _, err := l.e.srv.decide(t.Context(), l.e.now(), p, settings, scalerLast{})
		if err != nil {
			t.Fatal(err)
		}
		if id := l.auto()[0].ID; len(d.Ended) != 0 || !d.Returned[id] || l.asked() == asked {
			t.Errorf("%s: ended %+v, kept %v, %d requests", name, d.Ended, d.Returned, l.asked()-asked)
		}
	}
}

// A machine that went silent with the mode off, though its runner was back.
func TestReturnCountsWithoutPowerModeOff(t *testing.T) {
	for _, back := range []bool{true, false} {
		l, first, _ := halfBack(t, func(*api.ScalerSettings) {})
		l.minute()
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Mode = api.ScalerOff })
		l.minute()
		l.exec(`UPDATE jobs SET status = 'completed', conclusion = 'success', completed_at = ? WHERE id = ?`, l.e.now().Unix(), first)
		l.hub(func() { l.up[0], l.agent[0], l.runner[0].Busy, l.runner[0].Online = false, false, false, false })
		want := scaler.EndDone
		if !back {
			want = scaler.EndFailed
			l.exec(`UPDATE state SET value_json = json_remove(value_json, '$.listener_returned') WHERE key = 'scaler'`)
			l.exec(`DELETE FROM state WHERE key = 'scaler_returned'`)
		}
		for range 12 {
			l.minute()
		}
		if a := l.auto()[0]; a.Ended != want {
			t.Errorf("back %v: %+v, want %s", back, a, want)
		}
	}
}

// The second runner is on no list any more: the start is over at the deadline
// and its job gets another machine. Under another id it may be back.
func TestStartWithARunnerThatIsGone(t *testing.T) {
	for name, id := range map[string]int64{"gone": -1, "its name under another id": 301, "its name in capitals": 302} {
		l, first, second := halfBack(t, func(*api.ScalerSettings) {})
		if id == 302 { // as its agent has it
			l.exec(`CREATE TRIGGER capitals AFTER UPDATE ON runners WHEN NEW.name = 'build-1-b' BEGIN UPDATE runners SET name = 'BUILD-1-B' WHERE machine_id = NEW.machine_id AND root_hash = NEW.root_hash; END`)
		}
		l.minute()
		l.hub(func() { l.listed = id })
		for range 12 {
			l.minute()
		}
		a := l.auto()[0]
		if over := a.Ended == scaler.EndOn && a.Error == scaler.ErrShort; over != (id < 0) || !over && a.EndedAt != nil {
			t.Errorf("%s: %+v (jobs %d, %d)", name, a, first, second)
		}
		l.wantSent("start 1", "start 2")
	}
}

// The stored list and one read just now say the same of a runner, whichever is
// newer.
func TestListsAgreeOnARunner(t *testing.T) {
	type said struct{ listed, renamed, online bool }
	for _, repo := range []bool{false, true} {
		for name, c := range map[string]struct {
			id    int64  // on the list
			agent string // the name its agent has for it
			want  said
		}{
			"listed":               {secondID, "build-1-b", said{listed: true, online: true}},
			"in capitals":          {secondID, "BUILD-1-B", said{listed: true, online: true}},
			"gone":                 {-1, "build-1-b", said{}},
			"under another id":     {301, "build-1-b", said{renamed: true}},
			"its id, not its name": {secondID, "build-1-c", said{}},
		} {
			f := newScalerFixture(t)
			f.repoRunners, f.second, f.listed = repo, &store.RunnerState{OS: "Linux", Online: true}, c.id
			f.minute()
			f.exec(`UPDATE runners SET name = ? WHERE name = 'build-1-b'`, c.agent)
			p, err := f.e.srv.waitingPicture(t.Context(), f.e.now())
			if err != nil {
				t.Fatal(err)
			}
			check := func(list string) {
				t.Helper()
				for _, m := range p.machines {
					for _, r := range m.runners {
						if r.githubID != secondID {
							continue
						}
						if got := (said{r.listed, r.renamed, r.listed && r.ghOnline}); got != c.want {
							t.Errorf("%s, at the repository %v, %s: %+v, want %+v", name, repo, list, got, c.want)
						}
						return
					}
				}
				t.Fatal("the runner is missing")
			}
			check("stored")
			list := []runnerNow{{id: 101, name: "build-1-a", online: true}}
			if c.id > 0 {
				list = append(list, runnerNow{id: c.id, name: "build-1-b", online: true})
			}
			p.useList(f.scope(), list, f.e.now())
			check("read just now")
		}
	}
}

// Only GitHub's answer that a runner has the job reserves a runner, from when
// the answer was there.
func TestJobTakenByItsAnswer(t *testing.T) {
	for state, want := range map[string]bool{"in_progress": true, "queued": false, "queued, with a runner": true, "completed": false} {
		l := idling(t)
		id := l.job("queued", "", time.Hour)
		l.hub(func() {
			status, given, _ := strings.Cut(state, ", ")
			l.gh.job[id] = status
			if given != "" {
				l.gh.assigned = "build-1-a"
			}
		})
		settings, err := l.e.st.Settings(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		input := func() scaler.Input {
			t.Helper()
			p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
			if err != nil {
				t.Fatal(err)
			}
			in, err := l.e.srv.scalerInput(t.Context(), l.e.now(), p, settings, scalerLast{})
			if err != nil {
				t.Fatal(err)
			}
			return in
		}
		in := input()
		i := slices.IndexFunc(in.Demand, func(w scaler.Demand) bool { return w.ID == strconv.FormatInt(id, 10) })
		p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
		if err != nil || i < 0 {
			t.Fatal(err, in.Demand)
		}
		client, _ := l.e.srv.scalerClient(t.Context())
		// Each look at the clock is a second later: the answer counts from when
		// it was there, not from when it was asked for.
		clock, looks := l.e.srv.Now, 0
		l.e.srv.Now = func() time.Time { looks++; return clock().Add(time.Duration(looks) * time.Second) }
		_, _, err = l.e.srv.askJob(t.Context(), client, p, in.Demand[i])
		l.e.srv.Now = clock
		if err != nil {
			t.Fatal(err)
		}
		asked := l.e.now().Add(time.Second)
		l.e.advance(time.Minute)
		got := input().Taken
		if want != (len(got) == 1) || want && (got[0].Requires != in.Demand[i].Requires || !got[0].At.After(asked)) {
			t.Errorf("%s: %+v", state, got)
		}
		l.e.advance(-time.Hour) // the clock is set back: the answer is from later than now
		if got := input().Taken; len(got) != 0 {
			t.Errorf("%s: an answer from the future counts: %+v", state, got)
		}
	}
}

// A list proves that a runner is gone only when nothing its agent said later
// contradicts it, and when no other registration has its name.
func TestSlotAbsentAt(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		change func(*routeRunner, *listRead)
		upAt   time.Time // since when its agent shows the listener up and idle
		want   bool
	}{
		"no listener":                            {nil, time.Time{}, true},
		"listener up before":                     {func(r *routeRunner, _ *listRead) { r.listener = true }, at.Add(-time.Minute), true},
		"listener up after the list":             {func(r *routeRunner, _ *listRead) { r.listener = true }, at.Add(time.Second), false},
		"listener up in its second":              {func(r *routeRunner, _ *listRead) { r.listener = true }, at, false},
		"no id and no name":                      {func(r *routeRunner, _ *listRead) { r.githubID = 0 }, time.Time{}, false},
		"no id":                                  {func(r *routeRunner, _ *listRead) { r.githubID, r.name = 0, "build-1-a" }, time.Time{}, true},
		"listener up, not since when":            {func(r *routeRunner, _ *listRead) { r.listener = true }, time.Time{}, false},
		"listed":                                 {func(r *routeRunner, _ *listRead) { r.listed = true }, time.Time{}, false},
		"another id":                             {func(r *routeRunner, _ *listRead) { r.renamed = true }, time.Time{}, false},
		"stopped, no list":                       {func(r *routeRunner, l *listRead) { r.stopped, l.fresh = true, false }, time.Time{}, false},
		"silent, stopped, called after the list": {func(r *routeRunner, _ *listRead) { r.stopped = true }, time.Time{}, false},
		"an old list":                            {func(_ *routeRunner, l *listRead) { l.old = true }, time.Time{}, false},
	} {
		called, r, list := at.Add(time.Minute), routeRunner{scope: "acme", rootHash: "one", githubID: 7}, listRead{at: at.Add(900 * time.Millisecond), fresh: true}
		if c.change != nil {
			c.change(&r, &list)
		}
		f := scalerFacts{now: called, lists: map[string]listRead{"acme": list}, idle: map[[2]string]time.Time{}}
		if !c.upAt.IsZero() {
			f.idle[[2]string{"m1", "one"}] = c.upAt
		}
		rm := routeMachine{row: store.MachineRow{ID: "m1", LastSeenAt: &called}, current: !strings.HasPrefix(name, "silent"), runners: []routeRunner{r}}
		if got := f.machine(rm, true).Slots[0].AbsentAt; got.Equal(at) != c.want || !c.want && !got.IsZero() {
			t.Errorf("%s: absent at %v, want %v", name, got, c.want)
		}
	}
}
