//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (h *heldFixture) open() (machines []string) {
	h.t.Helper()
	holds, err := h.e.st.ScalerHolds(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	for _, x := range holds {
		machines = append(machines, x.MachineID)
	}
	return machines
}

// No more than max_held machines are held at once, also while the labels of one
// are not back. One that can't be held does not keep the others waiting.
func TestHoldsAtOnce(t *testing.T) {
	h := newHeldFixtureN(t, 4)
	h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.MaxHeld = 1 })
	h.hub(func() { h.gh.own[101] = true })
	turns := func(n int) {
		t.Helper()
		for range n {
			h.renewTestToken()
			h.turn()
			if got := h.open(); len(got) > 1 {
				t.Fatalf("%d machines are held", len(got))
			}
		}
	}
	turns(6)
	first := h.open()
	if len(first) != 1 || first[0] == h.id[0] {
		t.Fatalf("held: %q", first)
	}
	other := h.id[1]
	if other == first[0] {
		other = h.id[2]
	}
	refused := func(id string) holdWhy { return h.e.srv.scaler.holds.refused[id].why }
	if got := refused(other); got != (holdWhy{holdEnough, ""}) {
		t.Errorf("the other one: %+v", got)
	}
	if got := refused(h.id[0]); got != (holdWhy{holdOwnLabels, "build-1-a"}) && got != (holdWhy{holdEnough, ""}) {
		t.Errorf("the one with GitHub's labels: %+v", got)
	}

	// Its hold ends, but its labels don't come back.
	i := slices.Index(h.id[:], first[0])
	h.hub(func() { h.labels[i] = stopHeld })
	h.exec(`UPDATE scaler_holds SET phase = 'release', release_at = ?`, h.e.now().Unix())
	turns(6)
	if got := h.open(); !slices.Equal(got, first) {
		t.Fatalf("held now: %q, before: %q", got, first)
	}
	h.hub(func() { h.labels[i] = customS })
	turns(8)
	if got := h.open(); !slices.Equal(got, []string{other}) {
		t.Errorf("once its labels are back: %q, want %q", got, other)
	}
}

// A machine that can't be held does not win every decision: another one that may go
// in its place is held, and that hold is not dropped when the first is tried again.
func TestHoldGoesToAnother(t *testing.T) {
	for bad := range 2 {
		h := newHeldFixtureN(t, 3)
		h.set(func(s *api.ScalerSettings) {
			h.liveSet(s)
			s.MinOn = []api.ScalerMinOn{{Labels: customS, On: 1}}
		})
		h.hub(func() { h.gh.own[int64(101+bad)] = true })
		var hold int64
		for range 12 {
			h.renewTestToken()
			h.turn()
			holds, err := h.e.st.ScalerHolds(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(holds) == 1 && hold == 0 {
				hold = holds[0].ID
			}
			if hold != 0 && (len(holds) != 1 || holds[0].ID != hold || holds[0].MachineID != h.id[1-bad] || holds[0].Phase != store.HoldWanted) {
				t.Fatalf("machine %d can't be held; first hold %d, now %+v", bad+1, hold, holds)
			}
		}
		if hold == 0 {
			t.Errorf("machine %d can't be held, and the other one is not: %+v", bad+1, h.e.srv.scaler.holds.refused)
		}
	}
}

// What the settings say when the hold is written counts, not what they said before
// GitHub was read.
func TestHoldGoesByTheSettingsAfterTheRead(t *testing.T) {
	for name, c := range map[string]struct {
		change func(s *api.ScalerSettings)
		held   int
		why    string
	}{
		"nothing changed": {func(*api.ScalerSettings) {}, 3, ""},
		"a lower limit":   {func(s *api.ScalerSettings) { s.MaxHeld = 1 }, 1, holdEnough},
		"stops off":       {func(s *api.ScalerSettings) { s.StopEnabled = false }, 0, holdSwitchedOff},
		"all off":         {func(s *api.ScalerSettings) { s.Mode = api.ScalerOff }, 0, holdSwitchedOff},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixtureN(t, 4) // three are due
			now := h.e.now()
			for i, id := range h.id[:3] {
				h.e.srv.wantHold(id, holdWanted{vm: testVM(i)})
			}
			changed := false
			h.q.edit(func() {
				h.q.fail = func(string) bool {
					if !changed {
						changed = true
						if err := h.e.st.UpdateScalerSettings(t.Context(), "", store.ActorCLI, now, func(cur api.ScalerSettings, _ []api.ScalerAction) (api.ScalerSettings, error) {
							c.change(&cur)
							return cur, nil
						}); err != nil {
							t.Error(err)
						}
					}
					return false
				}
			})
			h.follow()
			if !changed {
				t.Fatal("GitHub was not read")
			}
			if got := h.open(); len(got) != c.held {
				t.Errorf("held: %q, want %d", got, c.held)
			}
			n := 0
			for _, r := range h.e.srv.scaler.holds.refused {
				if n++; r.why.Why != c.why {
					t.Errorf("refused for %+v, want %q", r.why, c.why)
				}
			}
			if n != 3-c.held {
				t.Errorf("%d refused", n)
			}
		})
	}
}

// Several machines that can't be held don't take turns among themselves for ever.
func TestHoldTurns(t *testing.T) {
	h := newHeldFixtureN(t, 6) // five are due
	h.set(func(s *api.ScalerSettings) {
		h.liveSet(s)
		s.MinOn = []api.ScalerMinOn{{Labels: customS, On: 4}}
	})
	good := slices.Min(h.id[:5]) // the last in order
	h.hub(func() {
		for i, id := range h.id[:5] {
			h.gh.own[int64(101+i)] = id != good
		}
	})
	for n := range 15 {
		h.renewTestToken()
		h.turn()
		got := h.open()
		if len(got) > 1 || len(got) == 1 && got[0] != good {
			t.Fatalf("held: %q", got)
		}
		if len(got) == 1 {
			t.Logf("after %d minutes", n+1)
			return
		}
	}
	t.Fatalf("the one that can be held got no turn: %+v", h.e.srv.scaler.holds.refused)
}

// A request for a hold counts for what was checked: the VM, its shutdown time and
// that a decision still wants the stop.
func TestHoldGoesByWhatWasChecked(t *testing.T) {
	settings := func(h *heldFixture, f func(s *api.ScalerSettings)) {
		if err := h.e.st.UpdateScalerSettings(h.t.Context(), "", store.ActorCLI, h.e.now(), func(cur api.ScalerSettings, _ []api.ScalerAction) (api.ScalerSettings, error) {
			f(&cur)
			return cur, nil
		}); err != nil {
			h.t.Error(err)
		}
	}
	left := func(d time.Duration) func(h *heldFixture) holdWanted {
		return func(h *heldFixture) holdWanted {
			return holdWanted{vm: testVM(0), guarded: true, due: h.e.now().Add(d)}
		}
	}
	guard := func(h *heldFixture) { settings(h, func(s *api.ScalerSettings) { s.GuardLeadS = 3600 }) }
	for name, c := range map[string]struct {
		want   func(h *heldFixture) holdWanted
		during func(h *heldFixture)
		held   bool
	}{
		"nothing changed": {left(time.Hour), func(*heldFixture) {}, true},
		"the guard is set, and the time was not read": {func(*heldFixture) holdWanted { return holdWanted{vm: testVM(0)} }, guard, false},
		"it was, and there is an hour":                {left(time.Hour), guard, true},
		"and there is less":                           {left(time.Hour - time.Second), guard, false},
		"the read took too long":                      {left(time.Hour + 30*time.Second), func(h *heldFixture) { guard(h); h.e.advance(31 * time.Second) }, false},
		"Azure never turns it off":                    {func(*heldFixture) holdWanted { return holdWanted{vm: testVM(0), guarded: true} }, guard, true},
		"another VM": {left(9 * time.Hour), func(h *heldFixture) {
			settings(h, func(s *api.ScalerSettings) {
				s.Machines = slices.Clone(s.Machines) // changed in place, nothing would be written
				s.Machines[0].AzureID = testVM(7)
			})
		}, false},
		"not listed any more": {left(9 * time.Hour), func(h *heldFixture) {
			settings(h, func(s *api.ScalerSettings) { s.Machines = s.Machines[1:] })
		}, false},
		"a newer decision wants another": {left(9 * time.Hour), func(h *heldFixture) {
			if err := h.e.srv.dropHolds(h.t.Context(), h.e.now().Add(time.Second), scaler.Decision{Actions: []scaler.Action{{Stop: true, Machine: h.id[1]}}}); err != nil {
				h.t.Error(err)
			}
		}, false},
		"a newer decision wants it too": {left(9 * time.Hour), func(h *heldFixture) {
			if err := h.e.srv.dropHolds(h.t.Context(), h.e.now().Add(time.Second), scaler.Decision{Actions: []scaler.Action{{Stop: true, Machine: h.id[0]}}}); err != nil {
				h.t.Error(err)
			}
		}, true},
		"a newer try found something against it": {left(9 * time.Hour), func(h *heldFixture) {
			h.e.srv.setRefused(api.ScalerAction{MachineID: h.id[0], Action: "stop"}, scaler.Refusal{Reason: guardShort})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.e.srv.wantHold(h.id[0], c.want(h))
			read := false
			h.q.edit(func() {
				h.q.fail = func(string) bool {
					if !read {
						read = true
						c.during(h)
					}
					return false
				}
			})
			h.follow()
			if got := h.open(); !read || (len(got) == 1) != c.held {
				t.Errorf("read %v, held %q, want %v", read, got, c.held)
			}
			if _, ok := h.e.srv.scaler.holds.want[h.id[0]]; ok {
				t.Error("it is still asked for")
			}
		})
	}
}

// With the early margin of the first check: 62 minutes and 15 seconds.
func TestHoldTooLate(t *testing.T) {
	h := newHeldFixture(t)
	h.renew(120)
	set := api.ScalerSettings{GuardLeadS: 2700}
	due, why, _ := h.e.srv.holdTooLate(t.Context(), h.az, testVM(0), set)
	if why != "" || due.Sub(h.e.now()) > 2*time.Hour || due.Sub(h.e.now()) < 119*time.Minute {
		t.Fatalf("due %v, %q", due, why)
	}
	at := h.e.now()
	h.e.srv.Now = func() time.Time { return at }
	for left, want := range map[time.Duration]string{62*time.Minute + 15*time.Second: "", 62*time.Minute + 14*time.Second: guardShort} {
		at = due.Add(-left)
		if _, got, _ := h.e.srv.holdTooLate(t.Context(), h.az, testVM(0), set); got != want {
			t.Errorf("%v left: %q, want %q", left, got, want)
		}
	}
}

// Settings from before max_held was there hold one machine at a time.
func TestMaxHeldOfOlderSettings(t *testing.T) {
	e := newLiveFixture(t).e
	if _, err := e.st.DB.Exec(`UPDATE settings SET value_json = json_remove(value_json, '$.max_held') WHERE key = ?`, store.SettingScaler); err != nil {
		t.Fatal(err)
	}
	if set, err := e.st.ScalerSettings(t.Context()); err != nil || set.MaxHeld != 1 {
		t.Errorf("max_held %d, %v", set.MaxHeld, err)
	}
}

// A hold that nobody carries out is said, from two minutes after it was asked for
// until a read shows the labels off or can't say.
func TestHoldNotSet(t *testing.T) {
	h := newHeldFixture(t)
	h.asks()
	asked := h.e.now()
	h.turn()
	h.wantAlerts()
	h.turn()
	h.turn()
	h.wantAlerts("hold_not_set 1")
	if got := h.warnings()[0]; got.Since == nil || got.Since.Sub(asked).Abs() > time.Minute || !strings.Contains(got.Text, " minutes after the hold was asked for GitHub still doesn't show stop-hold as the only label") {
		t.Errorf("%+v", got)
	}

	h.q.edit(func() { h.q.fail = func(string) bool { return true } }) // the runners are read, and still show them
	h.turn()
	h.wantAlerts("hold_not_set 1")
	h.q.edit(func() { h.q.fail = nil })
	h.relabels(stopHeld)
	h.turn()
	h.wantAlerts()

	// After a restart the two minutes begin again.
	h.relabels(customS)
	h.e.srv = h.restart()
	h.e.srv.renewAppToken(t.Context())
	id, _, _ := h.hold()
	for i, want := range []bool{false, false, true} {
		if h.turn(); h.e.srv.holdNotSet(id) != want {
			t.Errorf("%d minutes after the restart: %v", i+1, !want)
		}
	}
}

// The watch of one hold: only a read of the labels counts, not the time alone.
func TestHoldNotSetGoesByReads(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	read := func(w *holdWatch, after time.Duration, why string) {
		at := start.Add(after)
		w.saw(&holdRead{began: at, ended: at}, holdVerdict{on: holdWhy{why, ""}, labels: why == holdLabelsOn || why == holdNoLabel})
	}
	w := &holdWatch{began: start, why: holdWhy{holdLabelsOn, ""}}
	for _, c := range []struct {
		after time.Duration
		why   string
		want  bool
	}{
		{holdSetLate - time.Second, holdLabelsOn, false},
		{holdSetLate, holdLabelsOn, true},
		{holdSetLate, holdNoLabel, true},
		{3 * time.Minute, holdReadFailed, false},
		{4 * time.Minute, scaler.LabelsUnknown, false},
		{5 * time.Minute, holdLabelsOn, true},
		{6 * time.Minute, "", false},
	} {
		if read(w, c.after, c.why); w.notSet() != c.want {
			t.Errorf("after %v, %q: %v", c.after, c.why, !c.want)
		}
	}
	if new(holdWatch).notSet() {
		t.Error("without a read")
	}
}

// Azure's own shutdown must not fall into a hold, so none is asked for in the last
// hour before it, nor while nobody can say when it is.
func TestNoHoldBeforeShutdown(t *testing.T) {
	for name, c := range map[string]struct {
		lead int
		at   func(h *heldFixture) // a minute before the decision
		want string               // "" when a hold is asked for
	}{
		"59 minutes left":                                    {3600, func(h *heldFixture) { h.renew(60) }, guardShort},
		"and a longer lead for starts":                       {7200, func(h *heldFixture) { h.renew(64) }, ""},
		"and a shorter lead for starts":                      {2700, func(h *heldFixture) { h.renew(60) }, guardShort},
		"less than an hour by the time that it is asked for": {3600, func(h *heldFixture) { h.renew(62) }, guardShort},
		"63 minutes left":                                    {3600, func(h *heldFixture) { h.renew(64) }, ""},
		"it can't be read": {3600, func(h *heldFixture) {
			h.az.set(func() { h.az.fail["schedule"] = &azureError{Code: azureForbidden, Definite: true} })
		}, guardUnreadable + " " + azureForbidden},
		"not a daily one in UTC": {3600, func(h *heldFixture) { h.renew(300); h.schedule(0, func(s *azureSchedule) { s.Clock = "" }) }, guardWrong},
		"none":                   {3600, func(h *heldFixture) { h.renew(300); h.schedule(0, func(s *azureSchedule) { s.Enabled = false }) }, ""},
		"not looked at":          {0, func(h *heldFixture) { h.renew(5) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.GuardLeadS = c.lead })
			for range 4 {
				c.at(h)
				h.turn()
			}
			if got := h.open(); (len(got) == 0) != (c.want != "") {
				t.Fatalf("held: %q", got)
			}
			if got := h.refusal(0, "stop"); c.want != "" && got != c.want {
				t.Errorf("refused for %q, want %q", got, c.want)
			}
		})
	}
}

// A machine is not started before its hold is closed, also when its labels look
// as before already: GitHub may still show an older state. Then it is.
func TestStartNeedsAClosedHold(t *testing.T) {
	h := newHeldFixture(t)
	h.lets(false)
	h.off(0)
	h.relabels(customS)
	id := h.job("queued", "", time.Hour)
	h.exec(`UPDATE jobs SET labels_json = '["linux","size-s"]' WHERE id = ?`, id)
	h.hub(func() { h.runner[1].Busy, h.agent[1] = true, true })
	h.minute()
	if in, _ := h.input(); in.Machines[0].Power != scaler.Off || !in.Machines[0].HoldOpen {
		t.Fatalf("%+v", in.Machines[0])
	}
	if got := h.refusal(0, "start"); got != scaler.HoldOpen {
		t.Errorf("refused for %q", got)
	}
	h.wantSent()
	h.exec(`UPDATE scaler_holds SET phase = 'closed', closed_at = ?`, h.e.now().Unix())
	for range 3 {
		h.minute()
	}
	h.wantSent("start 1")
	if _, phase, _ := h.hold(); phase != store.HoldClosed {
		t.Errorf("the hold is %s", phase)
	}
}

// A hold that is asked for while the list is read is not dated after the answer:
// the keeper would refuse it. One from before the clock was set back stays so.
func TestHoldsAreNotAheadOfTheirAnswer(t *testing.T) {
	l := newLiveFixture(t)
	start, calls := l.e.now(), 0
	ask := func(i int, at time.Time) {
		if _, err := l.e.st.AskHold(t.Context(), l.id[i], l.roster(i), at, nil); err != nil {
			t.Fatal(err)
		}
	}
	l.e.srv.Now = func() time.Time {
		if calls++; calls == 1 {
			defer ask(0, start.Add(time.Second))
			return start
		}
		return start.Add(2 * time.Second)
	}
	list := func() *mcp.ScalerHolds {
		t.Helper()
		out, _, err := l.e.srv.mcpHoldsTool().Call(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return out.(*mcp.ScalerHolds)
	}
	if got := list(); len(got.Holds) != 1 || got.AsOf != mcp.Time(start.Add(2*time.Second)) {
		t.Errorf("as of %v: %+v", got.AsOf, got.Holds)
	}
	ask(1, start.Add(time.Hour))
	if got := list(); len(got.Holds) != 2 || got.AsOf != mcp.Time(start.Add(2*time.Second)) || got.Holds[1].Since != mcp.Time(start.Add(time.Hour)) {
		t.Errorf("with the clock set back, as of %v: %+v", got.AsOf, got.Holds)
	}
}
