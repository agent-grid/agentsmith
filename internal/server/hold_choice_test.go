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
	if got := h.warnings()[0]; got.Since == nil || got.Since.Sub(asked).Abs() > time.Minute || !strings.Contains(got.Text, " minutes after the hold was asked for GitHub still shows other labels than stop-hold") {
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
		w.saw(&holdRead{began: at, ended: at}, holdVerdict{on: holdWhy{why, ""}})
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
		"59 minutes left": {3600, func(h *heldFixture) { h.renew(60) }, guardShort},
		"62 minutes left": {3600, func(h *heldFixture) { h.renew(63) }, ""},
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
	if in, _ := h.input(); in.Machines[0].Power != scaler.Off || in.Machines[0].CantStart != refusedHoldOpen {
		t.Fatalf("its power is %v, it can't start for %q", in.Machines[0].Power, in.Machines[0].CantStart)
	}
	if got := h.refusal(0, "start"); got != refusedHoldOpen {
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
		if _, err := l.e.st.AskHold(t.Context(), l.id[i], l.roster(i), at); err != nil {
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
