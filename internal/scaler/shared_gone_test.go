package scaler

import (
	"slices"
	"testing"
	"time"
)

// A listener that no work can reach neither covers a route nor holds one back,
// in all four checks: the start, its last check, the restart test of a stop and
// that stop's last check. An ordinary machine is decided as if Gone were unset,
// unless the peer is starting (TestOrdinaryStartSpares).
func TestSharedGone(t *testing.T) {
	slot := func(req string, f func(*Slot)) Slot {
		s := Slot{Serves: map[string]bool{req: true}, Gone: req == ci}
		f(&s)
		return s
	}
	none := func(*Slot) {}
	free := func(s *Slot) { s.Free = true }
	for name, peer := range map[string]Machine{
		"silent":                     {ID: "p", Power: PowerNotKnown, Slots: []Slot{slot(ci, none)}},
		"on, listener down":          {ID: "p", Power: On, Busy: BusyNotKnown, Slots: []Slot{slot(ci, none)}},
		"on, listener up":            {ID: "p", Power: On, Busy: BusyNotKnown, Slots: []Slot{slot(ci, free)}},
		"on, another one works":      {ID: "p", Power: On, Busy: Working, Slots: []Slot{slot("other", func(s *Slot) { s.Online, s.Working = true, true }), slot(ci, free)}},
		"start failed, silent since": {ID: "p", Listed: true, Power: PowerNotKnown, USDPerHour: usd(1), WakeLabels: []string{"check"}, Wake: map[string]bool{ci: true}, Slots: []Slot{slot(ci, none)}},
	} {
		t.Run(name, func(t *testing.T) {
			decide := func(a Machine, peer Machine, demand ...Demand) (did_ []string, stop, start string) {
				in := Input{Now: t0, Settings: rules(), Machines: []Machine{a, peer}, Demand: demand}
				in.Settings.Starts, in.Settings.Stops = true, true
				if name == "start failed, silent since" {
					in.Open = []Open{{ID: 7, Machine: "p", Requires: ci, At: t0.Add(-time.Hour)}}
				}
				return did(Decide(in)), Recheck(in, "a", true, "").Reason, Recheck(in, "a", false, ci).Reason
			}
			jobs := []Demand{waits("1", time.Hour), waits("2", time.Hour)}

			if got, stop, _ := decide(shared(idle("a", 1, time.Hour), true), peer); !slices.Contains(got, "stop a") || stop != "" {
				t.Errorf("the last shared machine stays on: %v, last check %q", got, stop)
			}
			if got, _, start := decide(shared(off("a", 1), true), peer, jobs...); !slices.Contains(got, "start a") || start != "" {
				t.Errorf("the shared machine is not started: %v, last check %q", got, start)
			}

			known := peer
			known.Slots = slices.Clone(peer.Slots)
			for i := range known.Slots {
				known.Slots[i].Gone = false
			}
			for _, a := range []Machine{idle("a", 1, time.Hour), off("a", 1)} {
				got, stop, start := decide(a, peer, jobs...)
				want, wantStop, wantStart := decide(a, known, jobs...)
				if !slices.Equal(got, want) || stop != wantStop || start != wantStart {
					t.Errorf("an ordinary machine is decided differently: %v %q %q, want %v %q %q", got, stop, start, want, wantStop, wantStart)
				}
			}
		})
	}
}

// An ordinary machine whose own restart no longer fits the daily limit may have
// a cheaper shared one as its restart. A peer that no work can reach doesn't
// keep it on either.
func TestSharedGoneRestart(t *testing.T) {
	for _, gone := range []bool{true, false} {
		in := Input{Now: t0, Settings: rules(), Spend: Spend{USD: 95}, Machines: []Machine{idle("a", 10, time.Hour), shared(off("b", 1), true),
			{ID: "p", Power: PowerNotKnown, Slots: []Slot{{Serves: map[string]bool{ci: true}, Gone: gone}}}}}
		in.Settings.Starts, in.Settings.Stops = true, true
		want := map[bool]string{true: "", false: LastOn}[gone]
		if got := Recheck(in, "a", true, "").Reason; got != want || slices.Contains(did(Decide(in)), "stop a") != gone {
			t.Errorf("gone %v: last check %q, want %q; decided %v", gone, got, want, did(Decide(in)))
		}
	}
}
