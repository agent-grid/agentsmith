package keeper

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
		"a runner has another name": {func(w *world) { w.runners[0].Name = "other" }, false},
		"held in no listed machine": {func(w *world) { w.put(900, "stop-hold") }, false},
		"a stop, and all is there":  {func(w *world) { w.setHolds(holdOf(w.f.Machines[0], 1, PhaseStopSent)) }, true},
		"a stop, and a runner is gone": {func(w *world) {
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseStopSent))
			w.runners = w.runners[1:]
		}, false},
		"stops, and runners not read": {func(w *world) {
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseStopSent), holdOf(w.f.Machines[1], 2, PhaseStopSent))
			w.fail["GET /orgs/acme/actions/runners"] = 502
		}, false},
		"a hold that came too late": {func(w *world) {
			h := holdOf(w.f.Machines[0], 1, PhaseHold)
			h.Since = t0.Add(-16 * time.Minute)
			w.setHolds(h)
		}, true},
		"held with another label": {func(w *world) { w.put(11, "stop-hold", "mine") }, false},
		"released with another label": {func(w *world) {
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease))
			w.put(11, "stop-hold", "mine")
		}, false},
		"set aside by somebody":    {func(w *world) { w.put(11, "mine") }, true},
		"set aside, and a hold":    {func(w *world) { hold(w); w.put(11, "mine") }, false},
		"a default label, no hold": {func(w *world) { w.runners[0].Labels[0].Type = "read-only" }, true},
		"a default label, a hold":  {func(w *world) { hold(w); w.runners[0].Labels[0].Type = "read-only" }, false},
		"a hold for its turn": {func(w *world) {
			w.put(21, "stop-hold")
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold), holdOf(w.f.Machines[1], 2, PhaseStopSent))
		}, true},
		"a hold for no machine": {func(w *world) {
			h := holdOf(w.f.Machines[0], 1, PhaseHold)
			h.MachineID, h.Runners[0].GitHubID, h.Runners[1].GitHubID = "m9", 91, 92
			w.setHolds(h)
		}, false},
		"held alone, Azure unknown": {func(w *world) { w.put(21, "stop-hold") }, false},
		"no shutdown time":          {func(w *world) { w.times[schedulePath(w.f.Machines[1])] = "" }, false},
		"shutdown time not moved": {func(w *world) {
			w.setClock(w.f.Machines[1], "0400")
			w.fail["PUT "+schedulePath(w.f.Machines[1])] = 409
		}, false},
		"list refused": {func(w *world) { w.k.load = func() (File, error) { return File{}, os.ErrPermission } }, false},
	} {
		w := newWorld(t, true)
		c.change(w)
		if ok := w.round(); ok != c.ping || w.pings != map[bool]int{true: 1}[c.ping] {
			t.Errorf("%s: good %t, %d pings, %v", name, ok, w.pings, w.k.said)
		}
	}
	// Decide says nothing of it, but somebody has to look.
	w := newWorld(t, true)
	w.put(11, "stop-hold", "mine")
	if w.round(); !slices.Contains(w.k.said, Report{"m1", LabelsChanged}) {
		t.Errorf("%v", w.k.said)
	}
	w = newWorld(t, false)
	if w.round(); w.pings != 0 {
		t.Error("--watch-only said that all is well")
	}
}

func TestPingOnceAMinute(t *testing.T) {
	w := newWorld(t, true)
	for i, want := range []int{1, 1, 1, 1, 2, 2, 2, 2, 3} { // 0 to 120 seconds
		if w.round(); w.pings != want {
			t.Fatalf("%d pings after round %d, want %d", w.pings, i+1, want)
		}
		w.advance(15 * time.Second)
	}
}

// A request that is not taken is sent again in the next round, and stops nothing
// else. The failure is told once, and is over only when one was taken.
func TestPingFails(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusFound} {
		w := newWorld(t, true)
		w.fail["GET /ping/FAKE-ID"] = status
		w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
		for i := range 3 {
			if !w.round() || len(w.puts()) != 2 || w.pings != i+1 || !slices.Contains(w.k.said, Report{"", AlarmFailed}) {
				t.Fatalf("%d: %v, %d pings, %v", status, w.puts(), w.pings, w.k.said)
			}
			w.advance(15 * time.Second)
		}
		if n := strings.Count(w.log.String(), "the outside alarm was not told"); n != 1 {
			t.Errorf("%d: told %d times", status, n)
		}
		delete(w.fail, "GET /ping/FAKE-ID")
		w.fail["GET /orgs/acme/actions/runners"] = http.StatusBadGateway
		if w.round(); w.pings != 3 || !slices.Contains(w.k.said, Report{"", AlarmFailed}) {
			t.Fatalf("%d: %d pings in a bad round, %v", status, w.pings, w.k.said)
		}
		delete(w.fail, "GET /orgs/acme/actions/runners")
		w.advance(15 * time.Second)
		if w.round(); w.pings != 4 || slices.Contains(w.k.said, Report{"", AlarmFailed}) {
			t.Fatalf("%d: %d pings, %v", status, w.pings, w.k.said)
		}
		if strings.Contains(w.log.String(), "FAKE-ID") {
			t.Errorf("the address is in the log: %s", w.log.String())
		}
	}
}

// Nobody answers, or the file is open to others: the error doesn't have the address.
func TestPingErrorsKeepTheAddress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alarm")
	if err := os.WriteFile(path, []byte("https://127.0.0.1:1/FAKE-ID"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &alarm{file: path, http: newHTTP(time.Second)}
	if err := a.ping(t.Context(), t0); err == nil || strings.Contains(err.Error(), "FAKE-ID") || strings.Contains(err.Error(), "127.0.0.1") || !a.failed {
		t.Errorf("%v", err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.address(); err == nil || strings.Contains(err.Error(), "FAKE-ID") {
		t.Errorf("a file that others can read: %v", err)
	}
}

// A machine that nobody explains, and an Azure that fails every other time or
// says something else each time, so the minute never comes: the watcher hears of
// no round that didn't know, and after 25 minutes of none. When Azure is steady
// again the machine goes back, and all is well.
func TestNoPingWhileAWaitDoesNotEnd(t *testing.T) {
	t.Parallel()
	for name, other := range map[string]string{"fails": "", "unknown": "unknown", "flaps": "deallocated"} {
		w := newWorld(t, true)
		m := w.f.Machines[1]
		w.put(21, "stop-hold")
		for i := range 4 * 40 { // 40 minutes
			w.power[m.AzureID] = "running"
			if i%2 == 0 {
				w.power[m.AzureID] = other
			}
			before := w.pings
			w.round()
			if i%2 == 0 && other != "deallocated" && w.pings != before {
				t.Fatalf("%s: a ping in round %d, which did not know", name, i)
			}
			if i > 4*25 && w.pings != before {
				t.Fatalf("%s: a ping in round %d, long after the time", name, i)
			}
			w.advance(15 * time.Second)
		}
		if len(w.puts()) != 0 {
			t.Fatalf("%s: %v", name, w.puts())
		}
		w.power[m.AzureID] = "running"
		before := w.pings
		for range 6 {
			w.round()
			w.advance(15 * time.Second)
		}
		if len(w.puts()) != 1 || w.pings == before {
			t.Errorf("%s: %v, %d pings after it", name, w.puts(), w.pings-before)
		}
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
		"https://:443/FAKE-ID":                     false,
		"https://ping.example.com:/FAKE-ID":        false,
		"https://ping.example.com:0/FAKE-ID":       false,
		"https://ping.example.com:70000/FAKE-ID":   false,
		"https://ping.example.com:8443/FAKE-ID":    true,
		"https://[2001:db8::1]/FAKE-ID":            true,
		"https://[2001:db8::1]:8443/FAKE-ID":       true,
		"https://ping.example.com/#FAKE-ID":        false,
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
