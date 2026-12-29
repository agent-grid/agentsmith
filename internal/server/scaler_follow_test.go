//go:build !windows

package server

import (
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// one lets a decision start one machine at a time.
func (l *liveFixture) one() {
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
}

// Azure reports a running machine that never calls. It stays in the
// power and cost accounting, but its job can try a healthy alternative.
func TestScalerSilentStartFallback(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.wantSent("start 1")
	one := l.auto()[0]
	if one.ConfirmedAt == nil || len(one.Takes) != 1 {
		t.Fatalf("first assignment %+v", one)
	}
	for range 9 {
		l.minute()
	}
	l.wantSent("start 1")
	l.minute()
	l.wantSent("start 1", "start 2")
	rows := l.auto()
	if len(rows) != 2 || rows[0].EndedAt != nil || l.read().On != 2 || !slices.Equal(rows[1].Takes, one.Takes) {
		t.Fatalf("expected both machines counted for the same job, got %+v", rows)
	}
	l.on(1)
	l.minute()
	l.wantSent("start 1", "start 2")
}

// Removing a machine or switching the mode off can close a confirmed
// action without proving that a runner came back. Neither is a success.
func TestScalerDoneReleasesAssignment(t *testing.T) {
	for _, step := range []string{"removed before deadline", "removed at cap", "mode off"} {
		t.Run(step, func(t *testing.T) {
			l := waiting(t)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
			l.minute()
			l.wantSent("start 1")
			first := l.auto()[0]
			if first.ConfirmedAt == nil || len(first.Takes) != 1 {
				t.Fatal(first)
			}
			switch step {
			case "mode off":
				l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`)
				l.up[0], l.down[0] = true, true
				l.e.advance(scaler.StartTimeout)
				l.beat() // agent alone, no list from after the deadline
				l.look()
				if got := l.auto()[0].Ended; got != scaler.EndDone {
					t.Fatalf("off-mode end %q", got)
				}
				l.live(true, true)
			default:
				if step == "removed at cap" {
					l.e.advance(scaler.StartTimeout)
					l.minute()
					if got := l.read().Refusals; !slices.ContainsFunc(got, func(r api.ScalerRefusal) bool { return r.Reason == scaler.MaxOn }) {
						t.Fatalf("expected binding machine limit, got %+v", got)
					}
				}
				l.set(func(s *api.ScalerSettings) {
					l.liveSet(s)
					s.MaxOn, s.Machines = 1, s.Machines[1:]
				})
				if step == "removed before deadline" {
					l.minute()
					l.wantSent("start 1")
					if l.auto()[0].EndedAt != nil {
						t.Error("early removal lost the pending assignment")
					}
					l.e.advance(scaler.StartTimeout)
				}
			}
			l.minute()
			l.wantSent("start 1", "start 2")
			got := l.auto()
			if len(got) != 2 || got[0].Ended != scaler.EndDone || !slices.Equal(got[1].Takes, first.Takes) {
				t.Fatalf("no healthy alternative after administrative closure: %+v", got)
			}
		})
	}
}

// The server is down for longer than a start may take, and Azure can't be read
// when it is back: the row stays open until Azure says what became of it.
func TestScalerStartAfterADowntime(t *testing.T) {
	l := waiting(t)
	l.one()
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	l.wantSent("start 1")
	l.exec(`DELETE FROM jobs`)
	l.e.advance(30 * time.Minute)
	l.sync()
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: "unavailable"} })
	l.decideNow() // and it looks at Azure at once
	l.restart()
	if a := l.auto()[0]; a.EndedAt != nil || a.Error != "unavailable" {
		t.Errorf("row %+v", a)
	}
	l.wantAlerts("start_slow 1")
	l.az.set(func() { clear(l.az.fail) })
	l.az.power(0, vmRunning)
	l.restart()
	if a := l.auto()[0]; a.EndedAt != nil || a.Stage != "confirmed" || !slices.Equal(l.powers(), []string{"on 1"}) {
		t.Errorf("row %+v, power %q", a, l.powers())
	}
}

// Azure refuses the call for good, but the machine is on its way all the same.
func TestScalerRefusedCallThatWorked(t *testing.T) {
	l := waiting(t)
	l.one()
	l.az.set(func() { l.az.quiet, l.az.fail["start"] = true, &azureError{Code: "invalid", Definite: true} })
	reads := 0
	l.az.set(func() {
		l.az.during = func(string) {
			if reads++; reads == 1 { // seen from the next read on: the one after the call
				l.az.power(0, vmStarting)
			}
		}
	})
	l.scalerFixture.minute()
	l.e.srv.Wait()
	l.wantSent("start 1")
	if a := l.auto()[0]; a.EndedAt != nil || a.Error != "invalid" {
		t.Errorf("row %+v", a)
	}
}

// "starting" is not on. When Azure has no room it falls back: the start has
// failed at once, no cost was recorded, and another machine is started.
func TestScalerStartFallsBack(t *testing.T) {
	for _, back := range []azurePowerState{vmDeallocated, vmStopped} {
		l := waiting(t)
		l.one()
		l.az.set(func() { l.az.quiet = true })
		l.minute()
		l.wantSent("start 1")
		l.az.power(0, vmStarting)
		l.look()
		l.minute()
		if a := l.auto()[0]; a.Stage != "starting" || a.ConfirmedAt != nil || a.EndedAt != nil || len(l.powers()) != 0 {
			t.Fatalf("row %+v, power %q", a, l.powers())
		}
		if st := l.read(); st.On != 1 {
			t.Errorf("%d on while it starts", st.On)
		}
		l.wantSent("start 1")
		l.az.power(0, back)
		l.look()
		if a := l.auto()[0]; a.Ended != "failed" || a.Error != "fell_back" || len(l.powers()) != 0 {
			t.Errorf("row %+v, power %q", a, l.powers())
		}
		l.minute()
		l.wantSent("start 1", "start 2")
		if l.state(0) != "off" || l.read().On != 1 {
			t.Errorf("state %s, %d on", l.state(0), l.read().On)
		}
		l.wantAlerts("no_effect 1")
		if text := l.read().Alerts[0].Text; !strings.Contains(text, "no room") {
			t.Errorf("alert %q", text)
		}
	}
}

// Azure has the machine on and no runner of it ever comes: it counts as on, and
// the alert stays until Azure turns it off again or a runner comes.
func TestScalerOnWithoutARunner(t *testing.T) {
	for _, comes := range []bool{false, true} {
		l := waiting(t)
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step, s.MaxOn = 1, 1 })
		for range 30 {
			l.minute()
		}
		l.wantSent("start 1")
		if a := l.auto()[0]; a.EndedAt != nil || a.Stage != "confirmed" || l.read().On != 1 {
			t.Errorf("%d on, row %+v", l.read().On, a)
		}
		l.wantAlerts("start_slow 1")
		if comes {
			l.on(0)
			l.minute()
			l.minute()
			l.wantAlerts()
			if a := l.auto()[0]; a.Ended != "on" {
				t.Errorf("row %+v", a)
			}
			continue
		}
		l.az.power(0, vmDeallocated)
		l.look()
		if got := l.powers(); !slices.Equal(got, []string{"on 1", "off 1"}) {
			t.Errorf("power %q", got)
		}
		l.minute()
		l.wantSent("start 1", "start 2") // max_on is free again
		l.wantAlerts("no_effect 1")
		// It was on, so it was not for want of room.
		if text := l.read().Alerts[0].Text; strings.Contains(text, "room") || !strings.Contains(text, "turned off") {
			t.Errorf("alert %q", text)
		}
	}
}

// The first of two stops is confirmed, and GitHub still has its runner online:
// in the list from before, and, a moment later, in a new one. The second may not
// go on the strength of that.
func TestScalerConfirmedStopStaysOff(t *testing.T) {
	for _, later := range []time.Duration{0, 20 * time.Second} {
		for want, change := range map[string]func(*liveFixture){
			"last_on":    func(*liveFixture) {},
			"work_waits": func(l *liveFixture) { l.job("queued", "", time.Hour) },
			"min_on": func(l *liveFixture) {
				l.set(func(s *api.ScalerSettings) {
					l.setUp(s)
					s.StopEnabled, s.MinOn = true, []api.ScalerMinOn{{Labels: []string{"linux"}, On: 1}}
				})
			},
		} {
			l, rows := lastTwo(t)
			l.e.srv.act(rows[1:]) // the dearer one
			l.e.srv.Wait()
			l.wantSent("deallocate 2")
			l.look()
			if a := l.auto()[0]; a.Ended != "off" {
				t.Fatalf("row %+v", a)
			}
			l.up[1] = false // GitHub has it online still
			if later > 0 {
				l.quiet(later)
			}
			change(l)
			rows[0].At = l.e.now()
			l.e.srv.act(rows[:1])
			l.e.srv.Wait()
			l.wantSent("deallocate 2")
			if why := l.refusedWhy(); !slices.Equal(why, []string{want}) {
				t.Errorf("%s later: refused %q, want %s", later, why, want)
			}
		}
	}
}

// oldList stores a runner list from ago with machine i's runner as given,
// whatever GitHub says of it now.
func (l *liveFixture) oldList(ago time.Duration, i int, online, busy bool) {
	l.t.Helper()
	was := l.runner[i]
	l.runner[i].Online, l.runner[i].Busy = online, busy
	l.groups(l.e.now().Add(-ago))
	l.runner[i] = was
}

// An old list that says that nothing is due is read again when something could
// be.
func TestScalerOldListSaysNothingIsDue(t *testing.T) {
	// A machine that is off looks on and free, and so to take the job.
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[:1] })
	l.hub(func() { l.labels[1] = []string{"self-hosted"} })
	l.oldList(time.Minute, 0, true, false)
	l.pass(true)
	l.wantSent("start 1")

	// The list is from before the agent's last call: nobody knows that it is off.
	l = waiting(t)
	l.oldList(2*time.Minute, 0, false, false)
	l.pass(true)
	l.wantSent("start 1")

	// It shows a runner at work that has long been idle.
	l = idling(t)
	l.oldList(time.Minute, 0, true, true)
	l.pass(true)
	l.pass(true)
	l.wantSent("deallocate 1")
}

// A start is over by a list or a call of the agent from after it, not by a list
// that still has the machine online from before.
func TestScalerOldListEndsNoStart(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.wantSent("start 1")
	l.exec(`DELETE FROM jobs`)
	l.pass(true)
	l.pass(true) // what the scaler read itself is old by now
	l.oldList(3*time.Minute, 0, true, false)
	before := l.asked()
	l.e.advance(time.Second)
	l.decideNow()
	if a := l.auto()[0]; a.EndedAt != nil {
		t.Errorf("row %+v", a)
	}
	if n := l.asked() - before; n != 0 {
		t.Errorf("%d requests for a machine that is not up", n)
	}
	l.on(0)
	l.pass(true)
	l.pass(true)
	if a := l.auto()[0]; a.Ended != "on" {
		t.Errorf("row %+v", a)
	}
}

// While something may be due, a list is read once in 90 seconds at most, also
// when that fails; with nothing due, never.
func TestScalerListBudget(t *testing.T) {
	for _, down := range []bool{false, true} {
		l := idling(t)
		l.set(func(s *api.ScalerSettings) {
			l.setUp(s)
			s.StopEnabled, s.MinOn = true, []api.ScalerMinOn{{Labels: []string{"linux"}, On: 2}}
		})
		l.hub(func() { l.gh.down = down })
		before := l.asked()
		for range 15 {
			l.pass(true)
		}
		if n := l.asked() - before; n < 5 || n > 11 {
			t.Errorf("down %v: %d requests in 15 minutes", down, n)
		}
		l.wantSent()
		l.hub(func() { l.gh.down = false })
		l.agent[0], l.agent[1] = true, true
		l.pass(true)
		before = l.asked()
		for range 5 {
			l.pass(true)
		}
		if n := l.asked() - before; n != 0 {
			t.Errorf("down %v: %d requests with nothing due", down, n)
		}
	}
}

// The record calls a job read just now that was over long ago (#648): a start
// asks GitHub for the job and its run itself, and without that answer there is
// none.
func TestScalerWronglyFreshJob(t *testing.T) {
	for name, change := range map[string]func(*liveFixture){
		"job over":       func(l *liveFixture) { l.gh.job[l.jobs] = "completed" },
		"job runs":       func(l *liveFixture) { l.gh.job[l.jobs] = "in_progress" },
		"run over":       func(l *liveFixture) { l.gh.runs = "completed" },
		"job unreadable": func(l *liveFixture) { l.gh.noJobs = true },
		"run unreadable": func(l *liveFixture) { l.gh.noRuns = true },
	} {
		l := waiting(t)
		l.hub(func() { change(l) })
		for range 3 {
			l.pass(true) // stamps the job and the queue with now
		}
		if st := l.read(); st.Stale || st.QueueAgeS == nil || *st.QueueAgeS != 0 {
			t.Fatalf("the queue is not as fresh as it says: %+v", st)
		}
		// Right before the call as well, for a start that was decided already.
		l.e.srv.act([]api.ScalerAction{{At: l.e.now(), MachineID: l.id[0], Action: "start", Kind: api.ScalerAuto, Demand: []string{"1"}, Takes: []string{"1"}}})
		l.e.srv.Wait()
		if got := l.az.calls(); len(got) != 0 || len(l.auto()) != 0 {
			t.Errorf("%s: sent %q", name, got)
		}
	}
}

// Writing the row takes so long that GitHub's answer is too old: it is read
// again before Azure is asked, and that counts as one try.
func TestScalerSlowRow(t *testing.T) {
	l := idling(t)
	n := 0
	l.e.srv.scaler.written = func() {
		if n++; n == 1 {
			l.e.advance(6 * time.Second)
		}
	}
	l.untilSent("deallocate 1")
	if a := l.auto(); n != 2 || l.reads() != 2 || len(a) != 1 || a[0].Tries != 1 {
		t.Errorf("written %d times, %d reads, rows %+v", n, l.reads(), a)
	}

	// Always too slow: Azure is never asked.
	l = idling(t)
	l.e.srv.scaler.written = func() { l.e.advance(6 * time.Second) }
	for range 3 {
		l.scalerFixture.minute()
		l.e.srv.Wait()
	}
	l.wantSent()
}

// The confirmation and the mark are written together, so nothing can come
// between them, and once.
func TestScalerMarkComesWithTheConfirmation(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	row := l.auto()[0]
	if first, unmarked, err := l.e.st.ConfirmScalerAction(t.Context(), row, l.e.now()); !first || unmarked != nil || err != nil {
		t.Fatal(first, unmarked, err)
	}
	if got := l.mark(0); got != api.StoppedByScaler {
		t.Errorf("marked by %q", got)
	}
	if err := l.e.st.ClearMachineStopped(t.Context(), l.id[0]); err != nil {
		t.Fatal(err)
	}
	if first, _, err := l.e.st.ConfirmScalerAction(t.Context(), row, l.e.now()); first || err != nil || l.mark(0) != "" {
		t.Errorf("again: first %v, mark %q, %v", first, l.mark(0), err)
	}
}

// Two starts are checked at the same moment, each fits alone, and together they
// pass the limit or the most machines.
func TestScalerTwoStartsAtOnce(t *testing.T) {
	for _, want := range []string{"max_usd", "max_on"} {
		l := waiting(t)
		l.minuteOff()
		l.live(true, true)
		if want == "max_on" {
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
		} else {
			l.limitForOne()
		}
		l.job("queued", "", time.Hour)
		rows := []api.ScalerAction{}
		jobs := []string{"1", "2"}
		for i, id := range l.id {
			rows = append(rows, api.ScalerAction{At: l.e.now(), MachineID: id, Action: "start", Kind: api.ScalerAuto, Demand: jobs, Takes: jobs[i : i+1], Requires: requiresS})
		}
		twoAtOnce(l, rows, want)
	}
}

const requiresS = "acme/web: linux, self-hosted, size-s"

// minuteOff is a minute in which nothing may act.
func (l *liveFixture) minuteOff() {
	l.live(false, false)
	l.minute()
	l.exec(`DELETE FROM scaler_actions`)
}

// limitForOne sets the lowest limit under which either machine may be started.
func (l *liveFixture) limitForOne() {
	l.t.Helper()
	for usd := 0.005; usd < 10; usd += 0.005 {
		l.limit(usd)
		in, _, _, err := l.e.srv.inputNow(l.t.Context(), nil, time.Time{})
		if err != nil {
			l.t.Fatal(err)
		}
		if scaler.Recheck(in, l.id[0], false, requiresS).Reason == "" && scaler.Recheck(in, l.id[1], false, requiresS).Reason == "" {
			return
		}
	}
	l.t.Fatal("no limit lets one start")
}

// A machine kept for releases is never started, however long a job waits that
// only it could take.
func TestScalerReservedIsNeverStarted(t *testing.T) {
	l := waiting(t)
	l.hub(func() {
		l.labels[0], l.labels[1] = append(slices.Clone(sizeS), "agentsmith-release"), []string{"self-hosted"}
	})
	for range 5 {
		l.minute()
	}
	l.wantSent()
	if got := l.refusal(0, "start"); got != "reserved" {
		t.Errorf("refusal %q", got)
	}
}

// GitHub never answers for a job: the decision gives up at its own limit, and
// starts nothing.
func TestScalerReadLimit(t *testing.T) {
	l := waiting(t)
	if l.e.srv.scaler.readTime != 20*time.Second {
		t.Errorf("limit %s", l.e.srv.scaler.readTime)
	}
	l.e.srv.scaler.readTime = 200 * time.Millisecond
	l.hub(func() { l.gh.stuck = true })
	from := time.Now()
	l.pass(true)
	if took := time.Since(from); took > 8*time.Second { // one job alone may take 10 s
		t.Errorf("took %s", took)
	}
	l.wantSent()
	if a, n := l.refusedRow("github_unreadable"); n == 0 || a.Action != "start" {
		t.Errorf("%d rows, %+v", n, a)
	}
}

// While live, loosening needs the password and tightening nothing: it works
// while Azure and GitHub are down.
func TestScalerSettingsWhileLive(t *testing.T) {
	l := newLiveFixture(t)
	patch := func(want int, body, password string) {
		t.Helper()
		m := map[string]any{}
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		if password != "" {
			m["password"] = password
		}
		if got := string(l.e.mustStatus(want, "PATCH", "/api/ui/settings", m)); want == 401 && !strings.Contains(got, "wrong_password") {
			t.Errorf("%s: %s", body, got)
		}
	}
	less := func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines, s.HoldLabels = s.Machines[:1], []string{"keep-off", "mine"}
	}
	both, err := json.Marshal(func() []api.ScalerMachine {
		s := api.ScalerSettings{Machines: []api.ScalerMachine{{MachineID: l.id[0]}, {MachineID: l.id[1]}}}
		l.setUp(&s)
		return s.Machines
	}())
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{ // four: a fifth wrong password is refused for its number
		`{"scaler":{"max_on":11}}`, `{"scaler":{"hold_labels":["keep-off"]}}`, `{"scaler":{"machines":` + string(both) + `}}`, `{"vm_limit":{"usd_per_day":101}}`,
	} {
		l.set(less)
		l.limit(100)
		patch(401, body, "")
		patch(200, body, testPassword)
	}
	l.az.set(func() { l.az.during = func(call string) { t.Errorf("asked Azure to %s", call) } })
	l.hub(func() { l.gh.down = true })
	asked := l.asked()
	for _, body := range []string{
		`{"scaler":{"max_on":9}}`, `{"scaler":{"wait_s":60,"idle_s":300,"step":1}}`, `{"scaler":{"hold_labels":["KEEP-OFF","mine","more"]}}`,
		`{"scaler":{"machines":` + string(both) + `,"min_on":[]}}`, `{"scaler":{"machines":[]}}`, `{"vm_limit":{"usd_per_day":99}}`, `{"vm_limit":{"usd_per_day":0}}`,
	} {
		l.set(l.liveSet)
		l.limit(100)
		patch(200, body, "")
	}
	l.live(false, false)
	patch(200, `{"scaler":{"max_on":20}}`, "") // nothing is live
	patch(200, `{"vm_limit":{"usd_per_day":500}}`, "")
	if n := l.asked() - asked; n != 0 {
		t.Errorf("%d requests to GitHub", n)
	}
}

// What an open action needs can't change under it, unless Azure can't be read:
// then the change may be the repair. That is looked at in the transaction that
// saves, so an action sent a moment before counts.
func TestScalerSettingsUnderAnAction(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	l.live(false, false)
	other := `{"scaler":{"machines":[{"machine_id":"` + l.id[0] + `","azure_id":"` + testVM(7) + `"}]}}`
	azure := `{"scaler":{"azure":{"tenant_id":"00000000-0000-0000-0000-000000000009","client_id":"00000000-0000-0000-0000-000000000003","cert_file":"/srv/cert.pem","key_file":"/srv/key.pem"}}}`
	for _, body := range []string{other, azure} {
		if got := string(l.e.mustStatus(409, "PATCH", "/api/ui/settings", body)); !strings.Contains(got, "scaler_action_open") {
			t.Error(got)
		}
	}
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: "credential", Definite: true} })
	l.look()
	for _, body := range []string{azure, other} {
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", body)
	}
	// It is still looked up by the id it was sent with.
	l.az.set(func() { clear(l.az.fail) })
	l.az.power(0, vmDeallocated)
	l.look()
	if a := l.auto()[0]; a.Ended != "off" {
		t.Errorf("row %+v", a)
	}

	// The id changed between the check and the row: nothing is sent.
	l = idling(t)
	n := 0
	l.e.srv.scaler.checking = func(locked bool) {
		if locked {
			n++
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines[0].AzureID = testVM(7) })
		}
	}
	for i := 0; i < 5 && n == 0; i++ {
		l.minute()
	}
	l.wantSent()
	if a := l.auto(); n == 0 || len(a) != 0 {
		t.Errorf("%d checks, rows %+v", n, a)
	}
}

// The fixture clock can jump past the App token's one-hour lifetime.
// Reproduce the server's renewal, including access to the watched repo.
func (l *liveFixture) renewTestToken() {
	l.t.Helper()
	l.hub(func() { l.runs = &queueHub{runs: map[string][]*hubRun{}, remaining: 5000} })
	l.e.srv.renewAppToken(l.t.Context())
	if _, ok, err := l.e.srv.scalerCredential(l.t.Context()); !ok || err != nil {
		l.t.Fatalf("no App token: %v", err)
	}
}

// The hour of rest counts from when it failed. A row can be open for hours.
func TestScalerRestsAnHourAfterTheFailure(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[:1] })
	l.minute()
	l.wantSent("start 1")
	l.e.advance(2 * time.Hour)
	l.az.power(0, vmDeallocated)
	l.look()
	if a := l.auto()[0]; a.Ended != "failed" || a.EndedAt.Sub(a.At) < 2*time.Hour {
		t.Fatalf("row %+v", a)
	}
	l.renewTestToken()
	for range 2 {
		l.minute()
		l.wantSent("start 1")
		if got := l.refusal(0, "start"); got != "start_failed" {
			t.Errorf("refusal %q", got)
		}
		l.e.advance(55 * time.Minute)
		l.renewTestToken()
	}
	l.minute()
	l.wantSent("start 1", "start 1")

	l = idling(t)
	l.az.set(func() { l.az.quiet, l.az.operation, l.az.state = true, "/op?1", "open" })
	l.untilSent("deallocate 1")
	l.az.power(0, vmStopping)
	l.look()
	l.quiet(2 * time.Hour)
	l.az.power(0, vmRunning)
	l.look()
	if a := l.auto()[0]; a.EndedAt != nil {
		t.Fatalf("ended while Azure still works on it: %+v", a)
	}
	l.az.set(func() { l.az.state = azureOperationFailed })
	l.look()
	if a := l.auto()[0]; a.Ended != "failed" {
		t.Fatalf("row %+v", a)
	}
	if !l.e.srv.scaler.holds.tried[l.id[0]].slow {
		t.Error("it doesn't count for whose turn it is")
	}
	l.renewTestToken()
	for range 2 {
		l.minute()
		l.minute()
		l.wantSent("deallocate 1")
		if got := l.refusal(0, "stop"); got != "stop_failed" {
			t.Errorf("refusal %q", got)
		}
		l.quiet(50 * time.Minute)
		l.renewTestToken()
	}
	for i := 0; i < 3 && len(l.az.calls()) < 2; i++ {
		l.minute()
	}
	l.wantSent("deallocate 1", "deallocate 1")
}

// A stop took seven hours, and a job came in its last minutes: it is found.
func TestScalerLostJobOfALongStop(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	l.az.power(0, vmStopping)
	l.look()
	l.quiet(7 * time.Hour)
	id := l.job("in_progress", "build-1-a", time.Minute)
	l.exec(`UPDATE jobs SET started_at = ? WHERE id = ?`, l.e.now().Unix(), id)
	l.off(0)
	l.look()
	l.minute()
	l.minute()
	l.wantAlerts("job_lost 1")
}

// The mode is turned off right after a start: no decision ends it any more, and
// it ends all the same. No alert says that no runner came when one did.
func TestScalerOffSoonAfterAStart(t *testing.T) {
	for _, comes := range []bool{true, false} {
		l := waiting(t)
		l.one()
		l.minute()
		l.wantSent("start 1")
		if a := l.auto()[0]; a.Stage != "confirmed" || a.EndedAt != nil {
			t.Fatalf("row %+v", a)
		}
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`)
		if comes {
			l.on(0)
		}
		for range 3 {
			l.minute()
			l.wantAlerts()
		}
		if a := l.auto()[0]; comes && a.Ended != "on" || !comes && a.EndedAt != nil {
			t.Errorf("comes %v: row %+v", comes, a)
		}
		for range 12 {
			l.minute()
		}
		if !comes { // that is so, and says so once
			if a := l.auto()[0]; a.Ended != "failed" {
				t.Errorf("row %+v", a)
			}
			l.wantAlerts("no_effect 1")
			continue
		}
		l.wantAlerts()
		l.off(0)
		l.look()
		l.minute()
		l.wantAlerts()
		if a := l.auto(); len(a) != 1 || a[0].Ended != "on" {
			t.Errorf("rows %+v", a)
		}
	}
}

// Azure has no such VM: three answers in a row over five minutes end the row,
// the machine is off and costs nothing, and nobody is said to have stopped it.
func TestScalerVMGone(t *testing.T) {
	fail := func(l *liveFixture, code string) {
		l.az.set(func() { l.az.fail["read"] = &azureError{Code: code, Definite: code != azureUnavailable} })
	}
	for name, c := range map[string]struct {
		start  func(*testing.T) *liveFixture
		quiet  bool
		sent   string
		powers []string
	}{
		"stop":            {idling, true, "deallocate 1", []string{"off 1"}},
		"start":           {waiting, true, "start 1", []string{"off 1"}},
		"confirmed start": {waiting, false, "start 1", []string{"on 1", "off 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			begin := func() *liveFixture {
				l := c.start(t)
				l.one()
				l.az.set(func() { l.az.quiet = c.quiet })
				l.untilSent(c.sent)
				l.az.power(0, map[bool]azurePowerState{true: vmStopping, false: vmStarting}[strings.HasPrefix(c.sent, "d")])
				l.az.set(func() { l.az.quiet = true })
				return l
			}
			open := func(l *liveFixture) {
				t.Helper()
				if a := l.auto()[0]; a.EndedAt != nil {
					t.Fatalf("row %+v", a)
				}
			}
			l := begin()
			fail(l, azureNotFound)
			for range 5 { // often, but not for long
				l.look()
			}
			l.e.advance(goneFor - time.Second)
			l.look()
			open(l)
			fail(l, azureForbidden) // begins again
			l.look()
			fail(l, azureNotFound)
			l.look()
			l.e.advance(goneFor)
			l.look() // long, but not often
			open(l)
			l.look()
			a := l.auto()[0]
			if a.Ended != "gone" || a.Stage == "confirmed" != !c.quiet || !slices.Equal(l.powers(), c.powers) || l.mark(0) != "" {
				t.Errorf("row %+v, power %q, marked by %q", a, l.powers(), l.mark(0))
			}
			l.wantAlerts("vm_gone 1")
			l.wantSent(c.sent)

			for _, code := range []string{azureForbidden, azureCredential, azureUnavailable, azureInvalid} {
				l := begin()
				fail(l, code)
				for range 10 {
					l.look()
					l.e.advance(10 * time.Minute)
				}
				open(l)
			}
		})
	}
}

// One failed sign-in on the way is over with the next good read.
func TestScalerOldErrorIsCleared(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureCredential, Definite: true} })
	l.look()
	l.wantAlerts("azure_sign_in")
	l.az.set(func() { clear(l.az.fail) })
	l.look()
	l.wantAlerts()
	if a := l.auto()[0]; a.Error != "" || a.Stage != "confirmed" || a.EndedAt != nil {
		t.Errorf("row %+v", a)
	}
}

// A list from before the start has its runner at work. The agent called since,
// and the new list can't be read: the start is not over.
func TestScalerOldBusyEndsNoStart(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.wantSent("start 1")
	l.exec(`DELETE FROM jobs`)
	l.pass(true)
	l.pass(true)
	l.oldList(4*time.Minute, 0, true, true)
	l.hub(func() { l.gh.down, l.up[0] = true, true })
	l.pass(true)
	if a := l.auto()[0]; a.EndedAt != nil {
		t.Errorf("row %+v", a)
	}
	l.hub(func() { l.gh.down = false })
	l.on(0)
	l.pass(true)
	l.pass(true)
	if a := l.auto()[0]; a.Ended != "on" {
		t.Errorf("row %+v", a)
	}
}

// spent makes n the requests that the queue read and the scaler made just now.
// left is what GitHub says it has above the floor, until reset; below 0: unknown.
func (l *liveFixture) spent(n, left int, reset time.Duration) {
	l.t.Helper()
	cred, ok, err := l.e.srv.scalerCredential(l.t.Context())
	if err != nil || !ok {
		l.t.Fatalf("no App token: %v", err)
	}
	if err := l.e.srv.editGitHubBudget(l.t.Context(), cred.BudgetKey, func(b *githubBudget) error {
		b.FastMinutes = map[int64]int{l.e.now().Truncate(time.Minute).Unix(): n}
		b.Remaining, b.Reset = nil, l.e.now().Add(reset)
		if left >= 0 {
			left += cred.queueFloor()
			b.Remaining = &left
		}
		return nil
	}); err != nil {
		l.t.Fatal(err)
	}
}

// The queue read spends what a busy hour takes (TestQueueReadRequestsPerHour),
// or most of a lower cap: a machine is started all the same.
func TestScalerStartsInABusyHour(t *testing.T) {
	for _, c := range []struct{ limit, spent int }{{0, 2659}, {1000, 900}} {
		l := waiting(t)
		if err := l.e.st.PutSetting(t.Context(), store.SettingGitHubAppRequestsPerHour, c.limit); err != nil {
			t.Fatal(err)
		}
		l.spent(c.spent, -1, time.Hour)
		l.pass(true)
		l.wantSent("start 1")
	}
}

// polled makes the queue read read acme/web from a GitHub of its own.
func (l *liveFixture) polled() *queueHub {
	l.t.Helper()
	hub := &queueHub{runs: map[string][]*hubRun{}, remaining: 1 << 20}
	l.hub(func() { l.runs = hub })
	cred, ok, err := l.e.srv.scalerCredential(l.t.Context())
	if err != nil || !ok {
		l.t.Fatalf("no App token: %v", err)
	}
	if err := l.e.st.PutState(l.t.Context(), "github_poll_budget_key", cred.BudgetKey); err != nil {
		l.t.Fatal(err)
	}
	return hub
}

func (l *liveFixture) fastRead() {
	l.t.Helper()
	if _, err := l.e.srv.queueCycle(l.t.Context()); err != nil {
		l.t.Fatal(err)
	}
}

// The queue read leaves requests for starts and for the holds before stops only
// while one of them can be real, and more while machines can be stopped.
func TestScalerReserve(t *testing.T) {
	for _, c := range []struct {
		stops, starts bool
		want          int
	}{{true, true, 42}, {false, true, 45}, {true, false, 42}, {false, false, 50}} {
		l := newLiveFixture(t)
		l.live(c.stops, c.starts)
		hub := l.polled()
		for i := range 80 {
			hub.add("acme/web", int64(1000+i), l.e.now(), "queued", selfHosted, "queued")
		}
		l.e.advance(time.Minute)
		l.e.srv.renewAppToken(t.Context()) // asks for the repository once, which is no part of a read
		before, _, _ := hub.counts()
		l.fastRead()
		if after, _, _ := hub.counts(); after-before != c.want {
			t.Errorf("stops %v, starts %v: the read made %d requests, want %d", c.stops, c.starts, after-before, c.want)
		}
	}
	login := pollCredential{Source: api.SourcePollToken}
	if n := scalerReserve(login, api.ScalerSettings{Mode: api.ScalerDryRun, StartEnabled: true}, 1400); n != 0 {
		t.Errorf("%d of a login's requests are kept free", n)
	}
}

// Only stops take the extra part from the queue read. Without them, with the scaler
// off and with a person's login a read makes as many requests as ever.
func TestStopsAloneTakeMoreFromTheQueueRead(t *testing.T) {
	const app, login = api.SourceAppToken, api.SourcePollToken
	on, off := api.ScalerDryRun, api.ScalerOff
	for _, c := range []struct {
		source        string
		mode          string
		stops, starts bool
		limit, every  int
		want          int
	}{
		{app, on, false, false, 3000, 60, 50}, {app, on, false, true, 3000, 60, 45}, {app, on, true, false, 3000, 60, 42}, {app, on, true, true, 3000, 60, 42},
		{app, on, false, false, 3000, 90, 75}, {app, on, false, true, 3000, 90, 67}, {app, on, true, true, 3000, 90, 63},
		{app, on, false, false, 1000, 60, 16}, {app, on, false, true, 1000, 60, 15}, {app, on, true, true, 1000, 60, 14},
		{app, on, false, true, 400, 60, 8}, {app, on, true, true, 400, 60, 8},
		{app, off, true, true, 3000, 60, 50}, {login, on, true, true, 1400, 120, 46},
	} {
		set := api.Settings{QueueIntervalS: c.every, Scaler: api.ScalerSettings{Mode: c.mode, StopEnabled: c.stops, StartEnabled: c.starts}}
		if got := (pollCredential{Source: c.source}).queuePerRead(set, c.limit); got != c.want {
			t.Errorf("%+v: %d requests", c, got)
		}
	}
}

// An hour with 200 runs of 5 jobs, twice the busiest one measured, with starts on: every read sees every run and
// every waiting job, so none is too old to start a machine and no stop is held,
// and decisions may still ask for a job at the end.
func TestScalerReserveInABusyHour(t *testing.T) {
	l := newLiveFixture(t)
	hub, t0 := l.polled(), l.e.now()
	type event struct {
		at time.Duration
		do func()
	}
	var events []event
	for i := range 200 {
		created := time.Duration(i) * 18 * time.Second
		var hr *hubRun
		events = append(events, event{created, func() {
			hr = hub.add("acme/web", int64(1000+i), t0.Add(created), "queued", selfHosted, slices.Repeat([]string{"queued"}, 5)...)
		}})
		for k := range 5 {
			start := created + 20*time.Second + time.Duration(k)*40*time.Second
			end := start + 4*time.Minute
			events = append(events, event{start, func() { hub.start(hr, k, t0.Add(start)) }}, event{end, func() {
				hub.edit(func() {
					at := t0.Add(end)
					hr.jobs[k].Status, hr.jobs[k].Conclusion, hr.jobs[k].Completed, hr.run.Updated = "completed", "success", &at, at
					if k == 4 { // the last to end
						hr.run.Status, hr.run.Conclusion = "completed", "success"
					}
				})
			}})
		}
	}
	slices.SortStableFunc(events, func(a, b event) int { return int(a.at - b.at) })
	for m := range 60 {
		l.e.advance(time.Minute)
		for at := time.Duration(m+1) * time.Minute; len(events) > 0 && events[0].at <= at; events = events[1:] {
			events[0].do()
		}
		now := l.e.now()
		l.fastRead()
		gh, err := l.e.st.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if q := gh.Queue; q == nil || q.PauseReason != "" || q.Stale || q.ReadAt.Unix() != now.Unix() || store.QueueHoldsStops(q, now) != "" {
			t.Fatalf("read %d: %+v", m+1, q)
		}
		var old int
		if err := l.e.st.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'queued' AND synced_at < ?`, now.Unix()).Scan(&old); err != nil || old != 0 {
			t.Fatalf("read %d did not see %d waiting jobs: %v", m+1, old, err)
		}
	}
	if !l.e.srv.mayAsk(t.Context()) {
		t.Error("no request is left to ask for a job")
	}
}

// An open run is not read yet: a machine that is due is not stopped before it
// is, whether that is known at the decision or only right before the call. A
// start for a job that was read goes on. Before the first full sync neither
// does.
func TestScalerQueueNotRead(t *testing.T) {
	const why = "the jobs of some open runs are not read yet"
	unread := func(l *liveFixture) {
		at := l.e.now().Unix()
		if _, err := l.e.st.DB.Exec(`INSERT INTO runs (id, repo, workflow_name, status, run_attempt, created_at, updated_at) VALUES (901, 'acme/web', 'CI', 'queued', 1, ?, ?)`, at, at); err != nil {
			t.Error(err)
		}
	}
	read := func(l *liveFixture) {
		l.exec(`UPDATE runs SET jobs_synced_updated_at = updated_at, jobs_synced_attempt = run_attempt`)
	}
	l := idling(t)
	unread(l)
	for i := range 14 {
		l.minute()
		l.wantSent()
		if i == 5 {
			l.wantAlerts()
			if r := l.read().Refusals; !slices.ContainsFunc(r, func(r api.ScalerRefusal) bool {
				return r.MachineID == l.id[0] && r.Action == "stop" && r.Reason == "queue_not_read" && r.Detail == why
			}) {
				t.Errorf("refusals %+v", r)
			}
		}
	}
	l.wantAlerts("queue_not_read")
	if _, n := l.refusedRow("queue_not_read"); n != 1 {
		t.Errorf("%d rows", n)
	}
	read(l)
	l.minute()
	l.wantSent("deallocate 1")
	l.wantAlerts()

	// It comes between the decision and the call.
	l = idling(t)
	var came atomic.Bool
	l.az.set(func() { // the last check reads Azure first
		l.az.during = func(string) {
			if came.CompareAndSwap(false, true) {
				unread(l)
			}
		}
	})
	for i := 0; i < 5 && !came.Load(); i++ {
		l.minute()
	}
	l.wantSent()
	if got := l.refusedWhy(); !slices.Equal(got, []string{"queue_not_read"}) {
		t.Errorf("refused %q", got)
	}
	read(l)
	l.minute()
	l.wantSent("deallocate 1")

	l = waiting(t)
	unread(l)
	l.minute()
	l.wantSent("start 1")

	for _, start := range []func(*testing.T) *liveFixture{waiting, idling} {
		l := start(t)
		if err := l.e.st.QueueNewCredential(t.Context()); err != nil {
			t.Fatal(err)
		}
		for range 4 { // fast reads alone
			l.pass(true)
		}
		l.wantSent()
		if _, n := l.refusedRow("jobs_stale"); n == 0 {
			t.Error("no refusal")
		}
		for i := 0; i < 3 && len(l.az.calls()) == 0; i++ {
			l.minute()
		}
		if len(l.az.calls()) == 0 {
			t.Error("nothing sent after the first full sync")
		}
	}
}

// The fast read keeps failing while full syncs succeed: they keep the queue
// new, but don't list a re-run of an old run, so no machine is stopped until
// the fast read works again (#659).
func TestScalerStopsNothingWhileTheQueueReadFails(t *testing.T) {
	l := idling(t)
	l.live(false, false) // the machine gets due meanwhile
	hub := &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
	l.hub(func() { l.runs = hub })
	full := func() {
		if _, err := l.e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		l.groups(l.e.now())
	}
	fast := func(fails bool) {
		hub.edit(func() {
			hub.fail = func(path string) bool { return fails && strings.HasSuffix(path, "/actions/runs") }
		})
		if _, err := l.e.srv.queueCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		hub.edit(func() { hub.fail = nil })
		gh, err := l.e.st.JobGitHubStatus(t.Context())
		if err != nil || gh.Queue.Failed != fails || gh.Queue.PauseReason != "" {
			t.Fatalf("the fast read, failing %t: %+v %v", fails, gh.Queue, err)
		}
	}
	full()
	fast(false)
	for range 3 {
		l.pass(false)
		fast(true)
		l.e.advance(time.Second)
		full()
	}
	gh, err := l.e.st.JobGitHubStatus(t.Context())
	if err != nil || gh.Queue.Stale || !gh.Queue.Failed || gh.Queue.RunsUnread != 0 || !gh.Queue.ListCapped {
		t.Fatalf("after the full syncs: %+v %v", gh.Queue, err)
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.live(true, true)
	l.e.advance(time.Second)
	l.decideNow()
	l.wantSent()
	if a, n := l.refusedRow("queue_not_read"); n != 1 || a.Action != "stop" || a.MachineID != l.id[0] || a.Detail != "the last queue read failed" {
		t.Errorf("%d rows, %+v", n, a)
	}
	l.pass(false)
	fast(false)
	l.e.advance(time.Second)
	l.decideNow()
	l.wantSent("deallocate 1")
}

// The fast read fails for over 15 minutes, with a full sync every 6 (#662): the
// scaler gives one reason in one row throughout, and warns once after 10
// minutes, also while the last sync is too old to act on.
func TestScalerSaysOneReasonWhileTheQueueReadFails(t *testing.T) {
	l := idling(t)
	l.live(false, false) // the machine gets due meanwhile
	hub := &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
	l.hub(func() { l.runs = hub })
	fast := func(fails bool) {
		hub.edit(func() {
			hub.fail = func(path string) bool { return fails && strings.HasSuffix(path, "/actions/runs") }
		})
		if _, err := l.e.srv.queueCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		hub.edit(func() { hub.fail = nil })
	}
	full := func() {
		if _, err := l.e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		l.groups(l.e.now())
	}
	full()
	fast(false)
	for range 2 {
		l.pass(false)
		fast(true)
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.live(true, true)
	began := l.e.now()
	seen := map[bool]int{} // decisions on a queue too old to act on, and on a new one
	for i := range 18 {
		if i%6 == 5 {
			full()
			l.e.advance(time.Second)
		}
		l.pass(false)
		seen[l.read().Stale]++
		if got := l.refusal(0, "stop"); got != "queue_not_read the last queue read failed" {
			t.Errorf("minute %d: refusal %q", i+1, got)
		}
		want := []string{}
		if i >= 10 { // 10 minutes after the first decision
			want = append(want, "queue_not_read")
		}
		l.wantAlerts(want...)
		if len(want) > 0 {
			if a := l.read().Alerts[0]; !strings.Contains(a.Text, "the last queue read failed. It holds back 1 machine. GitHub could not be read for acme/web.") || strings.Contains(a.Text, "Nor is one started") != l.read().Stale || a.Since == nil || a.Since.Sub(began) > 2*time.Minute {
				t.Errorf("minute %d: alert %+v", i+1, a)
			}
		}
		fast(true)
		l.wantAlerts(want...)
	}
	if seen[true] < 6 || seen[false] < 2 {
		t.Errorf("decisions: %v", seen)
	}
	l.wantSent()
	if _, n := l.refusedRow("queue_not_read"); n != 1 {
		t.Errorf("%d rows: %q", n, l.rows())
	}
	if _, n := l.refusedRow("jobs_stale"); n != 0 {
		t.Errorf("%d rows of the other reason: %q", n, l.rows())
	}
	fast(false)
	l.e.advance(time.Second)
	l.decideNow()
	l.wantSent("deallocate 1")
	l.wantAlerts()
}

// While the fast read is paused no machine is stopped, however new the full
// sync is, also when the pause comes between the decision and the call. Starts
// go on.
func TestScalerStopsNothingWhileTheQueueReadIsPaused(t *testing.T) {
	const why = "the queue read is paused"
	pause := func(l *liveFixture) {
		at := l.e.now()
		l.queueState(api.QueueRead{ReadAt: &at, PauseReason: api.GitHubPauseReserve})
	}
	paused := func(l *liveFixture) {
		l.quiet(time.Minute + time.Second)
		l.sync()
		pause(l)
		l.decideNow()
	}
	l := idling(t)
	for range 4 {
		paused(l)
	}
	l.wantSent()
	if a, n := l.refusedRow("queue_not_read"); n != 1 || a.Action != "stop" || a.MachineID != l.id[0] || a.Detail != why {
		t.Errorf("%d rows, %+v", n, a)
	}
	l.minute() // it reads again
	l.wantSent("deallocate 1")

	l = idling(t)
	var came atomic.Bool
	l.az.set(func() { // the last check reads Azure first
		l.az.during = func(string) {
			if came.CompareAndSwap(false, true) {
				pause(l)
			}
		}
	})
	for i := 0; i < 5 && !came.Load(); i++ {
		l.minute()
	}
	l.wantSent()
	if got := l.refusedWhy(); !slices.Equal(got, []string{"queue_not_read"}) {
		t.Errorf("refused %q", got)
	}

	l = waiting(t)
	paused(l)
	l.wantSent("start 1")
}

// Without a request left, nothing starts. After 5 minutes a person is told, and
// it is over with the first start.
func TestScalerStartsHeldAlert(t *testing.T) {
	l := waiting(t)
	l.spent(queueRequestsOwn, -1, time.Hour)
	for range 5 { // 4 minutes and 4 seconds after the first
		l.minute()
	}
	l.wantAlerts()
	l.minute()
	l.wantSent()
	l.wantAlerts("starts_held")
	l.spent(0, -1, time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.wantAlerts()
}

// However often it is decided, decisions ask for no more than their share of an
// hour's requests, and for none past the cap or what GitHub has left. In a dry
// run the queue read comes first.
func TestScalerHourlyJobReads(t *testing.T) {
	l := waiting(t)
	srv := l.e.srv
	srv.jobs.requestLimit = 100
	ask := func(times int) (n int) {
		for range times {
			if srv.mayAsk(t.Context()) {
				n++
			}
		}
		return n
	}
	for _, every := range []time.Duration{time.Minute, 30 * time.Second, 10 * time.Second} {
		l.e.advance(2 * time.Hour)
		n := 0
		for range int(time.Hour / every) {
			n += ask(5)
			l.e.advance(every)
		}
		if n != 5 { // a tenth of the 100, two requests each
			t.Errorf("a decision every %s: %d jobs in an hour, want 5", every, n)
		}
	}
	for _, c := range []struct {
		stops, starts bool
		used, left    int
		reset         time.Duration
		want          int
	}{
		{true, true, 79, 5000, time.Hour, 1}, {true, true, 98, 5000, time.Hour, 1}, {true, true, 99, 5000, time.Hour, 0},
		{true, true, 0, 2, time.Hour, 1}, {true, true, 0, 1, time.Hour, 0},
		// One of the two is enough to keep the last tenth for decisions.
		{true, false, 98, 5000, time.Hour, 1}, {true, false, 99, 5000, time.Hour, 0}, {true, false, 0, 2, time.Hour, 1}, {true, false, 0, 1, time.Hour, 0},
		{false, true, 98, 5000, time.Hour, 1}, {false, true, 0, 2, time.Hour, 1},
		// With neither it is the queue's.
		{false, false, 88, 5000, time.Hour, 1}, {false, false, 89, 5000, time.Hour, 0},
		{false, false, 0, 11, time.Hour, 0}, {false, false, 0, 12, time.Hour, 1}, {false, false, 0, 2, time.Minute, 1}, {false, false, 0, 1, time.Minute, 0},
	} {
		l.e.advance(2 * time.Hour)
		srv.renewAppToken(t.Context()) // the last one is over
		l.live(c.stops, c.starts)
		l.spent(c.used, c.left, c.reset)
		if n := ask(1); n != c.want {
			t.Errorf("%+v: %d", c, n)
		}
	}
}

// The room runs out: nothing is started, and it says why.
func TestScalerNoRoomToAsk(t *testing.T) {
	l := waiting(t)
	l.e.srv.jobs.requestLimit = 9 // a tenth is less than one job
	l.minute()
	l.wantSent()
	if a, n := l.refusedRow("job_not_checked"); n == 0 || a.Action != "start" {
		t.Errorf("%d rows, %+v", n, a)
	}
}

// The password is changed between its check and the write.
func TestScalerCostsPasswordChanged(t *testing.T) {
	l := waiting(t)
	l.limit(100)
	l.e.srv.scaler.confirmed = func() {
		if err := l.e.st.PutSetting(t.Context(), store.SettingAdminPassword, "another hash"); err != nil {
			t.Error(err)
		}
	}
	got := string(l.e.mustStatus(401, "PATCH", "/api/ui/settings", `{"vm_limit":{"usd_per_day":101},"password":"`+testPassword+`"}`))
	limit, err := l.e.st.VMLimit(t.Context())
	if err != nil || limit.USDPerDay != 100 || !strings.Contains(got, `"unauthorized"`) {
		t.Errorf("%s, limit %+v, %v", got, limit, err)
	}
}

// A machine's price goes by its name, so while live a name that gives it a lower
// price, or a first one, needs the password too.
func TestScalerRenameNeedsThePassword(t *testing.T) {
	l := waiting(t)
	rename := func(want int, id, name, password string) {
		t.Helper()
		got := string(l.e.mustStatus(want, "PATCH", "/api/ui/machines/"+id, api.MachinePatch{DisplayName: name, Password: password}))
		if want == 401 && !strings.Contains(got, "wrong_password") {
			t.Errorf("%s: %s", name, got)
		}
		var now string
		if err := l.e.st.DB.QueryRow(`SELECT display_name FROM machines WHERE id = ?`, id).Scan(&now); err != nil || (now == name) != (want == 200) {
			t.Errorf("%s: now %q, %v", name, now, err)
		}
	}
	usd := func(v float64) *float64 { return &v }
	if err := l.e.st.PutSetting(t.Context(), store.SettingVMPrices, []api.VMPrice{
		{Names: []string{"build-1"}, ComputeUSDPerHour: usd(0.02)}, {Names: []string{"cheap-*"}, ComputeUSDPerHour: usd(0.01)}, {Names: []string{"dear-*"}, ComputeUSDPerHour: usd(0.03)},
	}); err != nil {
		t.Fatal(err)
	}
	id := l.id[0]
	rename(401, id, "cheap-1", "")
	rename(401, id, "cheap-1", "nope")
	rename(200, id, "dear-1", "")
	rename(200, id, "nobody-1", "") // without a price it is not started
	rename(401, id, "dear-2", "")
	rename(200, id, "dear-2", testPassword)
	rename(200, id, "cheap-1", testPassword)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[1:] })
	rename(200, id, "dear-1", "")
	rename(200, id, "cheap-2", "") // it is not on the list
	l.live(false, false)
	rename(200, l.id[1], "cheap-3", "") // nothing is live
}

// Turning off, or taking off the list, is never refused, whatever became of a
// start or stop that is under way, in the dashboard and on the command line.
func TestScalerOffUnderEveryAction(t *testing.T) {
	sent := func(start bool, power azurePowerState) func(*testing.T) *liveFixture {
		return func(t *testing.T) *liveFixture {
			l := map[bool]func(*testing.T) *liveFixture{true: waiting, false: idling}[start](t)
			l.one()
			l.az.set(func() { l.az.quiet = true })
			l.untilSent(map[bool]string{true: "start 1", false: "deallocate 1"}[start])
			if power != "" {
				l.az.power(0, power)
				l.look()
			}
			return l
		}
	}
	broken := func(l *liveFixture) {
		l.az.set(func() { l.az.fail["read"] = &azureError{Code: "credential", Definite: true} })
		l.look()
	}
	// The id is changed as a repair, and then Azure answers again.
	repaired := func(power azurePowerState) func(*liveFixture) {
		return func(l *liveFixture) {
			broken(l)
			l.e.mustStatus(200, "PATCH", "/api/ui/settings", map[string]any{"password": testPassword, "scaler": map[string]any{
				"mode": "dry_run", "machines": []map[string]string{{"machine_id": l.id[0], "azure_id": testVM(7)}, {"machine_id": l.id[1], "azure_id": testVM(1)}}}})
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines[0].AzureID = testVM(7) })
			l.az.set(func() { clear(l.az.fail) })
			l.az.power(0, power)
			l.look()
		}
	}
	for name, c := range map[string]struct {
		start func(*testing.T) *liveFixture
		then  func(*liveFixture)
		stage string
		error string
	}{
		"start sent":              {sent(true, ""), nil, "sent", ""},
		"stop sent":               {sent(false, ""), nil, "sent", ""},
		"starting":                {sent(true, vmStarting), nil, "starting", ""},
		"stopping":                {sent(false, vmStopping), nil, "stopping", ""},
		"on, no runner":           {sent(true, vmRunning), nil, "confirmed", ""},
		"start unreadable":        {sent(true, ""), broken, "sent", "credential"},
		"stop unreadable":         {sent(false, ""), broken, "sent", "credential"},
		"slow start":              {sent(true, vmStarting), func(l *liveFixture) { l.e.advance(time.Hour); l.look() }, "starting", ""},
		"slow stop":               {sent(false, vmStopping), func(l *liveFixture) { l.e.advance(time.Hour); l.look() }, "stopping", ""},
		"other id, then starting": {sent(true, ""), repaired(vmStarting), "starting", ""},
		"other id, then stopping": {sent(false, ""), repaired(vmStopping), "stopping", ""},
		"off the list": {sent(false, vmStopping), func(l *liveFixture) {
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[1:] })
		}, "stopping", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := c.start(t)
			if c.then != nil {
				c.then(l)
			}
			if a := l.auto()[0]; a.EndedAt != nil || a.Stage != c.stage || a.Error != c.error {
				t.Fatalf("row %+v", a)
			}
			was, err := l.e.st.ScalerSettings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, body := range []string{`{"mode":"off"}`, `{"mode":"dry_run"}`, `{"stop_enabled":false}`, `{"start_enabled":false}`, `{"max_on":1}`, `{"machines":[]}`} {
				l.set(func(s *api.ScalerSettings) { *s = was })
				l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":`+body+`}`)
				l.set(func(s *api.ScalerSettings) { *s = was })
				if _, err := changeScaler(t.Context(), l.e.st, "", store.ActorCLI, l.e.now(), []byte(body), nil); err != nil {
					t.Errorf("%s on the command line: %v", body, err)
				}
			}
		})
	}
}

// Fifty jobs wait and nothing can be started for them: GitHub is asked for
// nothing, so the read of the queue keeps its allowance.
func TestScalerNothingStartableAsksNothing(t *testing.T) {
	for name, change := range map[string]func(*liveFixture, *api.ScalerSettings){
		"all are on": func(l *liveFixture, _ *api.ScalerSettings) {
			for i := range 2 {
				l.on(i)
				l.az.power(i, vmRunning)
				l.agent[i], l.runner[i].Busy = true, true
			}
		},
		"most are on": func(_ *liveFixture, s *api.ScalerSettings) { s.MaxOn = 0 },
		"the limit":   func(l *liveFixture, _ *api.ScalerSettings) { l.limit(0.001) },
		"none fits": func(l *liveFixture, _ *api.ScalerSettings) {
			l.labels[0], l.labels[1] = []string{"self-hosted"}, []string{"self-hosted"}
		},
		"none may": func(_ *liveFixture, s *api.ScalerSettings) { s.Machines = nil },
	} {
		for _, live := range []bool{true, false} {
			l := waiting(t)
			l.live(false, false)
			for range 49 {
				l.job("queued", "", time.Hour)
			}
			l.set(func(s *api.ScalerSettings) {
				l.setUp(s)
				change(l, s)
				s.StopEnabled, s.StartEnabled = live, live
			})
			l.beat()
			before := l.asked()
			for range 5 {
				l.minute() // with lists that are recent
			}
			if n := l.asked() - before; n != 0 {
				t.Errorf("%s, live %v: %d requests", name, live, n)
			}
			l.wantSent()
		}
	}
}

// Fifty jobs wait and two starts follow. Each needs its own job. Each answer
// serves the next decision of the same minute, and the last check asks anew.
func TestScalerAsksWhatAStartNeeds(t *testing.T) {
	l := waiting(t)
	l.live(false, false)
	for range 49 {
		l.job("queued", "", time.Hour)
	}
	jobs := func(f func()) int {
		before, lists := l.asked(), l.reads()
		f()
		return l.asked() - before - (l.reads() - lists)
	}
	again := func(after time.Duration) func() {
		return func() {
			l.exec(`DELETE FROM scaler_actions`)
			l.e.advance(after)
			l.exec(`UPDATE jobs SET synced_at = ?`, l.e.now().Unix())
			l.queueRead(l.e.now())
			l.decideNow()
			if !slices.Contains(l.rows(), "start 1") || !slices.Contains(l.rows(), "start 2") {
				t.Errorf("rows %q", l.rows())
			}
		}
	}
	for _, c := range []struct {
		after time.Duration
		want  int // the job and its run
	}{{time.Second, 4}, {59 * time.Second, 0}, {time.Second, 4}} {
		if n := jobs(again(c.after)); n != c.want {
			t.Errorf("%s later: %d requests, want %d", c.after, n, c.want)
		}
	}
	l.live(true, true)
	row := api.ScalerAction{At: l.e.now(), MachineID: l.id[0], Action: "start", Kind: api.ScalerAuto, Demand: []string{"1"}, Takes: []string{"1"}, Requires: requiresS}
	if n := jobs(func() { l.e.srv.act([]api.ScalerAction{row}); l.e.srv.Wait() }); n != 2 {
		t.Errorf("%d requests right before a start, want 2", n)
	}
	l.wantSent("start 1")
}

// While live, a lower price of a listed machine, or a first one, lets more be
// spent, so it needs the password, by a pattern too. A higher or a removed one
// does not, and the day a machine cost money without a price nothing is started.
func TestScalerLowerPriceNeedsThePassword(t *testing.T) {
	l := waiting(t)
	patch := func(want int, password string, rows ...string) {
		t.Helper()
		l.prices(0.01, 0.02)
		body := `{"vm_prices":[` + strings.Join(rows, ",") + `],"vm_limit":{"usd_per_day":100},"password":"` + password + `"}`
		if got := string(l.e.mustStatus(want, "PATCH", "/api/ui/settings", body)); want == 401 && !strings.Contains(got, "wrong_password") {
			t.Errorf("%s: %s", body, got)
		}
		st, err := l.e.st.Settings(t.Context())
		if err != nil || want == 401 && (len(st.VMPrices) != 2 || *st.VMPrices[0].ComputeUSDPerHour != 0.01) {
			t.Errorf("%s: stored %+v, %v", body, st.VMPrices, err)
		}
	}
	row := func(name, usd string) string { return `{"names":["` + name + `"],"compute_usd_per_hour":` + usd + `}` }
	one, two := row("build-1", "0.01"), row("build-2", "0.02")
	lower := row("build-1", "0.005")
	for range 7 { // to be told to ask is no wrong password
		patch(401, "", lower, two)
	}
	patch(401, "nope", lower, two)
	patch(401, "", row("build-*", "0.01"))
	patch(200, testPassword, lower, two)
	patch(200, "", row("build-1", "0.03"), two)
	patch(200, "", one, two, row("other-1", "0.001"))
	patch(200, "", two) // a machine without a price is not started
	// Removed for free, it does not come back for less, or at all, without it.
	for _, r := range []string{lower, one, row("build-1", "5"), row("build-*", "5")} {
		l.prices(-1, 0.02)
		if got := string(l.e.mustStatus(401, "PATCH", "/api/ui/settings", `{"vm_prices":[`+r+`,`+two+`]}`)); !strings.Contains(got, "wrong_password") {
			t.Error(got)
		}
	}
	l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"vm_prices":[`+one+`,`+two+`],"password":"`+testPassword+`"}`)
	l.live(false, false)
	patch(200, "", lower, two)

	l = idling(t)
	// 1 was on today: these agents send no samples, so its hours are written here.
	l.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 600, 600)`, l.id[0], l.e.now().Truncate(time.Hour).Unix())
	l.off(0)
	l.live(false, false)
	l.minute()
	l.minute()
	l.live(true, true)
	l.hub(func() { l.agent[1], l.runner[1].Busy = true, true })
	l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"vm_prices":[`+two+`]}`)
	l.job("queued", "", time.Hour)
	l.minute()
	l.minute()
	l.wantSent()
	st := l.read()
	if !slices.Contains(st.NoPrice, l.id[0]) || !slices.ContainsFunc(st.Refusals, func(r api.ScalerRefusal) bool { return r.Action == "start" && r.Reason == "spend_unknown" }) {
		t.Errorf("no price %q, refusals %+v", st.NoPrice, st.Refusals)
	}
}

// The first observation must survive in the stored decision.
func firstListenerMiss(t *testing.T) *liveFixture {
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
	l.minute()
	l.wantSent("start 1")
	l.up[0], l.down[0] = true, true
	l.minute()
	l.wantSent("start 1")
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil || len(last.Misses) != 1 {
		t.Fatalf("first observation %v, %v, rows %+v", last.Misses, err, l.auto())
	}
	return l
}

// A failure interrupts the proof, even while the first list is still
// recent. An ordinary sync cannot bypass the retry pause.
func TestSharedListenerReadInterrupted(t *testing.T) {
	l := firstListenerMiss(t)
	l.hub(func() { l.gh.down = true })
	l.pass(true)
	l.wantSent("start 1")
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil || len(last.Misses) != 0 {
		t.Fatalf("failed read carried a miss %v, %v", last.Misses, err)
	}
	l.hub(func() { l.gh.down = false })
	before := l.reads()
	l.minute()
	if l.reads() != before {
		t.Fatal("retried inside the failure backoff")
	}
	l.minute()
	l.wantSent("start 1") // first new observation
	l.minute()
	l.wantSent("start 1", "start 2")
}

func TestSharedListenerReadSpacing(t *testing.T) {
	l := firstListenerMiss(t)
	before := l.reads()
	l.quiet(20 * time.Second)
	l.sync()
	l.decideNow()
	if l.reads() != before {
		t.Fatal("a new sync spent another checked read within the minute")
	}
	l.wantSent("start 1")
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil || len(last.Misses) != 1 {
		t.Errorf("an intervening sync lost the checked observation: %v, %v", last.Misses, err)
	}
	l.quiet(40 * time.Second)
	l.sync()
	l.decideNow()
	l.wantSent("start 1", "start 2")
}

func TestSharedListenerInterveningReturn(t *testing.T) {
	l := firstListenerMiss(t)
	l.down[0] = false // listener returned locally, even with GitHub still offline
	l.quiet(20 * time.Second)
	l.sync()
	l.decideNow()
	l.down[0] = true
	l.quiet(40 * time.Second)
	l.sync()
	l.decideNow()
	l.wantSent("start 1")
}

// The heartbeat and checked list can land just after the decision
// began. Count their actual observation times without moving the decision.
func TestSharedListenerCrossesSecond(t *testing.T) {
	l := firstListenerMiss(t)
	l.quiet(time.Minute)
	l.sync()
	s := l.e.srv
	start := l.e.now().Add(-time.Second)
	p, err := s.waitingPicture(t.Context(), start)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s.scale(t.Context(), start, p, settings)
	s.Wait()
	l.wantSent("start 1", "start 2")
}

// Use three eligible machines so a third wake would be visible.
func TestSharedListenerReplacement(t *testing.T) {
	l := firstListenerMiss(t)
	l.minute()
	l.wantSent("start 1", "start 2")
	rows := l.auto()
	if len(rows) != 2 || rows[0].Ended != scaler.EndFailed || rows[0].Error != scaler.EndMissing || !slices.Equal(rows[0].Takes, rows[1].Takes) {
		t.Fatalf("replacement %+v", rows)
	}
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool { return strings.Contains(a.Text, "two checks at least a minute apart") }) {
		t.Errorf("missing reason in %+v", l.read().Alerts)
	}
	l.down[0] = false
	l.on(0)
	for range 11 { // even if the second agent never calls
		l.minute()
	}
	l.wantSent("start 1", "start 2")
}

func TestSharedListenerAlternativeAfterPause(t *testing.T) {
	l := firstListenerMiss(t)
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
		s.MaxOn = 1 // hold the replacement until the first machine goes off
	})
	l.minute()
	l.wantSent("start 1")
	if got := l.auto()[0].Error; got != scaler.EndMissing {
		t.Fatalf("expected missing listener, got %q", got)
	}
	l.off(0)
	l.e.advance(scaler.FailedHold)
	l.renewTestToken()
	l.minute()
	l.wantSent("start 1", "start 2")
	if got := l.auto(); len(got) != 2 || !slices.Equal(got[1].Takes, got[0].Takes) {
		t.Fatalf("replacement after pause: rows %+v, refusals %+v", got, l.read().Refusals)
	}
}

func TestSharedListenerEvidence(t *testing.T) {
	route := newNeed("acme/web", sizeS)
	now := time.Unix(1750000000, 0)
	for _, change := range []string{"complete", "stale list", "partial list", "stale access", "incomplete inventory", "no heartbeat", "busy", "still listening", "offline registration gone",
		"lost, served", "lost, access lost too", "lost, never recorded", "lost, served another route", "lost, not gone", "lost, not gone, served another route", "lost, new id", "listed again, access unknown", "another one lost"} {
		t.Run(change, func(t *testing.T) {
			r := routeRunner{scope: "acme", rootHash: "one", githubID: 7, repos: []string{"acme/web"}, labels: sizeS, listed: true, snapshotAt: now.Unix()}
			read := listRead{at: now, checked: true, fresh: true}
			m := scaler.Machine{Power: scaler.On, Heartbeat: now, Wake: map[string]bool{}, Slots: []scaler.Slot{{Offline: true}}}
			switch change {
			case "stale list":
				read.at = now.Add(-2 * time.Minute)
			case "partial list":
				read.checked = false
			case "stale access":
				read.noAccess = true
			case "incomplete inventory":
				r.snapshotAt = 0
			case "no heartbeat":
				m.Heartbeat = time.Time{}
			case "busy":
				r.busy = true
			case "still listening":
				r.listener = true
			case "offline registration gone":
				r.listed = false
				m.Slots[0].Gone = true
			}
			// A full sync also lost what GitHub said of it.
			served := map[string]bool{"acme#7/one": true}
			if strings.HasPrefix(change, "lost") {
				r.listed, r.labels, r.repos, r.unknown = false, nil, nil, api.LabelsNotInGroups
				m.Slots[0].Gone = true
			}
			runners := []routeRunner{r}
			second := r // one that is proven missing
			second.rootHash, second.githubID, second.listed, second.labels, second.repos, second.unknown = "two", 9, true, sizeS, []string{"acme/web"}, ""
			switch change {
			case "lost, access lost too":
				runners[0].labels, runners[0].unknown = sizeS, "" // one AgentSmith registered
			case "lost, never recorded":
				served = nil
			case "lost, served another route":
				served["acme#7/one"] = false
			case "lost, not gone":
				m.Slots[0].Gone = false
			case "lost, not gone, served another route":
				served["acme#7/one"], m.Slots[0].Gone = false, false
				runners = append(runners, second)
				m.Slots = append(m.Slots, scaler.Slot{Offline: true})
			case "lost, new id":
				runners[0].githubID = 8
			case "listed again, access unknown":
				runners[0].repos, m.Slots[0].Gone = nil, true
			case "another one lost":
				runners = append(runners, routeRunner{scope: "acme", rootHash: "two", githubID: 9, unknown: api.LabelsNotInGroups, snapshotAt: now.Unix()})
				m.Slots = append(m.Slots, scaler.Slot{Gone: true})
			}
			f := scalerFacts{now: now, lists: map[string]listRead{"acme": read}}
			got := f.listenerMiss(routeMachine{runners: runners}, m, route, served)
			if (len(got.Listeners) > 0) != slices.Contains([]string{"complete", "offline registration gone", "lost, served", "lost, access lost too"}, change) {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// With the mode off a late start is failed once a list from after its deadline
// shows no matching runner. Until there is one nobody can say, also when only
// GitHub's list has the machine on.
func TestScalerOffModeEnd(t *testing.T) {
	for name, c := range map[string]struct {
		agent, later, gone bool
		want               string
	}{
		"agent, older list":            {true, false, false, scaler.EndDone},
		"only on an older list":        {false, false, false, scaler.EndDone},
		"agent, later list":            {true, true, false, scaler.EndFailed},
		"only on the later list":       {false, true, false, scaler.EndFailed},
		"agent, not on the later list": {true, true, true, scaler.EndDone},
	} {
		t.Run(name, func(t *testing.T) {
			l := waiting(t)
			l.minute()
			l.wantSent("start 1")
			l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`)
			l.hub(func() { // its runner came back without the job's label
				l.up[0], l.runner[0].Online = c.agent, true
				l.labels[0] = []string{"self-hosted", "linux", "docs"}
			})
			l.e.advance(scaler.StartTimeout - 30*time.Second)
			l.groups(l.e.now())
			l.e.advance(time.Minute)
			if c.later {
				if c.gone {
					l.names[0] = ""
				}
				l.groups(l.e.now())
			}
			l.beat()
			l.look()
			if got := l.auto()[0]; got.Ended != c.want {
				t.Errorf("ended %q, want %q", got.Ended, c.want)
			}
		})
	}
}
