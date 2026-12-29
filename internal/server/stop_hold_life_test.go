//go:build !windows

package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The wait is kept in memory only. After a restart the machine is held as before,
// with the labels from before, and the 300 s begin again.
func TestHoldAfterRestart(t *testing.T) {
	h := newHeldFixture(t)
	before := h.held()
	for range 4 {
		h.turn()
	}
	h.e.srv = h.restart()
	h.e.srv.renewAppToken(t.Context())
	h.turn()
	id, _, _ := h.hold()
	why, off := h.waits()
	if again := h.e.srv.scaler.holds.watch[id].again; off.Sub(before) < 4*time.Minute || again != (holdWhy{holdRestarted, ""}) {
		t.Fatalf("off since %v, before the restart since %v; it waits for %+v, again for %+v", off, before, why, again)
	}
	if after := h.stops(8).Sub(off); after < scaler.StopHoldWait {
		t.Errorf("sent %v after the first read since the restart", after)
	}
}

// After 15 minutes the machine is let go, and what it waited for last is said. The
// runners' owner lets it go by itself then.
func TestHoldGivesUp(t *testing.T) {
	for name, c := range map[string]struct {
		off  bool // its labels
		last string
	}{
		"its labels stay on":   {false, holdLabelsOn}, // and yet it is not closed at once: stop-hold can still come
		"GitHub can't be read": {true, holdReadFailed},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.asks()
			asked := h.e.now()
			if c.off {
				h.relabels(stopHeld)
				h.q.edit(func() { h.q.fail = func(string) bool { return true } })
			}
			for h.e.now().Sub(asked)+time.Minute+time.Second < store.HoldSendFor {
				h.turn()
				h.wantHold(store.HoldWanted, holdWhy{})
			}
			if got := h.alerts(); slices.Contains(got, "labels_not_back 1") {
				t.Errorf("before it was let go: %q", got)
			}
			h.turn()
			h.wantHold(store.HoldRelease, holdWhy{holdTooLong, c.last})
			h.wantSent()
		})
	}
}

// What endHold notes in the copy of its caller, who goes on with it, is what it
// stored.
func TestHoldEndIsNoted(t *testing.T) {
	h := newHeldFixture(t)
	h.asks()
	stored := func() store.ScalerHold {
		holds, err := h.e.st.ScalerHolds(t.Context())
		if err != nil || len(holds) != 1 {
			t.Fatal(holds, err)
		}
		return holds[0]
	}
	noted := stored()
	h.e.advance(time.Minute)
	if err := h.e.srv.endHold(t.Context(), &noted, holdWhy{holdTooLong, holdLabelsOn}); err != nil {
		t.Fatal(err)
	}
	if got := stored(); noted.Phase != got.Phase || !noted.PhaseAt.Equal(got.PhaseAt) || noted.Reason != got.Reason {
		t.Errorf("noted %+v, stored %+v", noted, got)
	}
}

// ends is a machine whose hold ended half a minute after the last read, with its
// labels on all the time.
func (h *heldFixture) ends() {
	h.t.Helper()
	h.asks()
	h.e.advance(holdEvery / 2)
	h.live(false, false)
	h.follow()
	h.wantHold(store.HoldRelease, holdWhy{holdSwitchedOff, ""})
}

// A hold is closed by a read that begins at least two minutes after it ended. When
// that read ends does not count, and neither does a restart in between. When the
// clock was set back to before the end, the hold must not wait until it catches up:
// the keeper takes no answer with a phase that is yet to begin.
func TestHoldClosesTwoMinutesAfterItsEnd(t *testing.T) {
	for after, phase := range map[time.Duration]string{
		2*time.Minute - time.Second: store.HoldRelease,
		2 * time.Minute:             store.HoldClosed,
		-time.Minute:                store.HoldClosed,
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, restarted %v", after, restarted), func(t *testing.T) {
				h := newHeldFixture(t)
				h.ends()
				h.e.advance(after)
				if restarted {
					h.e.srv = h.restart()
					h.e.srv.renewAppToken(t.Context())
				}
				h.hub(func() { h.gh.during = func() { h.e.advance(time.Second) } })
				h.follow()
				h.wantHold(phase, holdWhy{holdSwitchedOff, ""})
			})
		}
	}
}

// The program that changes the labels may act on an answer from before the end, so
// stop-hold can come when the machine is not held any more. The hold is still open
// then: the labels go back, and somebody is told when they don't.
func TestHoldOutlastsALateLabel(t *testing.T) {
	h := newHeldFixture(t)
	h.ends()
	h.e.advance(holdEvery / 2)
	h.follow() // no label is missing
	h.wantHold(store.HoldRelease, holdWhy{holdSwitchedOff, ""})
	h.relabels(stopHeld)
	for range 10 {
		h.turn()
		h.wantHold(store.HoldRelease, holdWhy{holdSwitchedOff, ""})
	}
	h.wantAlerts("labels_not_back 1")
	h.keeper()
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdSwitchedOff, ""})
	h.wantAlerts()
}

// A wait that has to begin again right before its end still fits in.
func TestHoldFitsASecondWait(t *testing.T) {
	h := newHeldFixture(t)
	for off := h.held(); h.e.now().Sub(off) < scaler.StopHoldWait-time.Minute; {
		h.turn()
	}
	h.relabels(customS)
	h.turn()
	h.relabels(stopHeld)
	h.turn()
	_, off := h.waits()
	if after := h.stops(8).Sub(off); after < scaler.StopHoldWait {
		t.Errorf("sent %v after the labels were off again", after)
	}
}

// keeper is the program of the runners' owner: it takes the job labels off as
// asked, and puts them back.
func (h *heldFixture) keeper() {
	h.t.Helper()
	holds, err := h.e.st.ScalerHolds(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	h.hub(func() {
		for _, x := range holds {
			switch i := slices.Index(h.id, x.MachineID); x.Phase {
			case store.HoldWanted:
				h.labels[i] = stopHeld
			case store.HoldRelease:
				h.labels[i] = x.Roster[0].Labels
			}
		}
	})
}

// A job that fits comes in every wait. Each time the machine is let go, gets its
// labels back and is left alone for 15 minutes: so it is away four times in an
// hour at most, two minutes each. No other machine is started in its place, and
// none for a minimum that a held machine is part of.
func TestHoldsDoNotLoop(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	h.off(1)                                                    // could be started
	h.hub(func() { h.runner[2].Busy, h.agent[2] = true, true }) // on, and at work with something else
	h.set(func(s *api.ScalerSettings) {
		h.liveSet(s)
		s.MinOn = []api.ScalerMinOn{{Labels: customS, On: 1}}
	})
	away, job := 0, int64(0)
	for range 60 {
		h.renewTestToken()
		h.turn()
		if h.keeper(); slices.Equal(h.labels[0], stopHeld) {
			if away++; job == 0 {
				job = 50 + h.jobs
				h.q.add("acme/web", job, h.e.now(), "queued", customS, "queued")
				h.stored("queued", "", 0)
			}
		} else if job != 0 { // machine 1 took it at once, and it was short
			h.q.edit(func() { h.q.runs["acme/web"] = nil })
			h.exec(`UPDATE jobs SET status = 'completed', conclusion = 'success', runner_id = 101, completed_at = ? WHERE status = 'queued'`, h.e.now().Unix())
			job = 0
		}
	}
	h.wantSent()
	var holds, ended int
	if err := h.e.st.DB.QueryRow(`SELECT COUNT(*), SUM(reason LIKE '%job_waits%') FROM scaler_holds`).Scan(&holds, &ended); err != nil {
		t.Fatal(err)
	}
	if holds < 2 || holds > 4 || ended != holds || away > 2*holds {
		t.Errorf("%d holds in an hour, %d ended by a job, without labels in %d of 60 minutes", holds, ended, away)
	}
	if in, _ := h.input(); in.Machines[0].Leaving || !in.Machines[0].Slots[0].Free || len(in.Machines[0].Covers) == 0 {
		t.Errorf("afterwards: %+v", in.Machines[0])
	}
}

// What a decision could not know it does not take back: only one that read all it
// needs lets a machine go that is not due any more.
func TestHoldOutlastsHalfADecision(t *testing.T) {
	for name, c := range map[string]struct{ spoil, mend func(h *heldFixture) }{
		"the queue is not read": {
			func(h *heldFixture) {
				at := h.e.now()
				h.queueState(api.QueueRead{ReadAt: &at, PauseReason: "budget"})
			}, func(h *heldFixture) { h.queueRead(h.e.now()) }},
		"the owner's rules can't be read": {
			func(h *heldFixture) {
				h.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES ('scaler_handsoff', '{}', 0)`)
			}, func(h *heldFixture) { h.exec(`DELETE FROM settings WHERE key = 'scaler_handsoff'`) }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.held()
			h.quiet(time.Minute + time.Second)
			h.sync()
			c.spoil(h)
			h.decideNow()
			if got := h.refusal(0, "stop"); got == "" || got == refusedNoHold {
				t.Fatalf("the stop is refused for %q", got)
			}
			h.wantHold(store.HoldWanted, holdWhy{})
			c.mend(h)
			h.stops(8)
		})
	}
}

// A stop that Azure refuses is over, and one that did not go out after all never
// began: then the hold goes on. One of which nobody knows what became stays sent.
func TestHoldOfAStop(t *testing.T) {
	h := newHeldFixture(t)
	h.az.fail["deallocate"] = &azureError{Code: azureForbidden, Definite: true}
	h.held()
	h.stops(8)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdStopped, ""})

	h = newHeldFixture(t)
	h.due()
	late := true
	h.e.srv.scaler.written = func() {
		if late {
			late = false
			h.e.advance(scalerSendAge + time.Second)
		}
	}
	h.minute()
	h.wantSent()
	if state, _ := h.request(); state != store.StopNeverSent {
		t.Fatalf("the request is %s", state)
	}
	h.wantHold(store.HoldWanted, holdWhy{})
	h.follow()
	h.wantHold(store.HoldWanted, holdWhy{})
	h.stops(2)

	h = newHeldFixture(t)
	h.az.quiet = true
	h.held()
	h.stops(8)
	for range 20 {
		h.turn()
		holds, err := h.e.st.ScalerHolds(t.Context())
		if err != nil || len(holds) != 1 || holds[0].Phase != store.HoldSent {
			t.Fatalf("while Azure does not say: %+v, %v", holds, err)
		}
	}
}

// In the transaction that writes any stop, what is stored of the machine counts
// once more: its runners by its agent, the jobs, and its hold.
func TestStopRechecksInItsTransaction(t *testing.T) {
	for name, c := range map[string]struct {
		change func(h *heldFixture)
		want   string
	}{
		"its agent shows a job": {func(h *heldFixture) { h.exec(`UPDATE runners SET busy = 1 WHERE machine_id = ?`, h.id[0]) }, scaler.WorkWaits},
		"or no listener":        {func(h *heldFixture) { h.exec(`UPDATE runners SET listener = 0 WHERE machine_id = ?`, h.id[0]) }, scaler.WorkWaits},
		"or not since when":     {func(h *heldFixture) { h.exec(`UPDATE runners SET quiet_since = NULL WHERE machine_id = ?`, h.id[0]) }, scaler.WorkWaits},
		"one runner more": {func(h *heldFixture) {
			h.exec(`UPDATE runners SET machine_id = ? WHERE machine_id = ?`, h.id[0], h.id[1])
		}, scaler.WorkWaits},
		"a job that fits": {func(h *heldFixture) { h.stored("queued", "", 0) }, scaler.WorkWaits},
		"the hold is let go": {func(h *heldFixture) {
			id, _, _ := h.hold()
			h.letGo(id, h.e.now())
		}, refusedNoHold},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.due()
			h.e.srv.scaler.checking = func(inside bool) {
				if inside {
					c.change(h)
				}
			}
			h.minute()
			h.wantSent()
			if got := h.e.srv.scaler.refused[refusedKey{h.id[0], true}].why.Reason; got != c.want {
				t.Errorf("refused for %q, want %q", got, c.want)
			}
		})
	}
}

// lets is a machine with one runner or two that was held and is let go.
func (h *heldFixture) lets(two bool) {
	h.t.Helper()
	if two {
		h.second = &store.RunnerState{OS: "Linux", Online: true}
		h.quiet(9 * time.Minute)
		h.sync()
	}
	h.held()
	h.stored("queued", "", 0)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"})
	h.exec(`DELETE FROM jobs`)
}

// The labels are back when each one from before is there again, and stop-hold is
// not. Others may have come.
func TestHoldLabelsAreBack(t *testing.T) {
	before := []string{"linux", "Size-S"}
	for _, c := range []struct {
		now  []string
		want bool
	}{
		{[]string{"linux", "Size-S"}, true},
		{[]string{"size-s", "LINUX", "new"}, true},
		{[]string{"linux"}, false},
		{[]string{}, false},
		{nil, false},
		{[]string{"stop-hold"}, false},
		{[]string{"linux", "Size-S", "Stop-Hold"}, false},
	} {
		if got := hasBack(c.now, before); got != c.want {
			t.Errorf("%q: %v", c.now, got)
		}
	}
}

// A runner that GitHub no longer has can't get its labels back. After two whole
// reads in a row without it that is certain: a single one can miss a runner. The
// hold is closed without it, and the machine counts only with the runners that
// GitHub lists with labels for jobs.
func TestHoldClosesWithoutGoneRunners(t *testing.T) {
	gone := func(h *heldFixture, is bool) { h.hub(func() { h.gh.gone[101] = is }) }
	capacity := func(h *heldFixture) (runs int) {
		h.t.Helper()
		in, _ := h.input()
		if in.Machines[0].Leaving {
			h.t.Error("it is still held")
		}
		for _, s := range in.Machines[0].Slots {
			if s.Free && !s.Gone && len(s.Serves) > 0 {
				runs++
			}
		}
		return runs
	}

	h := newHeldFixture(t)
	h.lets(false)
	logs := h.e.captureLogs()
	h.lose(0)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"}) // one read
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdJobWaits, "acme/web"})
	if _, _, why := h.hold(); !slices.Equal(why.Gone, []string{"build-1-a"}) {
		t.Errorf("gone: %q", why.Gone)
	}
	if s := logs.String(); !strings.Contains(s, "no longer registered") || !strings.Contains(s, "build-1-a") {
		t.Errorf("the log says\n%s", s)
	}
	h.says(0, &api.ScalerHold{Phase: "closed", Why: holdJobWaits, Detail: "acme/web", Gone: []string{"build-1-a"}, Until: new(time.Time)})
	h.job("queued", "", 30*time.Second)
	if h.sync(); capacity(h) != 0 {
		t.Error("a machine without any runner is capacity")
	}
	h.hub(func() { h.names[0], h.labels[0] = "build-1-a", stopHeld }) // registered again, and held by somebody
	if h.sync(); capacity(h) != 0 {
		t.Error("a new runner that shows only stop-hold is capacity")
	}

	// Listed again in between, it begins from the start.
	h = newHeldFixture(t)
	h.lets(false)
	for _, is := range []bool{true, false, true} {
		gone(h, is)
		h.turn()
		h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"})
	}
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdJobWaits, "acme/web"})

	// So it does when the clock was set back.
	h = newHeldFixture(t)
	h.lets(false)
	h.turn()
	h.turn()
	gone(h, true)
	h.turn()
	h.e.advance(-time.Minute)
	h.follow()
	h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"})
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdJobWaits, "acme/web"})

	// Nor is it closed before the two minutes after its end are over.
	h = newHeldFixture(t)
	h.asks()
	gone(h, true)
	h.live(false, false)
	for _, phase := range []string{store.HoldRelease, store.HoldRelease, store.HoldClosed} { // the first read right at its end
		h.e.advance(holdEvery)
		h.follow()
		h.wantHold(phase, holdWhy{holdSwitchedOff, ""})
	}

	// A read that failed is none.
	h = newHeldFixture(t)
	h.lets(false)
	gone(h, true)
	h.turn()
	h.hub(func() { h.gh.down = true })
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"})

	// The other runner has to have its labels.
	h = newHeldFixture(t)
	h.lets(true)
	gone(h, true)
	for range 3 {
		h.turn()
		h.wantHold(store.HoldRelease, holdWhy{holdJobWaits, "acme/web"})
	}
	h.relabels(sizeS)
	h.turn()
	h.wantHold(store.HoldClosed, holdWhy{holdJobWaits, "acme/web"})
	h.lose(0)
	h.job("queued", "", 30*time.Second)
	if h.sync(); capacity(h) != 1 {
		t.Errorf("%d runners count, want the one that is left", capacity(h))
	}
}
