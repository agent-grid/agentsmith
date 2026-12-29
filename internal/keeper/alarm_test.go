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
		"another sign-in": {func(w *world) { w.f.Connection.GitHub.AppID = "9" }, false},
		"times confirmed long ago": {func(w *world) {
			w.renew()
			for id, r := range w.k.times.last {
				r.confirmed = t0.Add(-31 * time.Minute)
				w.k.times.last[id] = r
			}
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

// The list is gone after a request that was not taken: that is not over.
func TestPingFailureOutlivesABadList(t *testing.T) {
	w := newWorld(t, true)
	w.fail["GET /ping/FAKE-ID"] = http.StatusInternalServerError
	w.round()
	for _, bad := range []func(){func() { w.loadErr = os.ErrNotExist }, func() { w.loadErr = nil; w.f.Act = false }} {
		bad()
		w.advance(15 * time.Second)
		if w.round(); !slices.Contains(w.k.said, Report{"", AlarmFailed}) || strings.Contains(w.log.String(), "msg=over machine_id=\"\" code=alarm_failed") {
			t.Fatalf("%v\n%s", w.k.said, w.log.String())
		}
	}
}

// A machine that is held alone goes back after 20 minutes, and until then the
// watcher is told that all is well. But something that comes back every ten minutes
// begins that wait again and again: then the watcher hears nothing after 25
// minutes, until the machine is back.
func TestNoPingWhileAWaitBeginsAgain(t *testing.T) {
	t.Parallel()
	for name, disturb := range map[string]func(*world){
		"nothing":      nil,
		"another form": func(w *world) { w.raw = "{}" },
		"other label":  func(w *world) { h := *w.holds.(*Holds); h.HoldLabel = "x"; w.holds = &h },
		"other label, and a hold": func(w *world) {
			w.setHolds(holdOf(w.f.Machines[1], 1, PhaseStopSent))
			w.holds.(*Holds).HoldLabel = "x"
		},
		"list refused":   func(w *world) { w.loadErr = os.ErrNotExist },
		"restart needed": func(w *world) { w.f.Act = false },
		"nobody looked":  func(w *world) { w.advance(maxGap + time.Second) },
		"the renewer":    func(w *world) { w.k.waits.again() },
		// The list or GitHub leaves the runner out for one round. GitHub shows its
		// label all the while, or says nothing of it: neither is good news.
		"machine taken out": func(w *world) { w.f.Machines = w.f.Machines[:1] },
		"runner taken out": func(w *world) {
			m := w.f.Machines[1]
			m.Runners = []Runner{{GitHubID: 900, Name: "other", Scope: "acme", Labels: []string{"linux"}}}
			w.f.Machines = []Machine{w.f.Machines[0], m}
		},
		"another machine id": func(w *world) {
			m := w.f.Machines[1]
			m.ID = "m9"
			w.f.Machines = []Machine{w.f.Machines[0], m}
		},
		// Beside a hold that names only m1's own runners. That one explains nothing of 21.
		"runner under a held machine": func(w *world) {
			w.setHolds(holdOf(w.f.Machines[0], 1, PhaseStopSent))
			m := w.f.Machines[0]
			m.Runners = append(slices.Clone(m.Runners), w.f.Machines[1].Runners...)
			w.f.Machines = []Machine{m}
		},
		"a hold with other runners": func(w *world) {
			h := holdOf(w.f.Machines[1], 1, PhaseStopSent)
			h.Runners[0].GitHubID = 77
			w.setHolds(h)
		},
		"another machine's hold names it": func(w *world) {
			h := holdOf(w.f.Machines[0], 1, PhaseStopSent)
			h.Runners = append(h.Runners, w.f.Machines[1].Runners...)
			w.setHolds(h)
		},
		"GitHub leaves it out": func(w *world) {
			w.runners = slices.DeleteFunc(slices.Clone(w.runners), func(r ghRunner) bool { return r.ID == 21 })
		},
	} {
		w := newWorld(t, true)
		machines := w.f.Machines
		w.put(21, "stop-hold")
		w.power[w.f.Machines[1].AzureID] = "running"
		last, longest := t0, time.Duration(0)
		step := func(i int) {
			before := w.pings
			if disturb != nil && i%40 == 39 {
				runners := w.runners
				disturb(w)
				w.round()
				w.raw, w.loadErr, w.f.Act, w.f.Machines, w.runners = "", nil, true, machines, runners
				w.setHolds()
			} else {
				w.round()
			}
			if now := w.clock(); w.pings != before {
				longest, last = max(longest, now.Sub(last)), now
			}
			w.advance(15 * time.Second)
		}
		for i := range 4 * 24 {
			step(i)
		}
		if longest > 4*time.Minute {
			t.Errorf("%s: %s without a ping, too early", name, longest)
		}
		for i := range 4 * 26 { // to 50 minutes
			step(4*24 + i)
		}
		if disturb == nil {
			if len(w.puts()) != 1 || w.clock().Sub(last) > 2*time.Minute {
				t.Errorf("undisturbed: %v, the last ping %s ago", w.puts(), w.clock().Sub(last))
			}
			continue
		}
		if after := last.Sub(t0); len(w.puts()) != 0 || after < 24*time.Minute || after >= 25*time.Minute {
			t.Errorf("%s: %v, the last ping after %s", name, w.puts(), after)
		}
		disturb = nil
		for i := range 4 * 22 {
			step(i)
		}
		if len(w.puts()) != 1 || w.clock().Sub(last) > 2*time.Minute {
			t.Errorf("%s, then quiet: %v, the last ping %s ago", name, w.puts(), w.clock().Sub(last))
		}
	}
}

// What the alarm remembers of a held runner ends with a hold that explains it, or
// when neither GitHub nor the list has the runner any more. It begins when the
// label is seen, also on a runner that the list doesn't have yet.
func TestWhatTheAlarmRemembers(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		first, then func(*world) // at the start, and after 15 minutes
		pings       bool         // at the end, after 30
	}{
		"then a hold that doesn't name it": {func(*world) {}, func(w *world) {
			h := holdOf(w.f.Machines[1], 1, PhaseStopSent)
			h.Runners[0].Scope = "other"
			w.setHolds(h)
		}, false},
		"then a hold explains it": {func(*world) {}, func(w *world) { w.setHolds(holdOf(w.f.Machines[1], 1, PhaseStopSent)) }, true},
		"then it is gone": {func(*world) {}, func(w *world) {
			w.f.Machines = w.f.Machines[:1]
			w.runners = slices.DeleteFunc(slices.Clone(w.runners), func(r ghRunner) bool { return r.ID == 21 })
		}, true},
		"listed late": {func(w *world) { w.f.Machines = w.f.Machines[:1] }, func(w *world) { w.f = testFile(t); w.f.Act = true }, false},
	} {
		w := newWorld(t, true)
		w.put(21, "stop-hold")
		w.power[w.f.Machines[1].AzureID] = "running"
		c.first(w)
		before := 0
		for i := range 4 * 30 {
			if i == 4*15 {
				c.then(w)
			}
			if i == 4*28 {
				before = w.pings
			}
			w.round()
			w.advance(15 * time.Second)
		}
		if (w.pings > before) != c.pings {
			t.Errorf("%s: %d pings in the last two minutes, %v", name, w.pings-before, w.k.said)
		}
	}
}

// A stop that takes long explains why its machine is held. And a decision that
// gets too old while labels are written is too old for a request.
func TestPingBesideAHold(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.put(21, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[1], 1, PhaseStopSent))
	for range 4 * 40 {
		w.round()
		w.advance(15 * time.Second)
	}
	if w.pings < 38 {
		t.Errorf("%d pings in 40 minutes", w.pings)
	}
	w = newWorld(t, true)
	w.renew()
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseHold))
	w.holds.(*Holds).LastDecisionAt = t0.Add(10*time.Second - maxDecisionAge)
	w.before = func(what string) {
		if what == get11 {
			w.mu.Lock()
			w.now = w.now.Add(20 * time.Second)
			w.mu.Unlock()
		}
	}
	if w.k.round(t.Context()); len(w.puts()) != 2 || w.pings != 0 {
		t.Errorf("%v, %d pings, %v", w.puts(), w.pings, w.k.said)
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
