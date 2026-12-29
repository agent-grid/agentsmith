package keeper

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNextAt(t *testing.T) {
	day := time.Date(2030, 1, 31, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		now   time.Duration
		clock string
		want  time.Duration
	}{
		{10 * time.Hour, "1200", 12 * time.Hour},
		{10*time.Hour + 30*time.Second, "1000", 10 * time.Hour}, // the running minute
		{10*time.Hour + time.Minute, "1000", 34 * time.Hour},
		{23*time.Hour + 50*time.Minute, "0010", 24*time.Hour + 10*time.Minute},
		{0, "0000", 0},
	} {
		if got := nextAt(c.clock, day.Add(c.now)); !got.Equal(day.Add(c.want)) {
			t.Errorf("%s at %s: %s, want %s", c.clock, c.now, got, day.Add(c.want))
		}
	}
}

// clock is the shutdown time Azure has for a machine now.
func (w *world) clockOf(m Machine) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, after, _ := strings.Cut(w.times[schedulePath(m)], `"dailyRecurrence":{"time":"`)
	return after[:4]
}

// The wanted time is 05:04, two hours from t0. It only ever moves later, and
// what the simulated Azure gets is the schedule it had with another time.
func TestShutdownTimeMovesOnlyLater(t *testing.T) {
	for _, c := range []struct{ now, clock, want string }{
		{"03:04", "0400", "0504"},
		{"03:04", "0304", "0504"}, // due this very minute
		{"03:04", "0458", "0504"},
		{"03:04", "0459", "0459"}, // near enough
		{"03:04", "0504", "0504"},
		{"03:04", "0600", "0600"}, // later than wanted: never nearer
		{"03:04", "0303", "0303"}, // just gone, so it comes in 24 hours
		{"23:10", "2350", "0110"}, // over midnight
		{"23:10", "0030", "0110"},
		{"23:10", "0200", "0200"},
		{"21:59", "2300", "2359"},
		{"22:00", "2300", "0000"},
	} {
		w := newWorld(t, true)
		at, err := time.Parse("15:04", c.now)
		if err != nil {
			t.Fatal(err)
		}
		w.now = time.Date(2030, 1, 31, at.Hour(), at.Minute(), 20, 0, time.UTC)
		w.setHolds()
		m := w.f.Machines[0]
		w.setClock(m, c.clock)
		if ok := w.round(); !ok || w.clockOf(m) != c.want || (w.moves() == 1) != (c.clock != c.want) {
			t.Errorf("%s with %s: %s after %d writes, good %t, want %s", c.now, c.clock, w.clockOf(m), w.moves(), ok, c.want)
		}
	}
}

func TestShutdownTimeOfAnotherKindIsLeft(t *testing.T) {
	for name, c := range map[string][2]string{
		"off":          {`"Enabled"`, `"Disabled"`},
		"another VM":   {`virtualMachines/build-1"`, `virtualMachines/build-9"`},
		"another zone": {`"UTC"`, `"Pacific Standard Time"`},
		"weekly":       {`"dailyRecurrence":{`, `"weeklyRecurrence":{"weekdays":["Monday"],`},
		"none":         {"", ""},
	} {
		w := newWorld(t, true)
		m := w.f.Machines[0]
		w.setClock(m, "0400")
		path := schedulePath(m)
		was := w.times[path]
		w.times[path] = strings.Replace(was, c[0], c[1], 1)
		if name == "none" {
			w.times[path] = ""
		} else if w.times[path] == was {
			t.Fatalf("%s changes nothing", name)
		}
		if w.round() || w.moves() != 0 || !slices.Contains(w.k.said, Report{"m1", ShutdownUnfit}) {
			t.Errorf("%s: %d writes, %v", name, w.moves(), w.k.said)
		}
	}
}

// When the server is gone, says something unknown or doesn't decide, Azure is
// to turn the machines off.
func TestNoShutdownTimeMovesWithoutADecision(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*Holds)
		code   string // "": it moves
	}{
		"15 minutes old": {func(h *Holds) { h.LastDecisionAt = t0.Add(-15 * time.Minute) }, ""},
		"a second older": {func(h *Holds) { h.LastDecisionAt = t0.Add(-15*time.Minute - time.Second) }, NoDecision},
		"by our clock only": {func(h *Holds) {
			h.AsOf = t0.Add(-30 * time.Second)
			h.LastDecisionAt = t0.Add(-15*time.Minute - time.Second)
		}, NoDecision},
		"by the server's clock only": {func(h *Holds) {
			h.AsOf = t0.Add(30 * time.Second)
			h.LastDecisionAt = t0.Add(-14*time.Minute - 45*time.Second)
		}, NoDecision},
		"never":            {func(h *Holds) { h.LastDecisionAt = time.Time{} }, NoDecision},
		"after the answer": {func(h *Holds) { h.LastDecisionAt = h.AsOf.Add(time.Second) }, NoDecision},
		"old answer":       {func(h *Holds) { h.AsOf = t0.Add(-61 * time.Second) }, NoAnswer},
		"other hold label": {func(h *Holds) { h.HoldLabel = "other" }, HoldLabel},
		"unknown phase":    {func(h *Holds) { h.Holds = []Hold{holdOf(testFile(t).Machines[1], 1, "paused")} }, BadAnswer},
	} {
		w := newWorld(t, true)
		w.setClock(w.f.Machines[0], "0400")
		h := *w.holds.(*Holds)
		c.change(&h)
		w.holds = &h
		ok := w.round()
		if c.code == "" {
			if !ok || w.moves() != 1 {
				t.Errorf("%s: %d writes, %v", name, w.moves(), w.k.said)
			}
		} else if ok || len(w.azure) != 0 || !slices.Contains(w.k.said, Report{"", c.code}) {
			t.Errorf("%s: %v, %v", name, w.azure, w.k.said)
		}
	}
}

// Held, being stopped, off or set aside: the time moves on for every listed
// machine, every 15 minutes, and stops when the server does.
func TestShutdownTimesOverHours(t *testing.T) {
	w := newWorld(t, true)
	m, other := w.f.Machines[0], w.f.Machines[1]
	w.setClock(m, "0400")
	w.setClock(other, "0400")
	w.setHolds(holdOf(m, 1, PhaseStopSent))
	w.power[m.AzureID], w.power[other.AzureID] = "stopping", "deallocated"
	step := func(d time.Duration) {
		for range d / (5 * time.Minute) {
			w.advance(5 * time.Minute)
			w.round()
		}
	}
	w.round()
	step(24 * time.Hour)
	want := w.now.Add(2 * time.Hour)
	for _, x := range []Machine{m, other} {
		if left := want.Sub(nextAt(w.clockOf(x), w.now)); left < 0 || left > 16*time.Minute {
			t.Fatalf("%s: %s, want about %s", x.ID, w.clockOf(x), want)
		}
	}
	if n := w.moves(); n < 190 || n > 194 {
		t.Fatalf("%d writes in a day for two machines", n)
	}
	last := w.clockOf(m)
	w.mu.Lock()
	w.holds = nil
	w.mu.Unlock()
	step(time.Hour)
	if w.clockOf(m) != last {
		t.Fatal("moved on without a server")
	}
}

// The answer of a write is lost: the next try reads first and sees that it is
// done. A refused one is tried again after a minute, not each round.
func TestShutdownWriteFails(t *testing.T) {
	w := newWorld(t, true)
	m := w.f.Machines[0]
	put := "PUT " + schedulePath(m)
	w.setClock(m, "0400")
	w.lose[put] = true
	if w.round() || !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) {
		t.Fatalf("%v", w.k.said)
	}
	w.advance(time.Minute)
	if !w.round() || w.moves() != 1 || w.clockOf(m) != "0504" {
		t.Fatalf("%d writes, %s, %v", w.moves(), w.clockOf(m), w.k.said)
	}

	w = newWorld(t, true)
	w.setClock(m, "0400")
	w.fail[put] = http.StatusForbidden
	for range 4 { // 45 seconds
		if w.round() {
			t.Fatal("a refused write is no good round")
		}
		w.advance(15 * time.Second)
	}
	if w.moves() != 1 {
		t.Fatalf("%d writes in the first minute", w.moves())
	}
	delete(w.fail, put)
	if !w.round() || w.moves() != 2 {
		t.Fatalf("%d writes, %v", w.moves(), w.k.said)
	}
}

func TestShutdownWriteWithoutEffect(t *testing.T) {
	w := newWorld(t, true)
	w.setClock(w.f.Machines[0], "0400")
	w.deaf = true
	if w.round() || w.moves() != 1 || !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) {
		t.Fatalf("%d writes, %v", w.moves(), w.k.said)
	}
}

// Many machines: a few in each round, and no good round before all are done.
func TestShutdownTimesInTurn(t *testing.T) {
	w := newWorld(t, true)
	w.f.Machines = nil
	w.runners = nil
	for i := range 12 {
		m := Machine{ID: fmt.Sprint("m", i), AzureID: testAzure + fmt.Sprint("many-", i),
			Runners: []Runner{{GitHubID: int64(i + 1), Name: fmt.Sprint("many-", i), Scope: "acme", Labels: []string{"linux"}}}}
		w.f.Machines = append(w.f.Machines, m)
		w.runners = append(w.runners, gh(m.Runners[0]))
		w.setClock(m, "0400")
	}
	for i, c := range []struct {
		moves int
		good  bool
	}{{5, false}, {10, false}, {12, true}, {12, true}} {
		if ok := w.round(); ok != c.good || w.moves() != c.moves {
			t.Fatalf("round %d: good %t after %d writes", i+1, ok, w.moves())
		}
		w.advance(15 * time.Second)
	}
}

func TestWatchOnlyMovesNoShutdownTime(t *testing.T) {
	w := newWorld(t, false)
	w.setClock(w.f.Machines[0], "0400")
	if w.round(); w.moves() != 0 || !strings.Contains(w.log.String(), "would move the shutdown time") {
		t.Fatalf("%v\n%s", w.azure, w.log.String())
	}
}

// Whatever takes the ground from a write while the schedule is read stops it.
func TestNoShutdownWriteOnOldGround(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		during func(*world)
		moves  int
	}{
		"in time":           {func(w *world) { w.now = w.now.Add(59 * time.Second) }, 1},
		"the answer is old": {func(w *world) { w.now = w.now.Add(61 * time.Second) }, 0},
		"the decision too":  {func(w *world) { w.holds.(*Holds).LastDecisionAt = t0; w.now = w.now.Add(45 * time.Second) }, 1},
		"no decision":       {func(w *world) { w.now = w.now.Add(20 * time.Second) }, 0},
		"switched off":      {func(w *world) { w.f.Act = false }, 0},
		"machine taken out": {func(w *world) { w.f.Machines = w.f.Machines[1:] }, 0},
		"list gone":         {func(w *world) { w.loadErr = os.ErrNotExist }, 0},
	} {
		w := newWorld(t, true)
		m := w.f.Machines[0]
		w.setClock(m, "0400")
		if name == "no decision" {
			w.holds.(*Holds).LastDecisionAt = t0.Add(-14*time.Minute - 50*time.Second)
		}
		first := true
		w.before = func(what string) {
			if what == "GET "+schedulePath(m) && first {
				w.mu.Lock()
				defer w.mu.Unlock()
				first = false
				c.during(w)
			}
		}
		w.round()
		if w.moves() != c.moves || c.moves == 0 && !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) {
			t.Errorf("%s: %d writes, %v", name, w.moves(), w.k.said)
		}
	}
}

// The write goes with the token of the read before it, and once, also after a 401.
func TestShutdownWriteGoesOutOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.f.Machines = w.f.Machines[:1]
	w.setClock(m, "0400")
	w.fail["PUT "+schedulePath(m)] = http.StatusUnauthorized
	w.k.shutdown.token = func(context.Context, string) (string, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.azure = append(w.azure, "token")
		return fakeAzure, nil
	}
	w.round()
	if want := []string{"token", "GET " + schedulePath(m), "PUT " + schedulePath(m)}; !slices.Equal(w.azure, want) {
		t.Fatalf("%v, want %v", w.azure, want)
	}
}

// Label writes that take the whole round leave the shutdown times theirs.
func TestSlowRunnersKeepNoShutdownTimeWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.k.limits.round, w.k.limits.write = time.Second, time.Second
	w.setClock(m, "0400")
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.slow[get11] = true
	w.setHolds(holdOf(m, 1, PhaseRelease))
	w.round()
	if w.clockOf(m) != "0504" {
		t.Fatalf("%s, %v", w.clockOf(m), w.k.said)
	}
}
