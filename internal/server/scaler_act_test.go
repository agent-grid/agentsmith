//go:build !windows

package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// minute lets one pass and everything end that it began.
func (l *liveFixture) minute() {
	l.t.Helper()
	l.scalerFixture.minute()
	l.e.srv.Wait()
	l.look()
}

// look is one turn of the loop that follows what is under way.
func (l *liveFixture) look() {
	l.e.srv.followActions(l.t.Context())
	l.e.srv.Wait()
}

func (l *liveFixture) wantSent(want ...string) {
	l.t.Helper()
	got := l.az.calls()
	slices.Sort(got) // those of one decision go at the same time
	if !slices.Equal(got, want) {
		l.t.Errorf("sent to Azure %q, want %q", got, want)
	}
}

// off turns machine i off, at Azure too.
func (l *liveFixture) off(i int) {
	l.hub(func() { l.scalerFixture.off(i) })
	l.az.power(i, vmDeallocated)
}

// on is machine i after a start: its agent reports and GitHub lists it online.
func (l *liveFixture) on(i int) { l.hub(func() { l.up[i], l.runner[i].Online = true, true }) }

// powers is every recorded start and stop, oldest first: "on 1".
func (l *liveFixture) powers() []string {
	l.t.Helper()
	rows, err := l.e.st.DB.Query(`SELECT machine_id, kind FROM machine_power WHERE kind <> 'boot' ORDER BY at, machine_id = ?`, l.id[1])
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			l.t.Fatal(err)
		}
		out = append(out, kind+" "+map[string]string{l.id[0]: "1", l.id[1]: "2"}[id])
	}
	return out
}

// refusal is why nothing was started or stopped at the last decision, for
// machine i.
func (l *liveFixture) refusal(i int, action string) string {
	l.t.Helper()
	for _, r := range l.read().Refusals {
		if r.MachineID == l.id[i] && r.Action == action {
			return strings.TrimSpace(r.Reason + " " + r.Detail)
		}
	}
	return ""
}

func (l *liveFixture) auto() (out []api.ScalerAction) {
	l.t.Helper()
	for _, a := range l.read().Actions {
		if a.Kind == api.ScalerAuto && a.Stage != "" {
			out = append(out, a)
		}
	}
	slices.Reverse(out)
	return out
}

// hub changes what GitHub answers.
func (l *liveFixture) hub(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
}

func (l *liveFixture) reads() (n int) {
	l.hub(func() { n = l.gh.reads })
	return n
}

// waiting is a fixture with both machines off and one job over the limit.
func waiting(t *testing.T) *liveFixture {
	l := newLiveFixture(t)
	l.live(false, false)
	l.off(0)
	l.off(1)
	l.minute()
	l.live(true, true)
	l.job("queued", "", time.Hour)
	return l
}

// idling is a fixture whose machines are both idle for almost long enough:
// 1 may be stopped in the next minute, 2 is held.
func idling(t *testing.T) *liveFixture { return idlingN(t, 2) }

// idlingN has n machines. All but the last may be stopped.
func idlingN(t *testing.T, n int) *liveFixture {
	l := newLiveFixtureN(t, n)
	l.hub(func() { l.labels[n-1] = append(slices.Clone(sizeS), "keep-off") })
	l.live(false, false)
	for range 9 {
		l.minute()
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.wantRows()
	l.live(true, true)
	return l
}

func (l *liveFixture) untilSent(call string) {
	l.t.Helper()
	for range 5 {
		if len(l.az.calls()) > 0 {
			break
		}
		l.minute()
	}
	l.wantSent(call)
}

func TestScalerStartsForReal(t *testing.T) {
	l := waiting(t)
	l.minute()
	l.wantSent("start 1") // step 2, one job
	l.minute()            // the agent is not up yet
	rows := l.auto()
	if len(rows) != 1 || rows[0].Stage != "confirmed" || rows[0].Tries != 1 || rows[0].EndedAt != nil || !slices.Equal(rows[0].Demand, []string{"1"}) {
		t.Fatalf("rows %+v", rows)
	}
	if got := l.powers(); !slices.Equal(got, []string{"on 1"}) {
		t.Errorf("power changes %q", got)
	}
	if l.state(0) != "starting" {
		t.Errorf("state %s", l.state(0))
	}
	l.on(0)
	l.minute()
	l.minute()
	l.wantSent("start 1")
	if got := l.powers(); !slices.Equal(got, []string{"on 1"}) { // once per action
		t.Errorf("power changes %q", got)
	}
	srv := l.restart()
	l.e.advance(time.Second) // decisions in the same second are skipped
	srv.decideNow(t.Context())
	srv.Wait()
	if st := l.read(); st.AsOf == nil || !st.AsOf.Equal(l.e.now()) {
		t.Fatal("no new decision after restart")
	}
	l.wantSent("start 1")
	if rows := l.auto(); rows[0].Ended != "on" {
		t.Errorf("rows %+v", rows)
	}
}

// Both are due in the same pass and go at once. "stopping" is a state of its
// own: nothing is sent again, and it counts as on until Azure says deallocated.
func TestScalerStopsForReal(t *testing.T) {
	l := newLiveFixture(t)
	l.live(false, false)
	for range 9 {
		l.minute()
	}
	l.live(true, true)
	l.az.set(func() { l.az.quiet = true })
	for len(l.az.calls()) == 0 {
		l.minute()
	}
	l.wantSent("deallocate 1", "deallocate 2")
	if n := l.reads(); n != 1 {
		t.Errorf("GitHub's list was read %d times for one pass", n)
	}
	for i := range 2 { // GitHub and the agent have it off long before Azure does
		l.hub(func() { l.scalerFixture.off(i) })
		l.az.power(i, vmStopping)
	}
	l.job("queued", "", time.Hour) // they are no capacity for it, and can't be started yet
	for range 20 {
		l.minute()
	}
	l.wantSent("deallocate 1", "deallocate 2")
	if st := l.read(); st.On != 2 || l.state(0) != "stopping" || l.state(1) != "stopping" || l.refusal(0, "start") != "stopping" || len(l.powers()) != 0 {
		t.Errorf("status %+v, power %q", st, l.powers())
	}
	l.exec(`DELETE FROM jobs`)
	l.az.set(func() { l.az.quiet = false })
	l.off(0)
	l.off(1)
	l.minute()
	l.minute()
	if got := l.powers(); !slices.Equal(got, []string{"off 1", "off 2"}) {
		t.Errorf("power changes %q", got)
	}
	for _, a := range l.auto() {
		if a.Ended != "off" || *a.IdleS < 600 || a.DueAt.Sub(*a.IdleSince) != 10*time.Minute || a.At.Before(*a.DueAt) || a.At.Sub(*a.DueAt) > 2*time.Minute ||
			a.SentAt.Before(a.At) || !a.ConfirmedAt.After(a.SentAt.Add(19*time.Minute)) {
			t.Errorf("row %+v", a)
		}
	}
}

// Fourteen are due in one pass and one Azure call hangs: the other thirteen are
// sent at once, and the next pass runs on time.
func TestScalerStopsInParallel(t *testing.T) {
	const n = 14
	l := newLiveFixtureN(t, n)
	set := func(on bool) {
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.StopEnabled, s.StartEnabled, s.MaxOn = on, on, n })
	}
	prices := slices.Repeat([]float64{0.01}, n)
	l.prices(prices...)
	set(false)
	for range 9 {
		l.minute()
	}
	l.exec(`DELETE FROM scaler_actions`)
	set(true)
	hang := make(chan struct{})
	during := func(call string) {
		if call == "read 3" {
			<-hang
		}
	}
	l.az.set(func() { l.az.during = during })
	for range 5 {
		l.scalerFixture.minute()
		l.e.srv.scaler.actMu.Lock()
		begun := len(l.e.srv.scaler.acting) > 0
		l.e.srv.scaler.actMu.Unlock()
		if begun {
			break
		}
	}
	for end := time.Now().Add(20 * time.Second); len(l.az.calls()) < n-1 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if got := l.az.calls(); len(got) != n-1 || slices.Contains(got, "deallocate 3") {
		t.Fatalf("sent %q", got)
	}
	at := l.read().AsOf
	l.scalerFixture.minute()
	if !l.read().AsOf.After(*at) {
		t.Error("no decision while a call hangs")
	}
	l.az.set(func() { l.az.during = nil })
	close(hang)
	l.e.srv.Wait()
	if got := l.az.calls(); len(got) != n || got[n-1] != "deallocate 3" {
		t.Errorf("sent %q", got)
	}

	// A new process finds them all and sends none again.
	l.restart()
	if got := l.az.calls(); len(got) != n || len(l.powers()) != n {
		t.Errorf("after a restart: sent %q, power %q", got, l.powers())
	}
}

// One of a pass is refused by its last check: only that one is dropped.
func TestScalerOneStopRefused(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.labels[1] = sizeS })
	l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmRunning} })
	l.untilSent("deallocate 2")
	if got := l.refusal(0, "stop"); got != "" && got != "tag_missing" {
		t.Errorf("refusal %q", got)
	}
	l.minute()
	if got := l.refusal(0, "stop"); got != "tag_missing" {
		t.Errorf("refusal %q", got)
	}
}

// The idle clock is each machine's own: work on the other does not reset it.
func TestScalerIdleClocks(t *testing.T) {
	l := newLiveFixture(t)
	for range 5 {
		l.minute()
	}
	l.agent[1] = true
	l.minute()
	l.agent[1] = false
	for range 6 {
		l.minute()
	}
	l.wantSent("deallocate 1")
	l.off(0)
	for range 3 {
		l.minute()
	}
	l.wantSent("deallocate 1")
	for range 4 {
		l.minute()
	}
	l.wantSent("deallocate 1", "deallocate 2")
}

// Everything is checked again right before a start: what changed after the
// decision stops it, by name, and nothing is sent.
func TestScalerRechecksAStart(t *testing.T) {
	for name, c := range map[string]struct {
		change func(l *liveFixture)
		want   string
	}{
		"switched off":  {func(l *liveFixture) { l.live(true, false) }, ""},
		"left the list": {func(l *liveFixture) { l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[1:] }) }, ""},
		"tag gone": {func(l *liveFixture) {
			l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmDeallocated} })
		}, "tag_missing"},
		"on already":      {func(l *liveFixture) { l.az.power(0, vmRunning) }, "power_changed running"},
		"power not known": {func(l *liveFixture) { l.az.power(0, vmUnknown) }, "power_changed unknown"},
		"Azure down": {func(l *liveFixture) {
			l.az.set(func() { l.az.fail["read"] = &azureError{Code: "credential", Definite: true} })
		}, "azure_unreadable credential"},
		"GitHub down":         {func(l *liveFixture) { l.hub(func() { l.gh.down = true }) }, "github_unreadable"},
		"job taken":           {func(l *liveFixture) { l.hub(func() { l.gh.job[1] = "in_progress" }) }, "job_gone"},
		"queued but assigned": {func(l *liveFixture) { l.hub(func() { l.gh.assigned = "build-1-a" }) }, "job_gone"},
		"incomplete job":      {func(l *liveFixture) { l.hub(func() { l.gh.job[1] = "" }) }, "github_unreadable"},
		"incomplete run":      {func(l *liveFixture) { l.hub(func() { l.gh.runs = "" }) }, "github_unreadable"},
		"job pending":         {func(l *liveFixture) { l.hub(func() { l.gh.job[1] = "pending" }) }, "job_gone"},
		"job waiting":         {func(l *liveFixture) { l.hub(func() { l.gh.job[1] = "waiting" }) }, "job_gone"},
		"job requested":       {func(l *liveFixture) { l.hub(func() { l.gh.job[1] = "requested" }) }, "job_gone"},
		"run pending":         {func(l *liveFixture) { l.hub(func() { l.gh.runs = "pending" }) }, "job_gone"},
		"held at GitHub":      {func(l *liveFixture) { l.hub(func() { l.gh.labels[101] = append(slices.Clone(sizeS), "Keep-Off") }) }, "held"},
		"other labels now":    {func(l *liveFixture) { l.hub(func() { l.gh.labels[101] = []string{"self-hosted", "linux", "size-m"} }) }, "offers_unknown"},
		"runner not listed":   {func(l *liveFixture) { l.hub(func() { l.gh.gone[101] = true }) }, "power_unknown"},
		"runner online":       {func(l *liveFixture) { l.hub(func() { l.runner[0].Online = true }) }, "power_unknown"},
		"price gone":          {func(l *liveFixture) { l.prices(-1, 0.02) }, "price_unknown"},
		"limit reached":       {func(l *liveFixture) { l.limit(0.001) }, "max_usd"},
		"limit gone":          {func(l *liveFixture) { l.limit(0) }, "no_limit_set"},
		"most are on already": {func(l *liveFixture) { l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 0 }) }, "max_on"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := waiting(t)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
			// The change comes while Azure is asked, after the decision and before
			// GitHub is read. Machine 2 stays out of it.
			l.az.power(1, vmUnknown)
			once := false
			during := func(string) {
				if !once {
					once = true
					c.change(l)
					l.az.set(func() {})
				}
			}
			l.az.set(func() { l.az.during = during })
			if strings.HasPrefix(c.want, "tag") || strings.HasPrefix(c.want, "power_changed") || strings.HasPrefix(c.want, "azure") {
				c.change(l) // what the read itself says
				once = true
			}
			l.scalerFixture.minute()
			l.e.srv.Wait()
			if !once {
				t.Fatal("no start was tried")
			}
			l.wantSent()
			key := refusedKey{l.id[0], false}
			got := l.e.srv.scaler.refused[key].why
			if c.want == "" {
				if got.Reason != "switched_off" && got.Reason != "not_listed" {
					t.Errorf("refused: %+v", got)
				}
			} else if s := strings.TrimSpace(got.Reason + " " + got.Detail); s != c.want {
				t.Errorf("refused: %q, want %q", s, c.want)
			}
			if len(l.auto()) != 0 || len(l.powers()) != 0 {
				t.Errorf("rows %+v, power %q", l.auto(), l.powers())
			}
		})
	}
}

func (l *liveFixture) liveSet(s *api.ScalerSettings) {
	l.setUp(s)
	s.StopEnabled, s.StartEnabled = true, true
}

// The same for a stop.
func TestScalerRechecksAStop(t *testing.T) {
	for name, c := range map[string]struct {
		change func(l *liveFixture)
		early  bool // before the decision: what Azure's own answer says
		want   string
	}{
		"switched off": {change: func(l *liveFixture) { l.live(false, true) }, want: "switched_off"},
		"tag gone": {change: func(l *liveFixture) {
			l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmRunning} })
		}, early: true, want: "tag_missing"},
		"off already":       {change: func(l *liveFixture) { l.az.power(0, vmDeallocated) }, early: true, want: "power_changed deallocated"},
		"Azure down":        {change: func(l *liveFixture) { l.az.set(func() { l.az.fail["read"] = errors.New("x") }) }, early: true, want: "azure_unreadable unavailable"},
		"GitHub down":       {change: func(l *liveFixture) { l.hub(func() { l.gh.down = true }) }, want: "github_unreadable"},
		"runner busy":       {change: func(l *liveFixture) { l.hub(func() { l.gh.busy[101] = true }) }, want: "not_idle"},
		"runner not listed": {change: func(l *liveFixture) { l.hub(func() { l.gh.gone[101] = true }) }, want: "busy_unknown runner_not_listed"},
		"agent silent, runner not listed": {change: func(l *liveFixture) {
			l.hub(func() { l.up[0], l.gh.gone[101] = false, true })
			l.e.advance(store.OnlineAfter + time.Second)
		}, want: "power_unknown runner_not_listed"},
		"held at GitHub": {change: func(l *liveFixture) { l.hub(func() { l.gh.labels[101] = append(slices.Clone(sizeS), "keep-off") }) }, want: "held"},
		"reserved": {change: func(l *liveFixture) {
			l.hub(func() { l.gh.labels[101] = []string{"self-hosted", "agentsmith-release"} })
		}, want: "reserved"},
		"a job waits":     {change: func(l *liveFixture) { l.job("queued", "", 0) }, want: "work_waits"},
		"job in progress": {change: func(l *liveFixture) { l.job("in_progress", "build-1-a", 0) }, want: "not_idle"},
		"agent says busy": {change: func(l *liveFixture) { l.agent[0] = true; l.beat() }, want: "not_idle"},
		"last restart over budget": {change: func(l *liveFixture) {
			l.job("completed", "", time.Hour)
			l.limit(0.001)
			l.hub(func() { l.gh.labels[102] = []string{"self-hosted", "linux", "size-m", "keep-off"} })
		}, want: "last_on max_usd"},
		"minimum": {change: func(l *liveFixture) {
			l.set(func(s *api.ScalerSettings) {
				l.liveSet(s)
				s.MinOn = []api.ScalerMinOn{{Labels: []string{"linux"}, On: 2}}
			})
		}, want: "min_on"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := idling(t)
			tried := c.early
			if c.early {
				c.change(l)
			}
			during := func(string) {
				if !tried {
					tried = true
					c.change(l)
				}
			}
			l.az.set(func() { l.az.during = during })
			for range 5 {
				l.scalerFixture.minute()
				l.e.srv.Wait()
				if _, refused := l.e.srv.scaler.refused[refusedKey{l.id[0], true}]; refused {
					break
				}
			}
			l.wantSent()
			why := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why
			if got := strings.TrimSpace(why.Reason + " " + why.Detail); got != c.want {
				t.Errorf("refused: %q, want %q", got, c.want)
			}
			if len(l.auto()) != 0 || len(l.powers()) != 0 {
				t.Errorf("rows %+v, power %q", l.auto(), l.powers())
			}
		})
	}
}

// A refusal stands in the status and is one row, not one per try, and the other
// machine gets its turn meanwhile.
func TestScalerRefusedTakesTheNext(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
	l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmDeallocated} })
	l.minute()
	l.wantSent()
	l.minute()
	l.wantSent("start 2")
	if got := l.refusal(0, "start"); got != "tag_missing" {
		t.Errorf("refusal %q", got)
	}

	l = waiting(t)
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: "credential", Definite: true} })
	for range 10 {
		l.minute()
	}
	if got := l.refusal(0, "start"); got != "azure_unreadable credential" {
		t.Errorf("refusal %q", got)
	}
	l.wantRows("start 1 azure_unreadable credential", "start 2 azure_unreadable credential")
}

// GitHub's answer is at most 5 seconds old when Azure is asked.
func TestScalerSlowGitHub(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.gh.during = func() { l.e.advance(6 * time.Second) } })
	for range 3 {
		l.scalerFixture.minute()
		l.e.srv.Wait()
	}
	l.wantSent()
	l = idling(t)
	l.hub(func() {
		l.gh.during = func() {
			if l.gh.reads == 1 { // only the first is slow: read again
				l.e.advance(6 * time.Second)
			}
		}
	})
	l.untilSent("deallocate 1")
	if n := l.reads(); n < 2 {
		t.Errorf("%d reads", n)
	}
}

// The off switch works while an action is on its way: what was sent is looked
// up to its end, and nothing is sent again.
func TestScalerOffDuringAnAction(t *testing.T) {
	for _, off := range []string{`{"mode":"off"}`, `{"mode":"dry_run"}`, `{"stop_enabled":false}`} {
		l := idling(t)
		l.az.set(func() { l.az.quiet = true })
		l.untilSent("deallocate 1")
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":`+off+`}`)
		l.e.advance(2 * time.Minute)
		l.look()
		l.wantSent("deallocate 1")
		if a := l.auto()[0]; a.EndedAt != nil {
			t.Errorf("%s: row %+v", off, a)
		}

		l = idling(t)
		l.az.set(func() { l.az.quiet = true })
		l.untilSent("deallocate 1")
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":`+off+`}`)
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"machines":[]}}`) // it is followed to its end all the same
		l.az.power(0, vmDeallocated)
		l.look()
		if a := l.auto()[0]; a.Ended != "off" || !slices.Equal(l.powers(), []string{"off 1"}) {
			t.Errorf("%s: row %+v, power %q", off, a, l.powers())
		}
	}
}

// A new process finds the open row and asks Azure what became of it, and only
// then.
// A new server on the same database goes on with the same idle clocks.
func TestScalerIdleClockAfterARestart(t *testing.T) {
	l := newLiveFixture(t)
	l.live(false, false)
	for range 9 {
		l.minute()
	}
	l.wantRows()
	srv, err := New(l.e.srv.Cfg, l.e.st, l.e.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	var last scalerLast
	if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
		t.Fatal(err)
	}
	p, err := srv.waitingPicture(t.Context(), l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	settings, err := l.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	in, err := srv.scalerInput(t.Context(), l.e.now(), p, settings, last)
	if err != nil {
		t.Fatal(err)
	}
	if idle := l.e.now().Sub(in.Machines[0].IdleFrom); idle < 9*time.Minute || idle > 11*time.Minute {
		t.Errorf("idle for %s after a restart", idle)
	}
}

// GitHub hangs for the check of one pass: it is given up within its limit and
// read again, and what still fails is tried at a later pass.
func TestScalerGitHubHangs(t *testing.T) {
	l := idling(t)
	l.e.srv.scaler.listMax = 200 * time.Millisecond
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	l.hub(func() { l.gh.hang = map[int]chan struct{}{1: hang} })
	l.untilSent("deallocate 1") // the second read answers

	l = idling(t)
	l.e.srv.scaler.listMax = 200 * time.Millisecond
	l.hub(func() { l.gh.hang = map[int]chan struct{}{1: hang, 2: hang, 3: hang} })
	for range 2 {
		l.minute()
	}
	l.wantSent()
	l.untilSent("deallocate 1")
}

func (l *liveFixture) restart() *Server {
	l.t.Helper()
	srv, err := New(l.e.srv.Cfg, l.e.st, l.e.srv.Log)
	if err != nil {
		l.t.Fatal(err)
	}
	srv.Now, srv.jobs.githubBase, srv.scaler.newPower = l.e.srv.Now, l.e.srv.jobs.githubBase, l.e.srv.scaler.newPower
	srv.followActions(l.t.Context())
	srv.Wait()
	return srv
}

func TestScalerRestartInTheMiddle(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	l.restart()
	l.wantSent("deallocate 1")
	l.az.power(0, vmDeallocated)
	l.restart()
	l.restart()
	l.wantSent("deallocate 1")
	if a := l.auto()[0]; a.Ended != "off" || !slices.Equal(l.powers(), []string{"off 1"}) {
		t.Errorf("row %+v, power %q", a, l.powers())
	}
}

// A start that had no effect is sent at most three times, a minute apart; then it has
// failed and the machine is left alone for an hour.
func TestScalerNoEffect(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{nil, "no_effect"},
		{&azureError{Code: "unavailable"}, "unavailable"},
		{&azureError{Code: "rate_limited", Definite: true}, "rate_limited"},
	} {
		l := waiting(t)
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[:1] })
		l.az.set(func() { l.az.quiet, l.az.fail["start"] = true, c.err })
		l.scalerFixture.minute()
		l.e.srv.Wait()
		l.look()
		l.look()
		l.wantSent("start 1") // not at once
		for range 20 {
			l.minute()
		}
		l.wantSent("start 1", "start 1", "start 1")
		if a := l.auto(); len(a) != 1 || a[0].Ended != "failed" || a[0].Error != c.want || a[0].Tries != 3 || len(l.powers()) != 0 {
			t.Errorf("%v: rows %+v, power %q", c.err, a, l.powers())
		}
		if got := l.refusal(0, "start"); got != "start_failed" {
			t.Errorf("refusal %q", got)
		}
	}
}

// Without a clear answer it may have happened: Read decides, and it is not sent
// twice.
func TestScalerUnclearAnswer(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
	l.az.set(func() { l.az.fail["start"] = &azureError{Code: "unavailable"} }) // but it happens
	l.minute()
	l.minute()
	l.minute()
	l.wantSent("start 1")
	if a := l.auto(); a[0].Stage != "confirmed" || !slices.Equal(l.powers(), []string{"on 1"}) {
		t.Errorf("rows %+v, power %q", a, l.powers())
	}

	// No right to do it: that does not get better.
	l = waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[:1] })
	l.az.set(func() { l.az.fail["start"] = &azureError{Code: "forbidden", Definite: true} })
	for range 5 {
		l.minute()
	}
	l.wantSent("start 1")
	if a := l.auto(); a[0].Ended != "failed" || a[0].Error != "forbidden" {
		t.Errorf("rows %+v", a)
	}
}

// Azure can't be read after a stop was sent: however long that lasts, the row
// stays open, nothing is sent again, and what Azure says in the end is recorded.
func TestScalerStopNotConfirmed(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: "unavailable", Definite: true} })
	for range 16 {
		l.minute()
	}
	l.wantAlerts("stop_slow 1")
	open := func(stage, code string) {
		t.Helper()
		if a := l.auto()[0]; a.EndedAt != nil || a.Stage != stage || a.Error != code || len(l.powers()) != 0 {
			t.Errorf("row %+v, power %q", a, l.powers())
		}
	}
	open("sent", "unavailable")
	l.az.set(func() { clear(l.az.fail) })
	l.az.power(0, vmStopping)
	l.look()
	open("stopping", "")
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: "unavailable", Definite: true} })
	l.minute()
	open("stopping", "unavailable")
	l.az.set(func() { clear(l.az.fail) })
	l.off(0)
	l.look()
	l.wantSent("deallocate 1")
	if a := l.auto()[0]; a.Ended != "off" || !slices.Equal(l.powers(), []string{"off 1"}) || l.mark(0) != api.StoppedByScaler {
		t.Errorf("row %+v, power %q, mark %q", a, l.powers(), l.mark(0))
	}
	l.wantAlerts()
}

// A job that GitHub gives the machine between the last look and the stop is
// found, also when the poll brings it late. One that ended well before is not
// lost.
func TestScalerLostJob(t *testing.T) {
	for _, late := range []bool{false, true} {
		l := idling(t)
		l.az.set(func() { l.az.quiet = true })
		l.untilSent("deallocate 1")
		began := l.e.now()
		lose := func() {
			id := l.job("in_progress", "BUILD-1-A", time.Minute)
			l.exec(`UPDATE jobs SET started_at = ? WHERE id = ?`, began.Unix()+1, id)
			ok := l.job("completed", "build-1-a", time.Minute)
			l.exec(`UPDATE jobs SET started_at = ?, completed_at = ?, conclusion = 'success' WHERE id = ?`, began.Unix()-300, began.Unix()-200, ok)
		}
		if !late {
			lose()
		}
		l.e.advance(5 * time.Second)
		l.off(0)
		l.look()
		l.minute()
		if late {
			if a := l.auto()[0]; a.LostJob != "" {
				t.Errorf("row %+v", a)
			}
			lose()
		}
		l.minute()
		if a := l.auto()[0]; a.Ended != "off" || a.LostJob != "acme/web#1" {
			t.Errorf("late %v: row %+v", late, a)
		}
	}
}

// The machine is removed before GitHub's data brings the job that was lost at its
// stop: it is found all the same, by the runner's id and name together.
func TestScalerLostJobOfARemovedMachine(t *testing.T) {
	for _, c := range []struct {
		name    string
		removed bool
		runner  string
		id      int64
		want    string
	}{
		{"still there", false, "build-1-a", 101, "acme/web#700"},
		{"removed", true, "build-1-a", 101, "acme/web#700"},
		{"another runner with its name", true, "build-1-a", 999, ""},
		{"another runner with its id", true, "other", 101, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := idling(t)
			hub := l.polled()
			l.az.set(func() { l.az.quiet = true })
			l.untilSent("deallocate 1")
			started := l.e.now()
			l.e.advance(5 * time.Second)
			l.off(0)
			l.look()
			l.minute()
			if a := l.auto()[0]; a.Ended != "off" {
				t.Fatalf("row %+v", a)
			}
			if c.removed {
				if err := l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()); err != nil {
					t.Fatal(err)
				}
			}
			run := github.Run{ID: 70, Name: "CI", Event: "push", Status: "in_progress", Attempt: 1, Created: started, Updated: started}
			job := github.Job{ID: 700, Name: "build", Status: "in_progress", Created: started, Started: &started, RunnerID: &c.id, RunnerName: c.runner, Labels: []string{"self-hosted", "linux", "size-s"}}
			hub.mu.Lock()
			hub.runs["acme/web"] = append(hub.runs["acme/web"], &hubRun{run: run, jobs: []github.Job{job}})
			hub.mu.Unlock()
			l.fastRead()
			l.minute()
			l.minute()
			if a := l.auto()[0]; a.LostJob != c.want {
				t.Errorf("lost job %q, want %q", a.LostJob, c.want)
			}
		})
	}
}

// Jobs beyond the first step start the next machines at the next decision,
// whether or not the first ones are up.
func TestScalerNextStepAtOnce(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
	l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.minute()
	l.wantSent("start 1", "start 2")
}

// One machine that Azure does not answer for holds up neither the decisions nor
// the other machine.
func TestScalerSlowMachine(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s) })
	l.job("queued", "", time.Hour)
	hang, begun := make(chan struct{}), make(chan struct{})
	during := func(call string) {
		if call == "read 1" {
			begun <- struct{}{}
			<-hang
		}
	}
	l.az.set(func() { l.az.during = during })
	l.scalerFixture.minute()
	<-begun
	deadline := time.Now().Add(10 * time.Second)
	for len(l.az.calls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	l.wantSent("start 2")
	at := l.read().AsOf
	l.scalerFixture.minute()
	if !l.read().AsOf.After(*at) {
		t.Error("no decision while a machine hangs")
	}
	l.az.set(func() { l.az.during = nil })
	close(hang)
	l.e.srv.Wait()
}

// The limit is read at every decision: raising it is enough.
func TestScalerLimitRaised(t *testing.T) {
	l := waiting(t)
	l.limit(0.001)
	l.minute()
	l.minute()
	l.wantSent()
	l.limit(100)
	l.minute()
	l.wantSent("start 1")
}

// The wait counts from when the job became ready for a runner, not from its
// creation, and a job that is not ready starts nothing.
func TestScalerWaitCountsFromReady(t *testing.T) {
	l := waiting(t)
	l.exec(`DELETE FROM jobs`)
	id := l.job("pending", "", time.Hour)
	for range 5 {
		l.minute()
	}
	l.wantSent()
	l.exec(`UPDATE jobs SET status = 'queued' WHERE id = ?`, id)
	l.minute() // seen queued for the first time
	l.minute()
	l.wantSent()
	l.minute()
	l.minute()
	l.wantSent("start 1")

	// Queued at the first look, and old: how long it was pending is not known.
	l = waiting(t)
	l.exec(`UPDATE state SET value_json = json_set(value_json, '$.ready', json('{}')) WHERE key = 'scaler'`)
	l.minute()
	l.minute()
	l.wantSent()
	l.minute()
	l.minute()
	l.wantSent("start 1")
}

// Jobs that wait while an idle runner lacks only a label are reported, and may
// start a machine all the same.
func TestScalerWrongPool(t *testing.T) {
	l := waiting(t)
	l.on(1)
	l.az.power(1, vmRunning)
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m"} })
	l.minute()
	l.minute()
	wp := l.read().WrongPool
	if len(wp) != 1 || !slices.Equal(wp[0].Jobs, []string{"1"}) || !slices.Equal(wp[0].Machines, []string{l.id[1]}) || wp[0].Requires != "acme/web: linux, self-hosted, size-s" {
		t.Errorf("wrong pool %+v", wp)
	}
	l.wantSent("start 1")
}

// A dry run asks Azure nothing and records no power change, with everything
// else set.
func TestScalerDryRunSendsNothing(t *testing.T) {
	l := waiting(t)
	l.live(false, false)
	l.az.set(func() { l.az.during = func(call string) { t.Error(call) } })
	for range 5 {
		l.minute()
	}
	l.wantSent()
	l.wantRows("start 1")
	if got := l.powers(); len(got) != 0 {
		t.Errorf("power changes %q", got)
	}
	// Switched on, the dry run's rows are over and hold up no real start.
	l.az.set(func() { l.az.during = nil })
	l.live(true, true)
	l.minute()
	l.wantSent("start 1")
	if n := len(l.auto()); n != 1 {
		t.Errorf("%d real rows: %s", n, fmt.Sprint(l.rows()))
	}
}

// With starts on, a repo that is watched only lately keeps no machine on: a job
// that waits starts one again.
func TestScalerShortHistoryWithStarts(t *testing.T) {
	l := idling(t)
	l.exec(`UPDATE repos SET first_polled_at = ?`, l.e.now().Add(-time.Hour).Unix())
	l.untilSent("deallocate 1")

	l = idling(t)
	l.exec(`UPDATE repos SET first_polled_at = ?`, l.e.now().Add(-time.Hour).Unix())
	l.live(true, false)
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m", "keep-off"} }) // 1 is the last one of its labels
	for range 5 {
		l.minute()
	}
	l.wantSent()
	if got := l.refusal(0, "stop"); got != "last_on" {
		t.Errorf("refusal %q", got)
	}
}

// Machines share a list only when it was read after each was decided.
func TestScalerSharedList(t *testing.T) {
	l := newLiveFixture(t)
	srv := l.e.srv
	cred, _, err := srv.scalerCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client, err := srv.newGitHubClient(cred, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := l.e.now()
	first := srv.sharedList(client, "acme", now, false)
	if srv.sharedList(client, "acme", now, false) != first {
		t.Error("read twice for one pass")
	}
	l.e.advance(time.Second)
	if srv.sharedList(client, "acme", l.e.now(), false) == first {
		t.Error("a list from before the decision was used")
	}
	ordinary := srv.sharedList(client, "acme/web", l.e.now(), false)
	checked := srv.sharedList(client, "acme/web", l.e.now(), true)
	if checked == ordinary || srv.sharedList(client, "acme/web", l.e.now(), true) != checked {
		t.Error("only a fully checked read can satisfy a shared machine")
	}
	srv.Wait()
}

// mark is who marked machine i as stopped on purpose; "" for nobody.
func (l *liveFixture) mark(i int) (by string) {
	l.t.Helper()
	if err := l.e.st.DB.QueryRow(`SELECT CASE WHEN stopped_at > 0 THEN stopped_by ELSE '' END FROM machines WHERE id = ?`, l.id[i]).Scan(&by); err != nil {
		l.t.Fatal(err)
	}
	return by
}

// A stop marks the machine as stopped on purpose when Azure confirms it, and
// only then. Neither a later look, one with an older row, nor a restart sets
// the mark again.
func TestScalerMarksAStop(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.quiet = true })
	l.untilSent("deallocate 1")
	if got := l.mark(0); got != "" {
		t.Errorf("marked by %q before it was confirmed", got)
	}
	open, err := l.e.st.OpenScalerActions(t.Context(), l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(open, func(a api.ScalerAction) bool { return a.Kind == api.ScalerAuto })
	if i < 0 {
		t.Fatalf("no open stop: %+v", open)
	}
	l.off(0)
	l.look()
	if got := l.mark(0); got != api.StoppedByScaler {
		t.Fatalf("marked by %q", got)
	}
	if err := l.e.st.ClearMachineStopped(t.Context(), l.id[0]); err != nil {
		t.Fatal(err)
	}
	l.look()
	l.restart()
	l.e.srv.followAction(t.Context(), open[i])
	if got := l.mark(0); got != "" {
		t.Errorf("marked again by %q", got)
	}
}

// A start clears the mark when it is sent, whoever set it, and a dry run
// leaves it.
func TestScalerStartClearsTheMark(t *testing.T) {
	l := waiting(t)
	l.job("queued", "", time.Hour)
	for i, by := range []string{api.StoppedByScaler, api.StoppedByUser} {
		if err := l.e.st.SetMachineStopped(t.Context(), l.id[i], by, l.e.now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	l.live(false, false)
	l.minute()
	if l.mark(0) == "" || l.mark(1) == "" {
		t.Error("a dry run cleared a mark")
	}
	l.live(true, true)
	l.az.set(func() { l.az.quiet = true }) // sent is enough
	l.minute()
	l.wantSent("start 1", "start 2")
	if l.mark(0) != "" || l.mark(1) != "" {
		t.Errorf("marks %q and %q after the start", l.mark(0), l.mark(1))
	}
}

// A mark that can't be written holds up neither the stop nor the start.
func TestScalerMarkFails(t *testing.T) {
	l := idling(t)
	l.exec(`CREATE TRIGGER no_mark BEFORE UPDATE OF stopped_at ON machines BEGIN SELECT RAISE(ABORT, 'no mark'); END`)
	l.untilSent("deallocate 1")
	l.off(0)
	l.look()
	if a := l.auto()[0]; a.Ended != "off" {
		t.Errorf("%+v", a)
	}
	l = waiting(t)
	l.exec(`CREATE TRIGGER no_mark BEFORE UPDATE OF stopped_at ON machines BEGIN SELECT RAISE(ABORT, 'no mark'); END`)
	l.minute()
	l.wantSent("start 1")
}

func TestScalerLongWait(t *testing.T) {
	t.Run("free peer belongs to a group without repo access", func(t *testing.T) {
		l := waiting(t)
		l.on(1)
		l.az.power(1, vmRunning)
		l.e.advance(time.Minute)
		l.beat()
		l.sync()
		snapshot := store.RunnerGroupSnapshot{AttemptAt: l.e.now(), Credential: l.cred, Watched: []string{"acme/web"}, LastOK: true}
		for i, repo := range []string{"acme/web", "acme/other"} {
			id := int64(101 + i)
			snapshot.Groups = append(snapshot.Groups, store.RunnerGroup{
				ID: int64(i + 1), Name: buildN(i), Repos: []string{repo}, Members: map[int64][]string{id: sizeS},
				Names: map[int64]string{id: l.names[i]}, States: map[int64]store.RunnerState{id: l.runner[i]},
			})
		}
		if err := l.e.st.SaveRunnerGroups(t.Context(), "acme", snapshot); err != nil {
			t.Fatal(err)
		}
		l.decideNow()
		l.wantSent("start 1")
	})
	t.Run("access expires before the last check", func(t *testing.T) {
		l := waiting(t)
		l.az.set(func() {
			l.az.during = func(string) { l.groups(l.e.now().Add(-24 * time.Hour)) }
		})
		l.minute()
		l.wantSent()
		if len(l.refusedWhy()) == 0 {
			t.Fatal("did not reach the last check")
		}
	})
	t.Run("GitHub names an assignee despite queued status", func(t *testing.T) {
		l := waiting(t)
		l.hub(func() { l.gh.assigned = "build-1-a" })
		l.minute()
		l.wantSent()
		l.wantRows()
	})
	t.Run("one failed job check holds stops without spending the remaining allowance", func(t *testing.T) {
		l := idling(t)
		l.hub(func() { l.labels[1], l.gh.noJobs = sizeS, true })
		for range 5 {
			l.job("queued", "", time.Hour)
		}
		for range 3 {
			before, lists := l.asked(), l.reads()
			l.minute()
			if got := (l.asked() - before) - (l.reads() - lists); got > 1 {
				t.Fatalf("%d job checks despite the first failure", got)
			} else if got == 1 {
				l.wantSent()
				return
			}
		}
		t.Fatal("no check for an idle stop")
	})
	t.Run("incomplete read cannot release stops", func(t *testing.T) {
		l := idling(t)
		l.hub(func() { l.labels[1] = sizeS })
		id := l.job("queued", "", time.Hour)
		l.hub(func() { l.gh.job[id] = "" })
		before, lists := l.asked(), l.reads()
		for range 3 {
			l.minute()
		}
		l.wantSent()
		if l.asked()-before == l.reads()-lists {
			t.Fatal("the job was never checked")
		}
	})
	t.Run("overlapping decisions claim the same job", func(t *testing.T) {
		l := waiting(t)
		l.minuteOff()
		l.live(true, true)
		var rows []api.ScalerAction
		for _, machine := range l.id {
			rows = append(rows, api.ScalerAction{At: l.e.now(), MachineID: machine, Action: "start", Kind: api.ScalerAuto, Demand: []string{"1"}, Takes: []string{"1"}, Requires: requiresS})
		}
		twoAtOnce(l, rows, refusedJobGone)
	})
	t.Run("idle peer never takes the job", func(t *testing.T) {
		l := waiting(t)
		l.on(1)
		l.az.power(1, vmRunning)
		l.minute()
		l.wantSent("start 1")
		l.on(0)
		for range 13 {
			l.minute()
		}
		l.wantSent("start 1")
	})
	t.Run("arrived before stop dispatch", func(t *testing.T) {
		l, rows := lastTwo(t)
		l.job("queued", "", time.Hour)
		l.e.srv.act(rows)
		l.e.srv.Wait()
		l.wantSent()
		for i := range l.id {
			r := l.e.srv.scaler.refused[refusedKey{l.id[i], true}]
			if r.why.Reason != "work_waits" {
				t.Errorf("machine %d: %+v", i, r)
			}
		}
	})
	t.Run("another machine's job cannot prove this start", func(t *testing.T) {
		l := waiting(t)
		l.job("queued", "", time.Hour)
		l.minuteOff()
		l.live(true, true)
		l.hub(func() { l.gh.job[2] = "completed" })
		row := api.ScalerAction{At: l.e.now(), MachineID: l.id[1], Action: "start", Kind: api.ScalerAuto, Demand: []string{"1", "2"}, Takes: []string{"2"}, Requires: requiresS}
		l.e.srv.act([]api.ScalerAction{row})
		l.e.srv.Wait()
		l.wantSent()
		if r := l.e.srv.scaler.refused[refusedKey{l.id[1], false}]; r.why.Reason != refusedJobGone {
			t.Fatalf("refusal %+v", r)
		}
	})
}
