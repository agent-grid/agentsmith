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

// wanted is a complete decision that wants to stop these machines, in this order.
func (h *heldFixture) wanted(machines ...string) {
	h.t.Helper()
	var d scaler.Decision
	for _, id := range machines {
		d.Actions = append(d.Actions, scaler.Action{Stop: true, Machine: id})
	}
	if err := h.e.srv.dropHolds(h.t.Context(), d); err != nil {
		h.t.Error(err)
	}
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
			h.wanted(h.id[:3]...)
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

// Several machines that can't be held don't take turns among themselves for ever:
// each costs one read, not two.
func TestHoldTurns(t *testing.T) {
	const due = 12
	h := newHeldFixtureN(t, due+1)
	h.set(func(s *api.ScalerSettings) {
		h.liveSet(s)
		s.MinOn = []api.ScalerMinOn{{Labels: customS, On: due - 1}}
	})
	good := slices.Min(h.id[:due]) // the last in order
	h.hub(func() {
		for i, id := range h.id[:due] {
			h.gh.own[int64(101+i)] = id != good
		}
	})
	for n := range due + 4 { // the first are idle too short for some minutes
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
			h.wanted(h.id[1])
		}, false},
		"a newer decision wants it too": {left(9 * time.Hour), func(h *heldFixture) {
			h.wanted(h.id[0])
		}, true},
		"a newer try found something against it": {left(9 * time.Hour), func(h *heldFixture) {
			h.e.srv.setRefused(api.ScalerAction{MachineID: h.id[0], Action: "stop"}, scaler.Refusal{Reason: guardShort})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.wanted(h.id[0])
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

// A stop that a newer decision doesn't want any more is not asked for by the checks
// of the older one, which end later.
func TestHoldOfAnOlderDecision(t *testing.T) {
	for name, keep := range map[string]bool{"it is still wanted": false, "one has to stay on": true} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			decided := false
			h.az.set(func() {
				h.az.during = func(string) {
					c := &h.e.srv.scaler.holds
					c.mu.Lock()
					due := c.isDue(h.id[0])
					c.mu.Unlock()
					if decided || !due {
						return
					}
					decided = true
					if keep {
						h.set(func(s *api.ScalerSettings) {
							h.liveSet(s)
							s.MinOn = []api.ScalerMinOn{{Labels: customS, On: 2}}
						})
					}
					h.e.advance(time.Second)
					h.e.srv.decideNow(h.t.Context())
				}
			})
			for range 4 {
				if h.minute(); decided {
					break
				}
			}
			if !decided {
				t.Fatal("the VM was not read")
			}
			h.follow()
			if got := h.open(); (len(got) == 0) != keep {
				t.Errorf("held: %q", got)
			}
		})
	}
}

// Whenever the stop is dropped or refused while the hold is written, none is left.
func TestHoldDroppedWhileItIsWritten(t *testing.T) {
	for name, drop := range map[string]func(h *heldFixture){
		"a decision": func(h *heldFixture) { h.e.srv.stopsDue(scaler.Decision{}, true) },
		"a refusal": func(h *heldFixture) {
			h.e.srv.setRefused(api.ScalerAction{MachineID: h.id[0], Action: "stop"}, scaler.Refusal{Reason: guardShort})
		},
	} {
		t.Run(name, func(t *testing.T) { dropWhileWritten(t, drop) })
	}
}

func dropWhileWritten(t *testing.T, drop func(h *heldFixture)) {
	h := newHeldFixture(t)
	now, c := h.e.srv.Now, &h.e.srv.scaler.holds
	for at := 0; ; at++ {
		if at > 200 {
			t.Fatal("it never ends")
		}
		h.exec(`DELETE FROM scaler_holds`)
		h.e.srv.Now = now
		h.wanted(h.id[0])
		h.e.srv.wantHold(h.id[0], holdWanted{vm: testVM(0)})
		c.began = time.Time{}
		clear(c.refused)
		n, dropped := 0, false
		h.e.srv.Now = func() time.Time {
			// Some hold the lock: then it is the next one's turn.
			if n++; n > at && !dropped && c.mu.TryLock() {
				c.mu.Unlock()
				dropped = true
				drop(h)
			}
			return now()
		}
		h.follow()
		h.e.srv.Now = now
		holds, err := h.e.st.ScalerHolds(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if !dropped {
			if len(holds) != 1 || at < 3 {
				t.Errorf("nothing was dropped after %d looks at the clock: %+v", at, holds)
			}
			return
		}
		if len(holds) > 0 && holds[0].Phase != store.HoldRelease {
			t.Errorf("dropped at look %d: %+v", at, holds)
		}
	}
}

// The last free place goes to the first in the order of the decision that can be held.
func TestHoldPlace(t *testing.T) {
	for name, c := range map[string]struct {
		tried []int // failed lately, the longest ago first
		own   int   // can't be held, 0 for none
		want  int
	}{
		"the dearest":              {nil, 0, 2},
		"it failed":                {[]int{2}, 0, 3},
		"all failed":               {[]int{1, 3, 2}, 0, 1},
		"the first can't be held":  {nil, 2, 3},
		"and the next failed once": {[]int{3}, 2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixtureN(t, 4)
			h.prices(1, 9, 5, 1)
			h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.MaxHeld = 1 })
			h.hub(func() { h.gh.own[int64(100+c.own)] = c.own != 0 })
			for i, n := range c.tried {
				h.e.srv.scaler.holds.tried[h.id[n-1]] = holdTried{at: h.e.now().Add(time.Duration(i-10) * time.Minute), slow: true, times: 1}
			}
			for range 4 {
				if h.minute(); len(h.e.srv.scaler.holds.want) == 3 {
					break
				}
			}
			if n := len(h.e.srv.scaler.holds.want); n != 3 {
				t.Fatalf("%d are asked for", n)
			}
			h.follow()
			for range 5 {
				if len(h.open()) == 0 {
					h.turn()
				}
			}
			if got := h.open(); !slices.Equal(got, []string{h.id[c.want-1]}) {
				t.Errorf("held: %q, want %q of %q", got, h.id[c.want-1], h.id)
			}
		})
	}
}

// Sixteen machines whose holds nobody carries out take over four hours to fail one
// after the other. The seventeenth gets its turn all the same.
func TestHoldTurnsOfSlowFailures(t *testing.T) {
	s := newLiveFixture(t).e.srv
	at := s.Now()
	s.Now = func() time.Time { return at }
	in := scaler.Input{Settings: scaler.Settings{Stops: true, Idle: time.Minute, MinOn: map[string]int{"linux": 16}}}
	for i := range 17 {
		usd := float64(20 - i)
		in.Machines = append(in.Machines, scaler.Machine{ID: buildN(i), Listed: true, Power: scaler.On, Busy: scaler.Idle, IdleFrom: at.Add(-time.Hour), USDPerHour: &usd,
			Slots: []scaler.Slot{{Serves: map[string]bool{"linux": true}, Online: true}}})
	}
	for n := range 17 {
		_, tried := s.holdTurns()
		for i := range in.Machines {
			in.Machines[i].Tried = s.triedFor(in.Machines[i], tried[in.Machines[i].ID])
		}
		in.Now = at
		d := scaler.Decide(in)
		if len(d.Actions) != 1 || d.Actions[0].Machine != buildN(n) {
			t.Fatalf("turn %d: %+v, refused %+v", n+1, d.Actions, d.Refusals)
		}
		at = at.Add(17 * time.Minute)
		s.stopTried(d.Actions[0].Machine, holdWhy{holdTooLong, holdLabelsOn}, true)
	}
}

// Only what is about the machine itself counts as a failed stop of it. A hold that
// ended counts at once, unless work came; a refusal counts from the second in a row.
func TestStopTried(t *testing.T) {
	s := newLiveFixture(t).e.srv
	at := s.Now()
	s.Now = func() time.Time { return at }
	m := scaler.Machine{ID: "m", Busy: scaler.Idle, IdleFrom: at.Add(-time.Hour)}
	for why, want := range map[holdWhy]struct{ ended, refused bool }{
		{holdTooLong, holdLabelsOn}:           {true, true},
		{holdRunnerNew, "build-1-a"}:          {true, true},
		{refusedAzure, "conflict"}:            {true, true},
		{guardShort, ""}:                      {true, true},
		{holdNotWanted, scaler.OffersUnknown}: {true, true},
		{refusedAzure, azureForbidden}:        {true, true},
		{refusedAzure, azureUnavailable}:      {},
		{refusedAzure, azureRateLimited}:      {},
		{refusedAzure, azureCredential}:       {},
		{refusedAzure, ""}:                    {},
		{guardUnreadable, azureUnavailable}:   {},
		{guardUnreadable, azureForbidden}:     {true, true},
		{holdJobWaits, "acme/web"}:            {false, true},
		{holdRunnerBusy, "acme/web"}:          {false, true},
		{holdJobEnded, "acme/web"}:            {false, true},
		{holdNotWanted, scaler.LastOn}:        {},
		{holdNotWanted, ""}:                   {},
		{scaler.LastOn, scaler.MaxUSD}:        {},
		{refusedLogin, ""}:                    {},
		{holdClockBack, ""}:                   {},
		{holdSwitchedOff, ""}:                 {},
		{holdQueueSlow, ""}:                   {},
		{holdEnough, ""}:                      {},
		{holdStopped, ""}:                     {},
	} {
		counts := func() bool { return !s.triedFor(m, s.scaler.holds.tried["m"]).IsZero() }
		clear(s.scaler.holds.tried)
		if s.stopTried("m", why, true); counts() != want.ended {
			t.Errorf("a hold ended for %+v: %v", why, !want.ended)
		}
		clear(s.scaler.holds.tried)
		if s.stopTried("m", why, false); counts() {
			t.Errorf("one refusal for %+v counts", why)
		}
		if s.stopTried("m", why, false); counts() != want.refused {
			t.Errorf("two refusals for %+v: %v", why, !want.refused)
		}
	}
}

// What stays until somebody changes it counts at once, like a slow failure.
func TestStopTriedForLasting(t *testing.T) {
	s := newLiveFixture(t).e.srv
	for _, why := range []string{holdRepoRunner, holdOwnLabels, holdGroupOpen, holdNotWatched, holdTooBig, scaler.NoJobLabels, scaler.HeldAlready} {
		clear(s.scaler.holds.tried)
		s.cantHold("m", holdWhy{why, "build-1-a"}, false)
		if got := s.scaler.holds.tried["m"]; !got.slow || s.triedFor(scaler.Machine{ID: "m"}, got).IsZero() {
			t.Errorf("%s: %+v", why, got)
		}
	}
}

// A machine with a runner of a repository is refused before anybody asks GitHub.
func TestRepoRunnerNeedsNoRead(t *testing.T) {
	h := newHeldFixture(t)
	h.repoRunners = true
	h.minute()
	h.wanted(h.id[0])
	h.e.srv.wantHold(h.id[0], holdWanted{vm: testVM(0)})
	before := h.asked()
	h.follow()
	if got := h.e.srv.scaler.holds.refused[h.id[0]].why; got.Why != holdRepoRunner || got.Detail == "" || h.asked() != before {
		t.Errorf("refused for %+v after %d requests", got, h.asked()-before)
	}
}

// A hold that came to nothing because GitHub could not be read, or for something
// with the server, counts from the second in a row. One whose labels stay on counts
// at once.
func TestHoldHeldUpElsewhere(t *testing.T) {
	for name, c := range map[string]struct {
		off  bool    // the labels, but the jobs can't be read
		want [2]bool // counts after the first, after the second
	}{
		"GitHub can't be read": {true, [2]bool{false, true}},
		"the labels stay on":   {false, [2]bool{true, true}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			for i, want := range c.want {
				for range 25 { // the pause after a hold too
					h.e.srv.renewAppToken(t.Context())
					if h.turn(); len(h.open()) > 0 {
						break
					}
				}
				if len(h.open()) != 1 {
					t.Fatalf("no hold %d: %+v", i+1, h.e.srv.scaler.holds.refused)
				}
				if c.off {
					h.relabels(stopHeld)
				}
				h.q.edit(func() { h.q.fail = func(string) bool { return c.off } })
				for range 17 {
					h.e.srv.renewAppToken(t.Context())
					h.turn()
				}
				if _, phase, why := h.hold(); phase == store.HoldWanted || why.Why != holdTooLong {
					t.Fatalf("hold %d is %s, %+v", i+1, phase, why)
				}
				if got := h.e.srv.scaler.holds.tried[h.id[0]]; got.slow != want {
					t.Errorf("after hold %d: %+v, want it to count: %v", i+1, got, want)
				}
				h.q.edit(func() { h.q.fail = nil })
				h.relabels(customS)
			}
		})
	}
}

// A stop that is refused at its last check, after the whole wait, counts at once,
// unless Azure failed for all.
func TestRefusedAfterTheWait(t *testing.T) {
	for name, c := range map[string]struct {
		change func(l *liveFixture)
		want   bool
	}{
		"its tag is gone":     {func(l *liveFixture) { l.az.vm[testVM(0)] = azureVM{Power: vmRunning} }, true},
		"Azure can't be read": {func(l *liveFixture) { l.az.fail["read"] = &azureError{Code: azureUnavailable} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.held()
			h.az.set(func() { c.change(h.liveFixture) })
			for range 9 {
				h.turn()
			}
			if _, phase, why := h.hold(); phase == store.HoldWanted || why.Why == holdTooLong {
				t.Fatalf("the hold is %s, %+v", phase, why)
			}
			if got := h.e.srv.scaler.holds.tried[h.id[0]]; got.slow != c.want {
				t.Errorf("%+v, want it to count: %v", got, c.want)
			}
			h.wantSent()
		})
	}
}

// How long failed stops count for whose turn it is.
func TestTriedFor(t *testing.T) {
	s := newLiveFixture(t).e.srv
	at := s.Now()
	s.Now = func() time.Time { return at }
	idle := func(from time.Duration) scaler.Machine {
		return scaler.Machine{ID: "m", Busy: scaler.Idle, IdleFrom: at.Add(from)}
	}
	working := scaler.Machine{ID: "m", Busy: scaler.Working}
	for name, c := range map[string]struct {
		ago  time.Duration
		slow bool
		m    scaler.Machine
		want bool
	}{
		"idle since before":               {9 * time.Hour, true, idle(-10 * time.Hour), true},
		"it worked since, not long":       {turnsKept - time.Second, true, idle(-time.Hour), true},
		"it worked since":                 {turnsKept, true, idle(-time.Hour), false},
		"it works":                        {turnsKept, true, working, false},
		"nobody knows what it does":       {turnsKept, true, scaler.Machine{ID: "m", Busy: scaler.BusyNotKnown}, true},
		"the clock was set back":          {-time.Hour, true, idle(-10 * time.Hour), true},
		"noted since the decision":        {0, true, idle(-10 * time.Hour), true},
		"refused, not long":               {quickKept - time.Second, false, idle(-10 * time.Hour), true},
		"refused":                         {quickKept, false, idle(-10 * time.Hour), false},
		"refused, and it works":           {time.Minute, false, working, false},
		"refused, and it worked since":    {time.Minute, false, idle(-time.Second), false},
		"refused, the clock was set back": {-time.Hour, false, idle(-10 * time.Hour), true},
	} {
		s.scaler.holds.tried["m"] = holdTried{at: at.Add(-c.ago), times: 2, slow: c.slow}
		_, tried := s.holdTurns()
		got := s.triedFor(c.m, tried["m"])
		if _, kept := s.scaler.holds.tried["m"]; got.IsZero() == c.want || kept != c.want || got.After(at) {
			t.Errorf("%s: %v, kept %v", name, got, kept)
		}
	}
}

// A machine that found no place keeps its turn: a cheaper one doesn't get the next.
func TestHoldFullKeepsTheOrder(t *testing.T) {
	h := newHeldFixtureN(t, 4)
	h.prices(10, 8, 1, 1)
	h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.MaxHeld = 1 })
	turns := func(n int, until string) {
		t.Helper()
		for range n {
			h.renewTestToken()
			h.turn()
			if got := h.open(); slices.Equal(got, []string{until}) {
				return
			} else if slices.Contains(got, h.id[2]) {
				t.Fatalf("the cheapest is held: %q", got)
			}
		}
		t.Fatalf("held: %q, want %q", h.open(), until)
	}
	turns(6, h.id[0])
	for range 3 { // full
		h.renewTestToken()
		h.turn()
		if got := h.e.srv.scaler.holds.refused[h.id[1]].why; got != (holdWhy{holdEnough, ""}) {
			t.Fatalf("the second: %+v", got)
		}
	}
	h.exec(`UPDATE scaler_holds SET phase = 'closed', release_at = ?, closed_at = ?`, h.e.now().Unix(), h.e.now().Unix())
	turns(3, h.id[1])
}

// Which requests GitHub is read for.
func TestNextToHold(t *testing.T) {
	s := newLiveFixture(t).e.srv
	for name, c := range map[string]struct {
		alone  string // of a, b, c, d
		phase  string // of a hold that is open, "" for none
		places int
		next   string
		full   string // told that there is no place
	}{
		"places for all":             {"", "", 4, "abcd", ""},
		"for two":                    {"", store.HoldWanted, 2, "ab", "cd"},
		"for none":                   {"", store.HoldWanted, 0, "", "abcd"},
		"fewer than none":            {"", store.HoldWanted, -1, "", "abcd"},
		"the first alone":            {"a", "", 4, "a", ""},
		"two of them":                {"ab", "", 4, "a", ""},
		"after the ones before it":   {"c", "", 4, "ab", ""},
		"not while another waits":    {"a", store.HoldWanted, 4, "", ""},
		"one that is let go is over": {"a", store.HoldRelease, 4, "a", ""},
	} {
		clear(s.scaler.holds.refused)
		clear(s.scaler.holds.tried)
		var asks, held []heldMachine
		for _, id := range strings.Split("abcd", "") {
			asks = append(asks, heldMachine{ScalerHold: store.ScalerHold{MachineID: id}})
			s.scaler.holds.want[id] = holdWanted{at: s.Now()} // without any place it ends
			if strings.Contains(c.alone, id) {
				s.scaler.holds.tried[id] = holdTried{at: s.Now(), times: 1, alone: true}
			}
		}
		if c.phase != "" {
			held = append(held, heldMachine{ScalerHold: store.ScalerHold{ID: 1, MachineID: "x", Phase: c.phase}})
		}
		next, full := "", ""
		for _, m := range s.nextToHold(asks, held, c.places) {
			next += m.MachineID
		}
		for _, m := range asks {
			if _, ok := s.scaler.holds.refused[m.MachineID]; ok {
				full += m.MachineID
			}
			if _, ok := s.scaler.holds.want[m.MachineID]; ok != (c.places > 0) {
				t.Errorf("%s: %s is asked for: %v", name, m.MachineID, ok)
			}
		}
		if next != c.next || full != c.full {
			t.Errorf("%s: read for %q, no place for %q; want %q and %q", name, next, full, c.next, c.full)
		}
	}
}

// When one read is too small for two machines, each is held after a read of its own.
func TestHoldReadAlone(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	h.wanted(h.id[0], h.id[1])
	ask := func() {
		for i := range 2 {
			h.e.srv.wantHold(h.id[i], holdWanted{vm: testVM(i)})
		}
	}
	ask()
	h.q.edit(func() {
		h.q.fail = func(string) bool { return true }
	})
	c := &h.e.srv.scaler.holds
	h.follow()
	for i := range 2 {
		if got := c.tried[h.id[i]]; got.times != 1 || got.alone {
			t.Errorf("GitHub failed, the read was not cut: %+v", got)
		}
	}
	h.q.edit(func() { h.q.fail = nil })
	for i := range 120 { // more than can be spared then, and not too many for a quiet hour
		h.q.add(holdWeb, int64(1000+i), h.e.now().Add(-24*time.Hour), []string{"queued", "in_progress", "waiting"}[i%3], []string{"docs"}, "queued")
	}
	h.e.advance(refusedPause)
	h.wanted(h.id[0], h.id[1])
	ask()
	h.spent(183, -1, time.Hour)
	h.follow()
	for i := range 2 {
		if got := c.tried[h.id[i]]; got.times != 2 || !got.alone {
			t.Errorf("after a read that was cut: %+v, refused %+v", got, c.refused)
		}
	}
	h.q.edit(func() { h.q.runs[holdWeb] = nil })
	h.e.advance(refusedPause)
	h.wanted(h.id[0], h.id[1])
	ask()
	h.spent(0, -1, time.Hour)
	h.follow()
	if got := h.open(); !slices.Equal(got, h.id[:1]) || c.tried[h.id[0]].alone {
		t.Fatalf("held: %q, tried %+v", got, c.tried)
	}
	h.e.advance(holdEvery)
	ask()
	h.follow()
	if got := h.open(); !slices.Equal(got, h.id[:1]) {
		t.Fatalf("the second was read while the first waits: %q", got)
	}
	h.exec(`DELETE FROM scaler_holds`)
	h.e.advance(holdEvery)
	h.wanted(h.id[1])
	ask()
	h.follow()
	if got := h.open(); !slices.Equal(got, h.id[1:2]) {
		t.Fatalf("held: %q, refused %+v", got, c.refused)
	}
}

// No new hold comes from a read that was cut while another one waits: both would be
// read together from then on, and that wait begin again each time.
func TestNoNewHoldFromACutRead(t *testing.T) {
	for name, c := range map[string]struct{ cut, waits, held bool }{
		"whole":                       {false, true, true},
		"cut, and no other one waits": {true, false, true}, // it was whole for this one
		"cut":                         {true, true, false},
	} {
		h := newHeldFixture(t)
		s := h.e.srv
		h.wanted(h.id[0])
		s.wantHold(h.id[0], holdWanted{vm: testVM(0)})
		machines, settings, _, err := s.heldMachines(t.Context())
		if err != nil || len(machines) != 1 {
			t.Fatal(machines, err)
		}
		cred, ok, err := s.scalerCredential(t.Context())
		if !ok || err != nil {
			t.Fatal(err)
		}
		client, err := s.newBudgetClient(cred, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := s.readHolds(t.Context(), client, 2, machines, nil)
		r.cut, r.waits = c.cut, c.waits
		if err := s.askHold(t.Context(), machines[0], r, watchedRepos(settings)); err != nil {
			t.Fatal(err)
		}
		if got := s.scaler.holds.tried[h.id[0]]; (len(h.open()) == 1) != c.held || got.alone == c.held {
			t.Errorf("%s: held %q, %+v, refused %+v", name, h.open(), got, s.scaler.holds.refused)
		}
		// Another refusal doesn't make it forget that it has to be read alone.
		if s.cantHold(h.id[0], holdWhy{guardShort, ""}, false); s.scaler.holds.tried[h.id[0]].alone == c.held {
			t.Errorf("%s: alone %v after another refusal", name, c.held)
		}
	}
}

// What is refused is not asked for by a check that began before.
func TestHoldRefusedDuringTheCheck(t *testing.T) {
	stop := func(h *heldFixture) api.ScalerAction { return api.ScalerAction{MachineID: h.id[0], Action: "stop"} }
	for name, refuse := range map[string]func(h *heldFixture){
		"by the read":    func(h *heldFixture) { h.e.srv.cantHold(h.id[0], holdWhy{holdOwnLabels, "build-1-a"}, false) },
		"by another try": func(h *heldFixture) { h.e.srv.setRefused(stop(h), scaler.Refusal{Reason: guardShort}) },
	} {
		h := newHeldFixture(t)
		c := &h.e.srv.scaler.holds
		h.wanted(h.id[0])
		h.e.srv.wantHold(h.id[0], holdWanted{vm: testVM(0)})
		refuse(h)
		h.e.srv.wantHold(h.id[0], holdWanted{vm: testVM(0)})
		if len(c.want) != 0 {
			t.Errorf("%s: asked for by the older check", name)
		}
		h.wanted(h.id[0]) // the next decision
		h.e.srv.wantHold(h.id[0], holdWanted{vm: testVM(0)})
		if paused := name == "by the read"; (len(c.want) == 0) != paused {
			t.Errorf("%s: after the next decision %+v", name, c.want)
		}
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
	// One that ends between two reads is listed as the later one shows it.
	id := list().Holds[0].ID
	calls = -1
	l.e.srv.Now = func() time.Time {
		if calls++; calls == 0 {
			defer l.exec(`UPDATE scaler_holds SET phase = 'release', release_at = ? WHERE id = ?`, start.Add(4*time.Second).Unix(), id)
			return start.Add(3 * time.Second)
		}
		return start.Add(5 * time.Second)
	}
	if got := list(); len(got.Holds) != 1 || got.Holds[0].Phase != store.HoldRelease || got.AsOf != mcp.Time(start.Add(5*time.Second)) || got.Holds[0].Since != mcp.Time(start.Add(4*time.Second)) {
		t.Errorf("as of %v: %+v", got.AsOf, got.Holds)
	}
	ask(1, start.Add(time.Hour))
	if got := list(); len(got.Holds) != 2 || got.AsOf != mcp.Time(start.Add(5*time.Second)) || got.Holds[1].Since != mcp.Time(start.Add(time.Hour)) {
		t.Errorf("with the clock set back, as of %v: %+v", got.AsOf, got.Holds)
	}
}
