//go:build !windows

package server

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Without a hold on new jobs of that machine Azure is not asked to stop it. A
// hold of another machine, a released one and one from too long ago are none.
func TestScalerStopNeedsHold(t *testing.T) {
	l := idling(t)
	st := l.e.st
	l.e.srv.scaler.holdOf = l.e.srv.openHold
	roster := []scaler.Listener{{Scope: "acme", ID: 101, Name: "build"}}
	refused := func(when string) {
		t.Helper()
		l.minute()
		if calls := l.az.calls(); len(calls) != 0 {
			t.Fatalf("%s: %q was sent", when, calls)
		}
		if !slices.ContainsFunc(l.read().Refusals, func(r api.ScalerRefusal) bool {
			return r.MachineID == l.id[0] && r.Action == "stop" && r.Reason == refusedNoHold
		}) {
			t.Fatalf("%s: refusals %+v", when, l.read().Refusals)
		}
	}
	ask := func(i int, at time.Time) store.ScalerHold {
		t.Helper()
		h, err := st.AskHold(t.Context(), l.id[i], roster, at)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	for range 4 { // the first stop is decided, refused, and tried again after a pause
		l.minute()
	}
	refused("no hold")
	ask(1, l.e.srv.Now())
	for range 3 {
		refused("another machine's hold")
	}
	old := ask(0, l.e.srv.Now().Add(-store.HoldSendFor))
	for range 3 {
		refused("an old hold")
	}
	if err := st.ReleaseHold(t.Context(), old.ID, l.e.srv.Now(), "old"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		refused("a released hold")
	}
	if err := st.CloseHold(t.Context(), old.ID, l.e.srv.Now(), ""); err != nil {
		t.Fatal(err)
	}
	h := ask(0, l.e.srv.Now())
	l.untilSent("deallocate 1")
	holds, err := st.ScalerHolds(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(holds, func(x store.ScalerHold) bool { return x.ID == h.ID }); i < 0 || holds[i].ActionID == 0 {
		t.Fatalf("the stop is not tied to its hold: %+v", holds)
	}
}

// A stop that is under way without a hold, as after an update from before there
// were any, is not sent again. It is followed until Azure says how it ended.
func TestScalerStopFollowedWithoutHold(t *testing.T) {
	l := idling(t)
	l.az.quiet = true
	l.untilSent("deallocate 1")
	l.e.srv.scaler.holdOf = func(context.Context, string) (int64, error) { return 0, nil }
	for range 3 {
		l.minute()
		l.wantSent("deallocate 1")
		if rows := l.auto(); len(rows) != 1 || rows[0].EndedAt != nil {
			t.Fatalf("no longer followed: %+v", rows)
		}
	}
	l.az.power(0, vmDeallocated)
	l.minute()
	if rows := l.auto(); len(rows) != 1 || rows[0].Ended != "off" || l.mark(0) != api.StoppedByScaler {
		t.Fatalf("the late stop is not recorded: %+v, mark %q", rows, l.mark(0))
	}
}
