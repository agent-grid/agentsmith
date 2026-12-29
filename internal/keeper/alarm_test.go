package keeper

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Whatever is not in order, the watcher outside hears nothing.
func TestPingOnlyAfterACompleteGoodRound(t *testing.T) {
	hold := func(w *world) { w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold)) }
	for name, c := range map[string]struct {
		change func(*world)
		ping   bool
	}{
		"nothing to do":             {func(*world) {}, true},
		"a hold was set":            {hold, true},
		"runners not read":          {func(w *world) { w.fail["GET /orgs/acme/actions/runners"] = 502 }, false},
		"no sign-in":                {func(w *world) { w.fail["POST /app/installations/456/access_tokens"] = 401 }, false},
		"no server":                 {func(w *world) { w.holds = nil }, false},
		"answer in another form":    {func(w *world) { w.holds = []any{} }, false},
		"other hold label":          {func(w *world) { h := *w.holds.(*Holds); h.HoldLabel = "x"; w.holds = &h }, false},
		"no decision":               {func(w *world) { h := *w.holds.(*Holds); h.LastDecisionAt = time.Time{}; w.holds = &h }, false},
		"a label was refused":       {func(w *world) { hold(w); w.fail["PUT /orgs/acme/actions/runners/12/labels"] = 403 }, false},
		"a runner is gone":          {func(w *world) { w.runners = w.runners[1:] }, false},
		"held in no listed machine": {func(w *world) { w.put(900, "stop-hold") }, false},
		"no shutdown time":          {func(w *world) { w.times[schedulePath(w.f.Machines[1])] = "" }, false},
		"shutdown time not moved": {func(w *world) {
			w.setClock(w.f.Machines[1], "0400")
			w.fail["PUT "+schedulePath(w.f.Machines[1])] = 409
		}, false},
		"list refused": {func(w *world) { w.k.load = func() (File, error) { return File{}, os.ErrPermission } }, false},
	} {
		w := newWorld(t, true)
		c.change(w)
		if ok := w.round(); ok != c.ping || (w.pings == 1) != c.ping {
			t.Errorf("%s: good %t, %d pings, %v", name, ok, w.pings, w.k.said)
		}
	}
	w := newWorld(t, false)
	if w.round(); w.pings != 0 {
		t.Error("--watch-only said that all is well")
	}
}

func TestPingOnceAMinute(t *testing.T) {
	w := newWorld(t, true)
	for range 9 { // 0 to 120 seconds
		w.round()
		w.advance(15 * time.Second)
	}
	if w.pings != 3 {
		t.Fatalf("%d pings, want 3", w.pings)
	}
	// One that fails is sent again in the next round, and stops nothing else.
	w = newWorld(t, true)
	w.fail["GET /ping"] = http.StatusInternalServerError
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	if !w.round() || len(w.puts()) != 2 || !strings.Contains(w.log.String(), AlarmFailed) {
		t.Fatalf("%v\n%s", w.puts(), w.log.String())
	}
	w.advance(15 * time.Second)
	delete(w.fail, "GET /ping")
	w.round()
	if w.pings != 2 {
		t.Fatalf("%d pings, want 2", w.pings)
	}
}

func TestAlarmAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alarm")
	for content, good := range map[string]bool{
		"https://ping.example.com/FAKE-ID\n":       true,
		"http://ping.example.com/FAKE-ID":          false,
		"ping.example.com/FAKE-ID":                 false,
		"https:///FAKE-ID":                         false,
		"https://user:pw@ping.example.com/FAKE-ID": false,
		"https://ping.example.com/FAKE-ID and":     false,
		"":                                         false,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := (&alarm{file: path}).address()
		if (err == nil) != good {
			t.Errorf("%q: %v", content, err)
		}
		if err != nil && strings.Contains(err.Error(), "FAKE-ID") {
			t.Errorf("the error has the address: %v", err)
		}
	}
}
