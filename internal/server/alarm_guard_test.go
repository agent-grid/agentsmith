//go:build !windows

package server

import (
	"slices"
	"testing"
)

// What the watch over the shutdown times raises reaches the alarms with its
// machines and its time.
func TestGuardAlertReachesAlarms(t *testing.T) {
	w := newWatch(t, "live", 180, 3600)
	w.run(30)
	w.dead = true
	w.run(60)
	look, err := w.e.srv.attentionAll(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range w.found() {
		if a.Code != "guard_ends" {
			continue
		}
		x := alarmsSeen(look, alarmFleet{})[alarmKey{event: alarmGuard}]
		if x == nil || x.code != a.Code || x.rule.level != alarmAct || a.DueAt == nil || !x.due.Equal(*a.DueAt) || len(a.Machines) < 2 || !slices.Equal(itemIDs(x.items), alertMachines(a)) {
			t.Fatalf("seen %+v of %+v", x, a)
		}
		return
	}
	t.Fatalf("no guard_ends: %q", w.says())
}
