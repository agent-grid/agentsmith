package keeper

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

func TestNextAt(t *testing.T) {
	day := time.Date(2030, 1, 31, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		now   time.Duration
		clock string
		want  time.Duration
	}{
		{10 * time.Hour, "1200", 12 * time.Hour},
		{10*time.Hour + 30*time.Second, "1000", 34 * time.Hour}, // begun, so it is gone
		{10*time.Hour - time.Second, "1000", 10 * time.Hour},
		{10*time.Hour + time.Minute, "1000", 34 * time.Hour},
		{23*time.Hour + 50*time.Minute, "0010", 24*time.Hour + 10*time.Minute},
		{0, "0000", 24 * time.Hour},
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
		{"03:04", "0304", "0304"}, // 20 seconds ago, so the next one is tomorrow
		{"03:04", "0305", "0504"},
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
		moves := 1
		if c.clock == c.want {
			moves = 0
		}
		if ok := w.round(); !ok || w.clockOf(m) != c.want || w.moves() != moves {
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
		"old answer":       {func(h *Holds) { h.AsOf = t0.Add(-31 * time.Second) }, NoAnswer},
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
		if w.moves() != c.moves || c.moves == 0 && w.k.times.last[m.AzureID].code != ShutdownFailed {
			t.Errorf("%s: %d writes, %v", name, w.moves(), w.k.times.last)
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
	w.k.times.shutdown.token = func(context.Context, string) (string, error) {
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

// One VM that Azure is slow with, first in the file: the others are renewed all
// the same, and who got no time of his own keeps his turn.
func TestSlowMachineKeepsNoShutdownTimeWaiting(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for name, c := range map[string]struct{ renew, one time.Duration }{
		"time for one":       {800 * ms, 800 * ms},
		"and a short rest":   {1200 * ms, 800 * ms},
		"time for the other": {8000 * ms, 800 * ms},
	} {
		for _, method := range []string{"GET ", "PUT "} {
			w := newWorld(t, true)
			w.k.limits.renew, w.k.limits.renewOne = c.renew, c.one
			w.live = time.Now()
			slow, other := w.f.Machines[0], w.f.Machines[1]
			w.setClock(slow, "0400")
			w.setClock(other, "0400")
			w.slow[method+schedulePath(slow)] = true
			w.before = func(what string) {
				if what == "GET "+schedulePath(other) {
					time.Sleep(50 * ms)
				}
			}
			w.round()
			if name != "time for the other" && slices.Contains(w.k.said, Report{"m2", ShutdownFailed}) {
				t.Errorf("%s: failed without a try", name)
			}
			if name == "time for the other" && w.clockOf(other) == "0400" {
				t.Errorf("slow %s: the other had time in the same round", method)
			}
			w.advance(15 * time.Second)
			w.round()
			if w.clockOf(other) == "0400" || !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) {
				t.Errorf("%s, slow %s: %s, %v", name, method, w.clockOf(other), w.k.said)
			}
		}
	}
}

// The clock of the server is ahead and its last decision nearly too old. What
// passes since it was asked counts by its clock, too.
func TestTheDecisionAgesByBothClocks(t *testing.T) {
	t.Parallel()
	const s = time.Second
	m := testFile(t).Machines[0]
	for name, c := range map[string]struct {
		ahead, decided time.Duration // as_of after our clock; the decision before as_of
		where          string
		way            time.Duration
		moves          int
	}{
		"in time":                 {30 * s, 890 * s, "GET " + schedulePath(m), 10 * s, 1},
		"over during the read":    {30 * s, 895 * s, "GET " + schedulePath(m), 10 * s, 0},
		"over on the way":         {30 * s, 895 * s, "POST /mcp", 10 * s, 0},
		"a minute since we asked": {29 * s, 60 * s, "GET " + schedulePath(m), 61 * s, 0},
	} {
		w := newWorld(t, true)
		w.setClock(m, "0400")
		h := w.holds.(*Holds)
		h.AsOf = t0.Add(c.ahead)
		h.LastDecisionAt = h.AsOf.Add(-c.decided)
		first := true
		w.before = func(what string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if what == c.where && first {
				first = what == "POST /mcp" // slow each time
				w.now = w.now.Add(c.way)
			}
		}
		if w.round(); w.moves() != c.moves {
			t.Errorf("%s: %d writes, %v", name, w.moves(), w.k.said)
		}
	}
}

// The time that Azure has passes while the list is read again: tomorrow's is
// later than what we want, so it stays.
func TestShutdownTimePassesBeforeTheWrite(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.now = time.Date(2030, 1, 31, 3, 59, 55, 0, time.UTC)
	w.setHolds()
	w.setClock(m, "0400")
	loads := 0
	w.k.load = func() (File, error) {
		if loads++; loads == 2 {
			w.advance(10 * time.Second)
		}
		return w.load()
	}
	if w.round(); w.moves() != 0 || loads < 2 {
		t.Fatalf("%d writes, %d loads", w.moves(), loads)
	}
}

// Anything but 200 is no success: with 201 Azure says that it made a schedule.
func TestShutdownWriteThatMadeOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.setClock(m, "0400")
	w.fail["PUT "+schedulePath(m)] = http.StatusCreated
	if w.round() || !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) || !strings.Contains(w.log.String(), "HTTP 201") {
		t.Fatalf("%v\n%s", w.k.said, w.log.String())
	}
}

// A schedule with a field twice: what is checked and what goes back could differ.
func TestScheduleWithAFieldTwice(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.setClock(m, "0400")
	path := schedulePath(m)
	w.times[path] = strings.TrimSuffix(w.times[path], "}") + `,"Properties":{"dailyRecurrence":{"time":"0400"}}}`
	if w.round() || w.moves() != 0 || !slices.Contains(w.k.said, Report{"m1", ShutdownFailed}) {
		t.Fatalf("%d writes, %v", w.moves(), w.k.said)
	}
}

// Without a server nothing is renewed, so nothing found before is over.
func TestShutdownReportStaysWithoutAServer(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.round()
	w.times[schedulePath(m)] = ""
	w.advance(15 * time.Minute)
	if w.round() || !slices.Contains(w.k.said, Report{"m1", ShutdownUnfit}) {
		t.Fatalf("a good round without a schedule: %v", w.k.said)
	}
	w.holds = nil
	w.round()
	if !slices.Contains(w.k.said, Report{"m1", ShutdownUnfit}) || strings.Contains(w.log.String(), "msg=over") {
		t.Fatalf("%v\n%s", w.k.said, w.log.String())
	}
}

// The check reads every schedule and writes none.
func TestOnlineCheckReadsTheSchedules(t *testing.T) {
	t.Parallel()
	m := testFile(t).Machines[1]
	for name, c := range map[string]struct {
		change   func(*world)
		problems int
		fails    bool
	}{
		"fits":    {func(*world) {}, 0, false},
		"missing": {func(w *world) { w.times[schedulePath(m)] = "" }, 1, false},
		"off": {func(w *world) {
			w.times[schedulePath(m)] = strings.Replace(w.times[schedulePath(m)], "Enabled", "Disabled", 1)
		}, 1, false},
		"refused": {func(w *world) { w.fail["GET "+schedulePath(m)] = http.StatusForbidden }, 0, true},
	} {
		w := newWorld(t, false)
		c.change(w)
		problems, err := w.k.online(t.Context())
		if len(problems) != c.problems || (err != nil) != c.fails || w.moves() != 0 || len(w.azure) != 2 {
			t.Errorf("%s: %v, %v, %v", name, problems, err, w.azure)
		}
		if err != nil && strings.Contains(err.Error(), fakeAzure) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// behind is a server whose clock is 29 seconds behind ours, whenever it is
// asked: an answer is good for 31 more seconds. A "METHOD path" of took takes so long.
func (w *world) behind(took map[string]time.Duration) {
	w.before = func(what string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.now = w.now.Add(took[what])
		if w.holds != nil && what == "POST /mcp" {
			h := *w.holds.(*Holds)
			h.AsOf = w.now.Add(-29 * time.Second)
			h.LastDecisionAt = h.AsOf
			h.Holds = slices.Clone(h.Holds)
			for i := range h.Holds {
				h.Holds[i].Since = h.AsOf
			}
			w.holds = &h
		}
	}
}

// The first one of a round uses up the server's answer, each time. That is no
// failed try of the next one, who then comes first and gets a new answer.
func TestAnOldAnswerIsNoTurn(t *testing.T) {
	t.Parallel()
	const s = time.Second
	for name, c := range map[string]struct {
		first, second time.Duration
		status        int // of the first one
	}{
		"old before the second read": {32 * s, s / 4, http.StatusInternalServerError},
		"the first one just slow":    {32 * s, s / 4, 0},
	} {
		w := newWorld(t, true)
		m, other := w.f.Machines[0], w.f.Machines[1]
		w.setClock(m, "0400")
		w.setClock(other, "0400")
		w.fail["GET "+schedulePath(m)] = c.status
		w.behind(map[string]time.Duration{"GET " + schedulePath(m): c.first, "GET " + schedulePath(other): c.second})
		for range 2 {
			w.round()
			if slices.Contains(w.k.said, Report{"m2", ShutdownFailed}) {
				t.Errorf("%s: failed without a fair try", name)
			}
			w.advance(15 * s)
		}
		if w.clockOf(other) == "0400" {
			t.Errorf("shutdown time, %s: never its turn: %v", name, w.azure)
		}

		w = newWorld(t, true)
		const get21 = "GET /orgs/acme/actions/runners/21"
		w.put(11, "stop-hold")
		w.put(21, "stop-hold")
		w.setHolds(holdOf(m, 1, PhaseRelease), holdOf(other, 2, PhaseRelease))
		w.fail[get11] = c.status
		w.behind(map[string]time.Duration{get11: c.first, get21: c.second})
		for range 4 {
			w.round()
			w.advance(15 * s)
		}
		if sameLabels(w.labels(21), []string{"stop-hold"}) {
			t.Errorf("labels, %s: never its turn: %v", name, w.asked)
		}
	}
}

// slept is t after a sleep of the host: the wall clock went on, the monotonic
// one stood still. Nothing public makes such a time.
func slept(t *testing.T, at time.Time, d time.Duration) time.Time {
	t.Helper()
	out := at.Add(d)
	// The second word of a time.Time that has a monotonic reading is that reading.
	*(*int64)(unsafe.Add(unsafe.Pointer(&out), 8)) -= int64(d)
	if out.Sub(at) != 0 || out.Round(0).Sub(at.Round(0)) != d {
		t.Fatal("time.Time is not what it was: make the sleep in another way")
	}
	return out
}

// While the host sleeps the monotonic clock stands still, Azure's does not.
func TestSleepCounts(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.now = time.Now()
	w.setHolds()
	for _, m := range w.f.Machines {
		w.setClock(m, w.now.UTC().Add(time.Hour).Format("1504"))
	}
	n := len(w.f.Machines)
	if w.round(); w.moves() != n {
		t.Fatalf("%d writes", w.moves())
	}
	w.now = slept(t, w.now.Add(time.Minute), 80*time.Minute)
	w.setHolds()
	if w.round(); w.moves() != 2*n {
		t.Fatalf("after the sleep: %d writes, want %d", w.moves(), 2*n)
	}

	// What was confirmed before a sleep is old after it.
	w.now = slept(t, w.now, 31*time.Minute)
	if ok, _ := w.k.times.renewed(w.f); ok {
		t.Error("confirmed before the sleep, and still good")
	}
	// A pause that GitHub asked for, and a token, end during a sleep.
	now := time.Now()
	gh := &labelClient{now: func() time.Time { return now }, waitFor: now.Add(time.Hour), token: fakeToken, renewAt: now.Add(time.Hour),
		sign: func(context.Context, []byte) ([]byte, error) { return nil, errPause }}
	if token, err := gh.bearer(t.Context()); token != fakeToken || err != nil {
		t.Error("the token was not used")
	}
	if !gh.paused() {
		t.Error("no pause")
	}
	if now = slept(t, now, 2*time.Hour); gh.paused() {
		t.Error("the pause is longer than GitHub asked for")
	}
	if token, err := gh.bearer(t.Context()); token != "" || err == nil {
		t.Error("a token from before the sleep")
	}
}

// One release that fails slowly in each round leaves a hold its time.
func TestSlowReleaseLeavesAHoldItsTime(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.f.MaxHeld, w.k.first.MaxHeld = 2, 2
	w.put(11, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease), holdOf(w.f.Machines[1], 2, PhaseHold))
	w.fail[get11] = http.StatusInternalServerError
	w.behind(map[string]time.Duration{get11: 15 * time.Second, "GET /orgs/acme/actions/runners/21": 10 * time.Second})
	if w.round(); !sameLabels(w.labels(21), []string{"stop-hold"}) {
		t.Fatalf("%v, %v", w.asked, w.k.said)
	}
}

// Two releases of a machine that take all the time of each round, and two holds,
// the first of them just as slow: the last one gets its turn, too.
func TestSlowReleasesKeepNoHoldWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m, third := w.f.Machines[0], w.f.Machines[1]
	third.ID, third.AzureID = "m3", strings.Replace(third.AzureID, "build-2", "build-3", 1)
	third.Runners = []Runner{{GitHubID: 31, Name: "build-3-a", Scope: "acme", Labels: []string{"linux"}}}
	w.f.Machines = append(slices.Clone(w.f.Machines), third)
	w.f.MaxHeld = 3
	w.k.first = w.f
	w.runners = append(w.runners, gh(third.Runners[0]))
	w.setClock(third, "1400")
	w.k.limits.writes, w.k.limits.write = 2*time.Second, time.Second
	w.put(11, "stop-hold")
	w.put(12, "stop-hold")
	w.setHolds(holdOf(m, 1, PhaseRelease), holdOf(w.f.Machines[1], 2, PhaseHold), holdOf(third, 3, PhaseHold))
	for _, id := range []string{"11", "12", "21"} {
		w.slow["GET /orgs/acme/actions/runners/"+id] = true
	}
	for range 4 {
		w.round()
		w.advance(15 * time.Second)
	}
	if !sameLabels(w.labels(31), []string{"stop-hold"}) {
		t.Fatalf("never its turn: %v", w.asked)
	}
}

// The labels end while the answer they rest on is still good.
func TestLabelsEndWithTheirAnswer(t *testing.T) {
	t.Parallel()
	if usual.writes > maxAnswerAge-maxSkew || usual.write > usual.writes || usual.holds+usual.renew > maxAnswerAge || usual.renew > maxAnswerAge-maxSkew {
		t.Fatalf("%+v: an answer can get too old in the normal course", usual)
	}
	if last := maxAnswerAge + usual.write; last+30*time.Second > scaler.StopHoldSettle {
		t.Fatalf("a hold label can come %s after the server was asked, too late for one that closes a hold after %s", last, scaler.StopHoldSettle)
	}
	w := newWorld(t, true)
	w.k.limits.writes = 100 * time.Millisecond
	w.put(11, "stop-hold")
	w.setHolds(holdOf(w.f.Machines[0], 1, PhaseRelease))
	w.slow[get11] = true
	from := time.Now()
	if w.round(); time.Since(from) > 10*time.Second || !slices.Contains(w.k.said, Report{"m1", WriteFailed}) {
		t.Fatalf("%s, %v", time.Since(from), w.k.said)
	}
}

// After a sleep, who waited longest comes first: also before a try after the
// sleep that failed, whose next one is earlier by the clock that stood still.
func TestOrderAfterASleep(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	base := time.Now()
	first, longest := w.f.Machines[0], w.f.Machines[1]
	woke := slept(t, base.Add(time.Minute), 80*time.Minute)
	w.k.times.last = map[string]renewal{
		first.AzureID:   {due: woke.Add(retryEvery), confirmed: base},
		longest.AzureID: {due: base.Add(renewEvery), confirmed: base},
	}
	w.now = woke.Add(75 * time.Second)
	w.setHolds()
	if w.round(); len(w.azure) < 2 || w.azure[0] != "GET "+schedulePath(longest) || !slices.Contains(w.azure, "GET "+schedulePath(first)) {
		t.Fatalf("%v", w.azure)
	}
}

// A write that went well leaves nothing behind: the way back of that runner
// comes before a new hold.
func TestAWriteThatWentWellIsNoFailure(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.f.MaxHeld, w.k.first.MaxHeld = 2, 2
	m, other := w.f.Machines[0], w.f.Machines[1]
	w.setHolds(holdOf(m, 1, PhaseHold))
	w.fail[put11] = http.StatusInternalServerError
	w.round()
	delete(w.fail, put11)
	w.advance(15 * time.Second)
	w.round()
	if !sameLabels(w.labels(11), []string{"stop-hold"}) {
		t.Fatalf("not held: %v", w.asked)
	}
	w.advance(15 * time.Second)
	w.setHolds(holdOf(m, 1, PhaseRelease), holdOf(other, 2, PhaseHold))
	before := len(w.puts())
	w.round()
	if got := w.puts()[before:]; len(got) != 3 || !strings.Contains(got[2], "/21/") {
		t.Fatalf("%v", got)
	}
}

// GitHub that never answers takes no time from the shutdown times.
func TestSlowLabelsKeepNoShutdownTimeWaiting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	m := w.f.Machines[0]
	w.setClock(m, "0400")
	w.k.limits.round, w.k.limits.list = time.Hour, time.Hour
	stuck := make(chan struct{})
	w.before = func(what string) {
		if what == "GET /orgs/acme/actions/runners" {
			<-stuck
		}
	}
	w.share()
	ctx, stop := context.WithCancel(t.Context())
	over := make(chan struct{})
	go func() { w.k.run(ctx); close(over) }()
	for end := time.Now().Add(10 * time.Second); w.clockOf(m) != "0504" && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	got := w.clockOf(m)
	stop()
	close(stuck)
	<-over
	if got != "0504" {
		t.Fatalf("%s while GitHub does not answer", got)
	}
}

// many gives the world n machines that are turned off at 0430, with one runner
// each, and an Azure that takes 3 seconds for a read and one for a write.
func (w *world) many(n int) {
	w.f.Machines, w.runners = nil, nil
	for i := range n {
		m := Machine{ID: fmt.Sprint("m", i), AzureID: testAzure + fmt.Sprint("many-", i),
			Runners: []Runner{{GitHubID: int64(i + 1), Name: fmt.Sprint("many-", i), Scope: "acme", Labels: []string{"linux"}}}}
		w.f.Machines = append(w.f.Machines, m)
		w.runners = append(w.runners, gh(m.Runners[0]))
		w.setClock(m, "0430")
	}
	w.k.first = w.f
	w.before = func(what string) {
		if method, path, _ := strings.Cut(what, " "); !strings.HasPrefix(path, "/subscriptions/") {
		} else if method == http.MethodPut {
			w.advance(time.Second)
		} else {
			w.advance(3 * time.Second)
		}
	}
}

// renewFor lets the renewer run as run does: a round every 15 seconds, or at
// once when the one before took longer.
func (w *world) renewFor(d time.Duration, each func()) {
	for end := w.clock().Add(d); w.clock().Before(end); each() {
		from := w.clock()
		w.renew()
		if took := w.clock().Sub(from); took < roundEvery {
			w.advance(roundEvery - took)
		}
	}
}

// 120 machines and 7 seconds for each: every 15 minutes is just possible. One
// that is turned off soon and whose first read fails is tried again long before
// all the others had their first turn, and one that Azure always refuses keeps
// nobody waiting. No machine gets near its shutdown.
func TestManyShutdownTimes(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.many(120)
	soon, never := w.f.Machines[0], w.f.Machines[1]
	w.setClock(soon, "0310") // in under 6 minutes
	w.setClock(never, "0500")
	w.fail["GET "+schedulePath(soon)] = http.StatusServiceUnavailable
	w.fail["PUT "+schedulePath(never)] = http.StatusForbidden
	w.renew()
	delete(w.fail, "GET "+schedulePath(soon))
	w.renewFor(4*time.Minute, func() {})
	if got := w.clockOf(soon); got == "0310" {
		t.Fatalf("not tried again before its shutdown: %v", w.k.times.last[soon.AzureID])
	}
	w.renewFor(16*time.Minute, func() {})
	w.renewFor(time.Hour, func() {
		for _, m := range w.f.Machines {
			if left := nextAt(w.clockOf(m), w.clock()).Sub(w.clock()); m.ID != never.ID && (left < 90*time.Minute || left > 2*time.Hour) {
				t.Fatalf("%s at %s: off in %s", m.ID, w.clock(), left)
			}
		}
	})
}

// Whatever part of the machines Azure refuses, and with time for one in a round:
// those that fail and the others take turns.
func TestFailuresAndOthersTakeTurns(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.many(12)
	w.k.limits.renew = w.k.limits.renewOne
	for _, m := range w.f.Machines[:10] {
		w.fail["GET "+schedulePath(m)] = http.StatusServiceUnavailable
	}
	last := w.f.Machines[11]
	w.k.times.last = map[string]renewal{}
	for _, m := range w.f.Machines[:10] { // failed before, all long due
		w.k.times.last[m.AzureID] = renewal{due: t0.Add(-time.Hour), code: ShutdownFailed}
	}
	for range 2 {
		w.renew()
		w.advance(15 * time.Second)
	}
	if n := len(w.azure); n != 4 { // one that moves with 3 requests, one that fails with one
		t.Fatalf("%d requests: %v", n, w.azure)
	}
	for range 2 {
		w.renew()
		w.advance(15 * time.Second)
	}
	if w.clockOf(last) == "0430" {
		t.Fatalf("never its turn: %v", w.azure)
	}
}

// Nothing is due: the server is not asked. And what stops the renewer is told
// with the labels' round, which may have had a better answer.
func TestTheRenewerAsksForItself(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		answer func(*world)
		code   string
	}{
		"silent":      {func(w *world) { w.holds = nil }, NoAnswer},
		"no list":     {func(w *world) { w.holds.(*Holds).Holds = nil }, BadAnswer},
		"unread form": {func(w *world) { w.raw = "{}" }, BadAnswer},
		"other label": {func(w *world) { w.holds.(*Holds).HoldLabel = "other" }, HoldLabel},
		"no decision": {func(w *world) { w.holds.(*Holds).LastDecisionAt = time.Time{} }, NoDecision},
		"no file":     {func(w *world) { w.loadErr = os.ErrNotExist }, ListRefused},
		"switched":    {func(w *world) { w.f.Act = false }, RestartNeeded},
	} {
		w := newWorld(t, true)
		m := w.f.Machines[0]
		w.setClock(m, "0400")
		asked := 0
		w.before = func(what string) {
			if what == "POST /mcp" {
				asked++
			}
		}
		good := w.holds
		c.answer(w)
		w.renew()
		w.holds, w.loadErr, w.raw, w.f.Act = good, nil, "", true
		w.setHolds()
		if ok := w.k.round(t.Context()); ok || len(w.azure) != 0 || !reflect.DeepEqual(w.k.said, []Report{{"", c.code}}) {
			t.Errorf("%s: good %t, %v, %v", name, ok, w.azure, w.k.said)
		}
		if asked = 0; !w.round() || w.moves() != 1 || asked != 2 {
			t.Errorf("%s: then %d writes, asked %d times, %v", name, w.moves(), asked, w.k.said)
		}
		if asked = 0; !w.round() || asked != 1 {
			t.Errorf("%s: with nothing due asked %d times", name, asked)
		}
	}
}

// The labels' round looks at the last decision itself: also while no time is due.
func TestNoGoodRoundWithoutADecision(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	if !w.round() {
		t.Fatal(w.k.said)
	}
	w.holds.(*Holds).LastDecisionAt = time.Time{}
	if w.k.round(t.Context()) || !reflect.DeepEqual(w.k.said, []Report{{"", NoDecision}}) {
		t.Fatalf("%v", w.k.said)
	}
}

// The list changes while the second machine is read. That is no failure of it:
// the next round moves its time. One that was taken out and is back begins anew.
func TestShutdownTimesWithAChangedList(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	first, second := w.f.Machines[0], w.f.Machines[1]
	w.setClock(first, "0400")
	w.setClock(second, "0400")
	w.before = func(what string) {
		if what == "GET "+schedulePath(second) {
			w.mu.Lock()
			w.f.LeadS = 7260
			w.mu.Unlock()
		}
	}
	w.renew()
	if _, tried := w.k.times.last[second.AzureID]; tried || w.moves() != 1 {
		t.Fatalf("%d writes, %v", w.moves(), w.k.times.last)
	}
	if w.renew(); w.moves() != 2 {
		t.Fatalf("%d writes, %v", w.moves(), w.k.times.last)
	}
	all := w.f.Machines
	w.f.Machines = all[1:]
	w.renew()
	w.f.Machines = all
	w.setClock(first, "0330")
	if w.renew(); w.clockOf(first) == "0330" {
		t.Fatalf("back in the list, and not looked at: %v", w.k.times.last)
	}
}

// What the renewer hears ends a wait of "Held alone", though the labels' rounds
// hear nothing: before their decision or between it and the write.
func TestTheRenewerEndsAWait(t *testing.T) {
	t.Parallel()
	stop := func(w *world, h *Holds) { h.Holds = []Hold{holdOf(w.f.Machines[0], 1, PhaseStopSent)} }
	for name, c := range map[string]struct {
		hears func(*world, *Holds)
		back  bool
	}{
		"nothing new":       {func(*world, *Holds) {}, true},
		"a hold of another": {func(w *world, h *Holds) { h.Holds = []Hold{holdOf(w.f.Machines[1], 1, PhaseStopSent)} }, true},
		"a stop":            {stop, false},
		"a stop, and no decision": {func(w *world, h *Holds) {
			stop(w, h)
			h.LastDecisionAt = time.Time{}
		}, false},
		"our runner in the hold of another": {func(w *world, h *Holds) {
			x := holdOf(w.f.Machines[0], 1, PhaseHold)
			x.MachineID = "m9"
			h.Holds = []Hold{x}
		}, false},
		"unknown phase":             {func(w *world, h *Holds) { h.Holds = []Hold{holdOf(w.f.Machines[1], 1, "paused")} }, false},
		"other label":               {func(_ *world, h *Holds) { h.HoldLabel = "other" }, false},
		"list gone":                 {func(w *world, _ *Holds) { w.loadErr = os.ErrNotExist }, false},
		"another label in the list": {func(w *world, _ *Holds) { w.f.Machines[0].Runners[0].Labels = []string{"other"} }, false},
	} {
		for _, late := range []bool{false, true} {
			w := matured(t)
			good, labels := *w.holds.(*Holds), w.f.Machines[0].Runners[0].Labels
			hear := func() {
				w.mu.Lock()
				h := good
				h.AsOf, h.LastDecisionAt = w.now, w.now
				w.holds = &h
				c.hears(w, &h)
				w.mu.Unlock()
				w.k.times.last = nil // all are due
				w.renew()
				w.mu.Lock()
				w.holds, w.loadErr = nil, nil
				w.f.Machines[0].Runners[0].Labels = labels
				w.mu.Unlock()
			}
			if late {
				w.mu.Lock()
				w.holds = nil
				w.mu.Unlock()
				heard := false
				w.before = func(what string) {
					if what == get11 && !heard {
						heard = true
						hear()
					}
				}
			} else {
				hear()
			}
			for range 4 {
				w.k.round(t.Context())
				w.advance(15 * time.Second)
			}
			if n := len(w.puts()); c.back && n != 2 || !c.back && n != 0 {
				t.Errorf("%s, late %t: %v, %v", name, late, w.puts(), w.k.said)
			}
		}
	}
}

// The host sleeps while a new time is confirmed. That time is old when it wakes
// up, so the machine is due at once.
func TestSleepDuringAConfirmation(t *testing.T) {
	t.Parallel()
	w := newWorld(t, true)
	w.f.Machines = w.f.Machines[:1]
	m := w.f.Machines[0]
	w.now = time.Now()
	w.setHolds()
	w.setClock(m, w.now.UTC().Add(time.Hour).Format("1504"))
	reads := 0
	w.before = func(what string) {
		if what == "GET "+schedulePath(m) {
			if reads++; reads == 2 {
				w.mu.Lock()
				w.now = slept(t, w.now, 80*time.Minute)
				w.mu.Unlock()
			}
		}
	}
	w.renew()
	w.setHolds()
	if w.renew(); w.moves() != 2 {
		t.Fatalf("%d writes, %v", w.moves(), w.k.times.last)
	}
}
