//go:build !windows

package server

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// says is what the dashboard is told of machine i's hold, with the labels off for
// so many whole minutes. The times are checked here.
func (h *heldFixture) says(i int, want *api.ScalerHold) {
	h.t.Helper()
	var got *api.ScalerHold
	for _, m := range h.read().Machines {
		if m.MachineID == h.id[i] {
			got = m.Hold
		}
	}
	if got != nil {
		x, now := *got, h.e.now()
		if x.Since.IsZero() || x.Since.After(now) {
			h.t.Errorf("since %v", x.Since)
		}
		if x.OffAt != nil && now.Sub(*x.OffAt).Truncate(time.Second) != time.Duration(x.OffS)*time.Second {
			h.t.Errorf("off since %v, for %d s; it is %v", x.OffAt, x.OffS, now)
		}
		if x.Until != nil && !x.Until.Equal(x.Since.Add(holdPause)) {
			h.t.Errorf("let go at %v and left alone until %v", x.Since, x.Until)
		}
		x.OffS -= x.OffS % 60
		x.Since = time.Time{}
		if x.OffAt != nil {
			x.OffAt = new(time.Time)
		}
		if x.Until != nil {
			x.Until = new(time.Time)
		}
		got = &x
	}
	if !reflect.DeepEqual(got, want) {
		h.t.Fatalf("the dashboard is told %+v, want %+v", got, want)
	}
}

// The dashboard is told what a machine waits for before its stop, why the wait
// began again and why it ended, and that for 15 minutes more.
func TestHoldStatus(t *testing.T) {
	h := newHeldFixture(t)
	off := new(time.Time)
	h.asks()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, Why: holdLabelsOn})
	h.says(1, nil)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, Why: holdLabelsOn, Detail: "build-1-a"})
	h.relabels(stopHeld)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, OffAt: off})
	h.turn()
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, OffAt: off, OffS: 120})
	h.relabels(customS)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, Why: holdLabelsOn, Detail: "build-1-a", Again: holdLabelsOn, AgainDetail: "build-1-a"})
	h.relabels(stopHeld)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "hold", WaitS: 300, OffAt: off, Again: holdLabelsOn, AgainDetail: "build-1-a"})

	h.q.add("acme/web", 50, h.e.now(), "queued", customS, "queued")
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "release", Why: holdJobWaits, Detail: "acme/web", Until: off})
	h.relabels(customS)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "release", Why: holdJobWaits, Detail: "acme/web", Until: off}) // stop-hold can still come
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "closed", Why: holdJobWaits, Detail: "acme/web", Until: off})
	for range 11 {
		h.turn()
	}
	h.says(0, &api.ScalerHold{Phase: "closed", Why: holdJobWaits, Detail: "acme/web", Until: off})
	h.turn()
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "refused", Why: holdJobWaits, Detail: "acme/web"}) // that job still waits
}

// A stop that was sent, and one that is over.
func TestHoldStatusOfAStop(t *testing.T) {
	h := newHeldFixture(t)
	h.az.quiet = true
	h.held()
	h.stops(8)
	h.says(0, &api.ScalerHold{Phase: "stop_sent"})
	h.off(0)
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "release", Why: holdStopped, Until: new(time.Time)})
	h.relabels(customS)
	h.turn()
	h.turn()
	h.says(0, &api.ScalerHold{Phase: "closed", Why: holdStopped, Until: new(time.Time)})
}

// A machine that can't be held says why, as long as that is new.
func TestHoldStatusRefused(t *testing.T) {
	h := newHeldFixture(t)
	h.hub(func() { h.gh.own[101] = true })
	for range 3 {
		h.turn()
	}
	h.says(0, &api.ScalerHold{Phase: "refused", Why: holdOwnLabels, Detail: "build-1-a"})
	h.e.srv.scaler.holds.refused[h.id[0]] = holdRefused{h.e.now().Add(-holdShown), holdWhy{holdOwnLabels, "build-1-a"}}
	h.says(0, nil)
}

// Labels that are not back ten minutes after a hold keep a machine from working:
// somebody has to look, whatever is switched on.
func TestHoldLabelsNotBack(t *testing.T) {
	for _, on := range []bool{true, false} {
		h := newHeldFixture(t)
		h.held()
		h.live(on, false)
		h.q.add("acme/web", 50, h.e.now(), "queued", customS, "queued")
		h.turn()
		let := h.e.now()
		_, phase, _ := h.hold()
		if phase != store.HoldRelease {
			t.Fatalf("the hold is %s", phase)
		}
		for h.e.now().Sub(let)+time.Minute < holdBackLate {
			h.turn()
			if got := h.alerts(); len(got) != 0 {
				t.Fatalf("after %v: %q", h.e.now().Sub(let), got)
			}
		}
		h.turn()
		h.turn()
		h.wantAlerts("labels_not_back 1")
		const missing = " minutes ago, but GitHub still doesn't show its runners' job labels."
		if got := h.warnings()[0]; !strings.HasPrefix(got.Text, "The hold on "+h.names[0][:7]) || !strings.Contains(got.Text, missing) || got.Since == nil {
			t.Errorf("%+v", got)
		}
		if !on { // so it is when the machine was removed meanwhile, and nothing else is left
			h.exec(`DELETE FROM scaler_actions`)
			h.set(func(s *api.ScalerSettings) { s.Machines = nil })
			if err := h.e.st.RevokeMachine(t.Context(), h.id[0], h.e.now()); err != nil {
				t.Fatal(err)
			}
			if got := h.warnings(); len(got) != 1 || got[0].Machine != "build-1 (removed)" || !strings.HasPrefix(got[0].Text, "The hold on build-1 (removed) ended ") {
				t.Errorf("of a removed machine: %+v", got)
			}
		}
		h.relabels(customS)
		h.e.advance(holdEvery)
		h.follow()
		h.wantAlerts()
	}
}
