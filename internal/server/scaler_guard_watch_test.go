//go:build !windows

package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// watchFixture runs the loop that renews the times and the one that reads them,
// minute by minute: a renewal every 15, a read every 5.
type watchFixture struct {
	*liveFixture
	lead   int          // minutes that the loop sets ahead
	guard  int          // guard_lead_s
	mode   string       // off, dry_run or live
	skip   map[int]bool // machines that the loop leaves alone
	dead   bool         // the loop
	blind  bool         // no reads by AgentSmith either
	minute int
}

func newWatch(t *testing.T, mode string, lead, guard int) *watchFixture {
	l := newLiveFixture(t)
	w := &watchFixture{liveFixture: l, lead: lead, guard: guard, mode: mode, skip: map[int]bool{}}
	l.renew(lead)
	w.setGuard(guard)
	return w
}

func (w *watchFixture) setGuard(guard int) {
	w.set(func(s *api.ScalerSettings) {
		w.setUp(s)
		s.GuardLeadS = guard
		switch w.mode {
		case api.ScalerOff:
			s.Mode = api.ScalerOff
		case "live":
			s.StopEnabled, s.StartEnabled = true, true
		}
	})
}

// run lets minutes pass. The machines call unless they are off, and GitHub is read.
func (w *watchFixture) run(minutes int) {
	w.t.Helper()
	for range minutes {
		if w.minute%15 == 0 && !w.dead {
			for i := range w.id {
				if !w.skip[i] {
					w.move(i, w.lead)
				}
			}
		}
		if w.minute%5 == 1 && !w.blind {
			w.look()
		}
		if w.minute%5 == 0 {
			w.e.srv.renewAppToken(w.t.Context())
		}
		w.beat()
		w.sync()
		w.e.advance(time.Minute)
		w.minute++
	}
	w.beat()
	w.sync()
}

func (w *watchFixture) look() { w.e.srv.readGuards(w.t.Context()) }

func (w *watchFixture) move(i, minutes int) {
	w.schedule(i, func(s *azureSchedule) {
		s.Enabled, s.Clock = true, w.e.now().UTC().Add(time.Duration(minutes)*time.Minute).Format("1504")
	})
}

func (w *watchFixture) failing(code string) {
	w.az.set(func() {
		if delete(w.az.fail, "schedule"); code != "" {
			w.az.fail["schedule"] = &azureError{Code: code}
		}
	})
}

func (w *watchFixture) found() []api.ScalerAlert {
	w.t.Helper()
	all, err := w.e.srv.scalerMessages(w.t.Context(), w.e.now())
	if err != nil {
		w.t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(a api.ScalerAlert) bool { return !strings.HasPrefix(a.Code, "guard_") || a.Code == "guard_watch" })
}

// says is each guard alert as "guard_ends! 1 2": critical, machines 1 and 2.
func (w *watchFixture) says() string {
	w.t.Helper()
	var out []string
	for _, a := range w.found() {
		line := a.Code
		if a.Severity == mcp.SeverityCritical {
			line += "!"
		}
		if len(a.Machines) == 0 || (len(a.Machines) == 1) != (a.MachineID != "") {
			w.t.Errorf("machines of %+v", a)
		}
		for _, m := range a.Machines {
			line += fmt.Sprintf(" %d", slices.Index(w.id, m.ID)+1)
		}
		out = append(out, line)
	}
	return strings.Join(out, ", ")
}

func (w *watchFixture) want(when, want string) {
	w.t.Helper()
	if got := w.says(); got != want {
		w.t.Errorf("%s: %q, want %q %+v", when, got, want, w.found())
	}
}

func (w *watchFixture) text(code string) string {
	w.t.Helper()
	for _, a := range w.found() {
		if a.Code == code {
			return a.Text
		}
	}
	return ""
}

func (w *watchFixture) wantText(when, code string, parts ...string) {
	w.t.Helper()
	for _, p := range parts {
		if got := w.text(code); !strings.Contains(got, p) {
			w.t.Errorf("%s: no %q in %q", when, p, got)
		}
	}
}

// note is the state on the settings card.
func (w *watchFixture) note() string {
	w.t.Helper()
	for _, a := range w.read().Alerts {
		if a.Code == "guard_watch" {
			return a.Text
		}
	}
	return ""
}

// restart is a new process on the same store.
func (w *watchFixture) restart() {
	g := &w.e.srv.scaler.watch
	g.mu.Lock()
	g.loaded, g.lost, g.seen, g.began, g.round = false, false, nil, time.Time{}, false
	g.mu.Unlock()
}

// aside sets machines aside, by index, and releases the others.
func (w *watchFixture) aside(p *store.HandsOff, which ...int) {
	w.t.Helper()
	for i := range p.Machines {
		if p.Machines[i].HandsOff && !slices.Contains(which, i) {
			w.releaseExample(p, i)
		}
	}
	for _, i := range which {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	if len(which) > 0 {
		w.publish(p)
	}
}

// owned is a fixture with the owner's inventory.
func ownedWatch(t *testing.T, lead, guard int) (*watchFixture, *store.HandsOff) {
	w := newWatch(t, "live", lead, guard)
	p := w.inventory()
	w.setGuard(guard)
	return w, &p
}

// The clock of one record: read by read.
func TestGuardWatched(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	type read struct {
		minute int
		clock  string
	}
	for name, c := range map[string]struct {
		reads []read
		still int
		found int
	}{
		"first":                             {[]read{{0, "1400"}}, 0, 0},
		"not moved":                         {[]read{{0, "1400"}, {5, "1400"}, {40, "1400"}}, 40, 0},
		"moved":                             {[]read{{0, "1400"}, {5, "1400"}, {10, "1410"}}, 0, 10},
		"a gap, the same time":              {[]read{{0, "1400"}, {60, "1400"}}, 60, 0},
		"a gap, and it passed":              {[]read{{0, "1230"}, {60, "1230"}}, 0, 60},
		"a gap, a new time":                 {[]read{{0, "1400"}, {60, "1500"}}, 0, 60},
		"it passed between two close reads": {[]read{{0, "1230"}, {28, "1230"}, {33, "1230"}}, 33, 0},
		"the clock was set back":            {[]read{{0, "1400"}, {30, "1400"}, {10, "1400"}, {20, "1400"}}, 40, 0},
	} {
		w := guardWatched{Asked: t0}
		for _, r := range c.reads {
			w = w.good(r.clock, at(r.minute))
		}
		if w.Still != time.Duration(c.still)*time.Minute || !w.Found.Equal(at(c.found)) {
			t.Errorf("%s: still %v, found %v", name, w.Still, w.Found)
		}
	}
	w := guardWatched{}.good("1400", at(0)).good("1400", at(40))
	if w.stopped() || !w.good("1400", at(40).Add(time.Second)).stopped() {
		t.Error("not moved is after more than 40 minutes")
	}
	// A schedule turned off and on again doesn't hide that it was not renewed.
	if w := w.bad(guardOff, "", t0, at(41)).good("1400", at(45)); !w.stopped() || w.Wrong != "" {
		t.Errorf("off and on again: %+v", w)
	}
}

// Reads count as failing only while somebody tries.
func TestGuardWatchedFailing(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	type try struct{ minute, began, failing int }
	for name, c := range map[string]struct {
		since int
		tries []try
	}{
		"the server was down":            {5, []try{{5, 0, 0}, {10, 0, 5}, {190, 189, 6}, {195, 189, 11}}},
		"it stood still, then a fault":   {0, []try{{60, 0, 60}, {65, 0, 65}}},
		"it stood still during a fault":  {5, []try{{5, 0, 0}, {65, 0, 60}, {70, 0, 65}}},
		"down, then a fault":             {60, []try{{60, 59, 0}, {65, 59, 5}}},
		"down, then it stood still":      {20, []try{{60, 20, 40}}},
		"a restart between two failures": {5, []try{{5, 0, 0}, {10, 9, 5}}},
	} {
		w := guardWatched{Asked: t0}.good("1800", t0)
		for _, r := range c.tries {
			w = w.bad(guardUnreadable, "unavailable", at(r.began), at(r.minute))
			if w.Failing != time.Duration(r.failing)*time.Minute || !w.FaultSince.Equal(at(c.since)) {
				t.Errorf("%s, minute %d: failing for %v since %v", name, r.minute, w.Failing, w.FaultSince)
			}
		}
	}
}

// An alarm that is up stays when nobody looked while the time passed.
func TestGuardWatchPassedUnseen(t *testing.T) {
	for want, off := range map[string][]int{"guard_ends! 1 2": nil, "guard_silent! 1 2": {0, 1}} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			w := newWatch(t, api.ScalerDryRun, 100, 4200)
			w.hub(func() { w.runner[0].Busy, w.runner[1].Busy = off == nil, off == nil })
			for _, i := range off {
				w.off(i)
			}
			w.run(32) // the last renewal at 30, so they are due at 130
			w.dead = true
			w.run(60)
			w.want("before", want)
			w.blind = true
			w.run(60)
			w.want("nobody looks", want)
			w.blind = false
			for range 12 {
				w.run(5)
				w.want(fmt.Sprintf("minute %d", w.minute), want)
			}
		})
	}
	t.Run("no alarm was up", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(32)
		w.dead, w.blind = true, true
		w.e.advance(2 * time.Hour)
		w.look()
		if got := w.note(); !strings.Contains(got, "0 of 2 renewed") || !strings.Contains(got, "2 machines watched since") {
			t.Errorf("one look can't tell, but: %q", got)
		}
	})
}

func TestGuardWatchStops(t *testing.T) {
	for _, mode := range []string{api.ScalerOff, api.ScalerDryRun, "live"} {
		for name, c := range map[string]struct {
			off  []int
			want string
			text []string
		}{
			"both on":  {nil, "guard_ends! 1 2", []string{"2 machines ("}},
			"one off":  {[]int{1}, "guard_ends! 1 2", []string{"Also not renewed: 1 machine that is off"}},
			"both off": {[]int{0, 1}, "guard_silent! 1 2", nil},
		} {
			t.Run(mode+" "+name, func(t *testing.T) {
				t.Parallel()
				w := newWatch(t, mode, 360, 19800)
				w.hub(func() { w.runner[0].Busy, w.runner[1].Busy = !slices.Contains(c.off, 0), !slices.Contains(c.off, 1) })
				for _, i := range c.off {
					w.off(i)
					w.az.power(i, vmDeallocated)
				}
				w.run(32) // the last renewal at 30
				w.want("renewed", "")
				w.dead = true
				w.run(39) // to 71: read at 71 only later
				w.want("40 minutes after it was found", "")
				w.run(6)
				w.want("at most 50 minutes after the last renewal", c.want)
				w.wantText("dead", strings.TrimRight(strings.Fields(c.want)[0], "!"), c.text...)
				w.restart()
				w.want("after a restart", c.want)
				w.failing("rate_limited")
				w.run(30)
				w.want("while reads fail", c.want)
				w.wantText("while reads fail", strings.TrimRight(strings.Fields(c.want)[0], "!"), "No read has worked since; last read at ")
				w.failing("")
				w.dead = false
				w.run(16)
				w.want("renewed again", "")
			})
		}
	}
}

// One alert for all, with the earliest time, and only those that are not renewed.
func TestGuardWatchOfTwenty(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 360, 19800)
	clock := map[string]azureSchedule{}
	w.set(func(s *api.ScalerSettings) {
		w.setUp(s)
		s.GuardLeadS, s.Machines = 19800, nil
		for i := range 20 {
			s.Machines = append(s.Machines, api.ScalerMachine{MachineID: fmt.Sprintf("m%d", i), AzureID: testVM(i)})
		}
	})
	renew := func(keep ...int) {
		for i := range 20 {
			if !slices.Contains(keep, i) {
				clock[testVM(i)] = azureSchedule{Enabled: true, Clock: w.e.now().UTC().Add(time.Duration(360-i) * time.Minute).Format("1504")}
			}
		}
		w.az.set(func() { w.az.clock = clock })
	}
	pass := func(minutes int, each func()) []api.ScalerAlert {
		for range minutes / 5 {
			each()
			w.look()
			w.e.advance(5 * time.Minute)
		}
		return w.found()
	}
	renew()
	if got := pass(60, func() { renew(7) }); len(got) != 1 || len(got[0].Machines) != 1 || got[0].Machines[0].ID != "m7" || got[0].MachineID != "m7" {
		t.Errorf("one not renewed: %+v", got)
	}
	if got := pass(10, func() { renew() }); len(got) != 0 {
		t.Errorf("all renewed: %+v", got)
	}
	due := w.e.now().Add(-5*time.Minute + (360-19)*time.Minute)
	if got := pass(50, func() {}); len(got) != 1 || got[0].Code != "guard_ends" || len(got[0].Machines) != 20 || got[0].DueAt == nil || !strings.Contains(got[0].Text, "20 machines (") ||
		!strings.Contains(got[0].Text, due.UTC().Format("15:04")+" UTC") || got[0].DueAt.Sub(due).Abs() > time.Minute {
		t.Errorf("the loop stopped, first off at %v: %+v", due, got)
	}
}

// A machine that joins, or gets another Azure id, begins anew.
func TestGuardWatchList(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 360, 19800)
	list := func(vm ...string) {
		w.set(func(s *api.ScalerSettings) {
			w.setUp(s)
			s.GuardLeadS, s.Machines = 19800, s.Machines[:len(vm)]
			for i := range vm {
				s.Machines[i].AzureID = vm[i]
			}
		})
	}
	w.run(32)
	w.dead = true
	list(testVM(0))
	w.run(30)
	list(testVM(0), testVM(1))
	w.run(20)
	w.want("the second came back at 62", "guard_ends! 1")
	list(testVM(1), testVM(0))
	w.want("other ids", "")
	list(testVM(1))
	w.run(40)
	w.want("not yet", "")
	w.run(10)
	w.want("one left", "guard_ends! 1")
}

func TestGuardWatchLittleLeft(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 360, 19800)
	w.run(32)
	w.dead = true
	w.move(0, 100) // less than half of 5½ hours, though it moved
	w.run(5)
	w.want("one is short", "guard_ends! 1")
	w.wantText("one is short", "guard_ends", "too little time is left")
	w.off(1)
	for range 9 {
		w.move(0, 100)
		w.run(5)
	}
	w.want("another cause beside it", "guard_ends! 1, guard_silent! 2")
	w.wantText("off", "guard_silent", "off now, has not moved since ")
	w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "unavailable"}} })
	w.move(0, 100)
	w.run(5)
	w.wantText("only the second is unread", "guard_silent", "last read at ")
	if got := w.text("guard_ends"); strings.Contains(got, "last read at ") {
		t.Errorf("the first was read: %q", got)
	}
}

func TestGuardWatchUnread(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		text []string
	}{
		"Azure is down": {"unavailable", []string{"can't be read", "(unavailable)", "2 machines ("}},
		"no right":      {"forbidden", []string{"does not let AgentSmith read", "right", "says nothing about the loop"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWatch(t, "live", 100, 4200)
			w.hub(func() { w.runner[0].Busy, w.runner[1].Busy = true, true })
			w.run(33) // renewed at 30, found at 31
			w.failing(c.code)
			w.run(8) // the first failure at 36
			w.want("not yet", "")
			w.run(6)
			w.want("10 minutes", "guard_unread 1 2")
			w.wantText("10 minutes", "guard_unread", c.text...)
			if strings.Contains(w.text("guard_unread"), "Repair the loop") {
				t.Error("it blames the loop")
			}
			for _, a := range w.read().Alerts {
				if a.Code == "cant_read" {
					t.Errorf("two alarms for one cause: %+v", a)
				}
			}
			w.run(33) // to 80
			w.want("49 minutes since the last renewal was found", "guard_unread 1 2")
			w.run(3)
			w.want("over 50", "guard_unread! 1 2")
			w.restart()
			w.want("after a restart", "guard_unread! 1 2")
			w.failing("")
			w.run(5)
			w.want("read again", "")
		})
	}
	t.Run("never read", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.failing("forbidden")
		w.run(12)
		w.want("11 minutes", "guard_unread 1 2")
		w.run(30)
		w.want("over 40 minutes", "guard_unread! 1 2")
	})
	t.Run("one renewal missed while reads fail", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(44)
		w.dead = true // that of 45 does not come
		w.failing("rate_limited")
		w.run(13)
		w.failing("")
		w.dead = false
		w.run(5)
		w.want("no alarm", "")
	})
	t.Run("the watch stands still", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(33)
		w.blind = true
		w.run(17)
		w.want("no read for 18 minutes", "guard_unread 1 2")
		w.wantText("no read", "guard_unread", "AgentSmith has not read")
	})
	t.Run("set aside, it stands still, then reads fail", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 0, 1)
		w.run(5)
		w.blind = true
		last := w.e.now()
		w.run(60)
		w.want("no read for an hour", "guard_unread! 1 2")
		w.blind = false
		w.failing("unavailable")
		w.run(5)
		w.want("reads fail", "guard_unread! 1 2")
		if a := w.found()[0]; a.Since == nil || a.Since.After(last) {
			t.Errorf("since %v, want no later than %v", a.Since, last)
		}
		w.run(20)
		w.want("they still fail", "guard_unread! 1 2")
	})
	t.Run("it never began", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.blind = true
		w.want("at first", "")
		w.run(16)
		w.want("after 16 minutes", "guard_unread 1 2")
		w.run(25)
		w.want("after 41 minutes", "guard_unread! 1 2")
	})
	t.Run("a long downtime", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.e.advance(3 * time.Hour)
		w.restart()
		w.want("before the first round", "")
		w.move(0, 360)
		w.move(1, 360)
		w.look()
		w.want("after it", "")
	})
	t.Run("a downtime after one failed read", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.failing("unavailable")
		w.run(4) // one failure
		w.e.advance(3 * time.Hour)
		w.restart()
		w.want("before the first round", "")
		w.look()
		w.want("the first round fails too", "")
	})
	t.Run("a downtime, and the first round fails", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.e.advance(3 * time.Hour)
		w.restart()
		w.failing("unavailable")
		w.look()
		w.want("the network comes later", "")
		w.e.advance(5 * time.Minute)
		w.look()
		w.want("5 minutes", "")
		w.e.advance(5 * time.Minute)
		w.look()
		w.want("10 minutes, and no renewal seen for long", "guard_unread! 1 2")
	})
	t.Run("a downtime while the alert is up", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.failing("unavailable")
		w.run(15)
		w.want("before", "guard_unread 1 2")
		w.e.advance(3 * time.Hour)
		w.restart()
		w.want("it stays, and gets no worse", "guard_unread 1 2")
	})
	t.Run("a downtime after a schedule was turned off", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.skip = map[int]bool{0: true}
		w.schedule(0, func(s *azureSchedule) { s.Enabled = false })
		w.run(5)
		w.want("before", "guard_missing 1")
		w.e.advance(3 * time.Hour)
		w.restart()
		w.want("before the first round", "guard_missing 1")
	})
	// The loop hangs in its first round, or in a later one: a warning still gets worse.
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("the watch hangs after failed reads, restart %v", restart), func(t *testing.T) {
			t.Parallel()
			w, p := ownedWatch(t, 360, 19800)
			w.failing("unavailable")
			w.aside(p, 1)
			w.skip[1] = true
			w.run(13)
			w.want("a warning", "guard_unread 1 2")
			w.failing("")
			w.move(0, 360)
			w.run(5)
			w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "unavailable"}} })
			w.move(1, 360)
			w.run(16)
			w.blind = true
			if restart {
				w.restart()
				w.want("just after the restart", "guard_unread 2")
			}
			w.run(60)
			w.want("an hour later", "guard_unread! 1 2")
		})
	}
	t.Run("the watch hangs, and one was never read", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.aside(p, 1)
		w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "unavailable"}} })
		w.run(17)
		w.want("a warning", "guard_unread 2")
		w.blind = true
		w.run(35) // too early for the first by itself
		w.want("over 40 minutes", "guard_unread! 1 2")
	})
	t.Run("the watch hangs after a schedule was turned off", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.skip = map[int]bool{0: true}
		w.schedule(0, func(s *azureSchedule) { s.Enabled = false })
		w.run(5)
		w.restart()
		w.want("just after the restart", "guard_missing 1")
		w.blind = true
		w.run(60)
		if got := w.says(); !strings.Contains(got, "guard_missing! 1") {
			t.Errorf("an hour later: %q", got)
		}
	})
	t.Run("the record makes no sense", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(33)
		w.exec(`UPDATE state SET value_json = '{"x": 1}' WHERE key = 'scaler_guard_watch'`)
		w.restart()
		w.want("at once", "guard_unread! 1 2")
		w.look()
		w.restart()
		w.want("also after a good read and a restart", "guard_unread! 1 2")
		w.run(18)
		w.want("a renewal was seen", "")
	})
	t.Run("the record makes no sense, and the reads fail", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(33)
		w.exec(`UPDATE state SET value_json = '{"x": 1}' WHERE key = 'scaler_guard_watch'`)
		w.restart()
		w.failing("unavailable")
		for range 4 {
			w.run(5)
			w.want(fmt.Sprintf("minute %d", w.minute), "guard_unread! 1 2")
		}
	})
	t.Run("the watch stood still, then reads fail", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 360, 19800)
		w.run(33)
		w.blind = true
		w.run(60)
		w.want("no reads", "guard_unread! 1 2")
		w.blind = false
		w.failing("unavailable")
		for range 15 {
			w.run(1)
			w.want(fmt.Sprintf("minute %d", w.minute), "guard_unread! 1 2")
		}
	})
	t.Run("the store can't be read", func(t *testing.T) {
		t.Parallel()
		w := newWatch(t, api.ScalerDryRun, 100, 4200)
		w.run(33)
		w.exec(`ALTER TABLE state RENAME TO gone`)
		w.restart()
		if got, err := w.e.srv.scalerAlerts(t.Context(), w.e.now()); err == nil {
			t.Errorf("no error, but %+v", got)
		}
	})
}

func TestGuardWatchSignIn(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 100, 4200)
	w.run(33)
	w.failing(azureCredential)
	w.run(60)
	w.want("another alert says it", "")
	w.wantAlerts("azure_sign_in")
	if got := w.note(); !strings.Contains(got, "0 of 2 renewed") || !strings.Contains(got, "Not known for 2 machines") {
		t.Errorf("settings: %q", got)
	}
	w.az.set(func() { w.az.ends = w.e.now().Add(-time.Hour) })
	w.wantAlerts("azure_sign_in") // and not the certificate as well
	w.az.starts = w.e.now().Add(time.Hour)
	if got := w.read().Alerts[0].Text; !strings.Contains(got, "It is not valid before ") {
		t.Errorf("the reason is missing: %q", got)
	}
	w.az.starts = time.Time{}
	w.failing("")
	w.az.set(func() { w.az.ends = w.e.now().Add(time.Hour) })
	w.dead = false
	w.run(16)
	w.wantAlerts("certificate")
	w.setGuard(0)
	w.wantAlerts()
	if got := w.note(); !strings.Contains(got, "none watched") {
		t.Errorf("settings without a watch: %q", got)
	}
}

func TestGuardWatchMissing(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 100, 4200)
	w.off(1)
	w.run(33)
	w.skip = map[int]bool{0: true, 1: true}
	for i := range 2 {
		w.schedule(i, func(s *azureSchedule) { s.Enabled = false })
	}
	w.run(5)
	w.want("at once", "guard_missing 1 2")
	w.failing("unavailable")
	w.run(41)
	w.want("one is on for 40 minutes", "guard_missing! 1 2")
	w.off(0)
	w.run(5)
	w.want("both off", "guard_missing 1 2")
	w.set(func(s *api.ScalerSettings) { w.setUp(s); s.GuardLeadS = 4200; s.Machines[0].AzureID = "" })
	w.want("no Azure id", "guard_missing 1 2")
	w.wantText("no Azure id", "guard_missing", "no Azure id in the settings")
}

// The loop leaves a machine that is set aside alone: only the time left counts.
func TestGuardWatchAside(t *testing.T) {
	for _, v := range []struct{ lead, guard, quiet, alarm, enough int }{
		{100, 4200, 38, 46, 120},    // an hour left
		{360, 19800, 190, 203, 360}, // 2¾ hours left
	} {
		t.Run(fmt.Sprint(v.guard), func(t *testing.T) {
			t.Parallel()
			w, p := ownedWatch(t, v.lead, v.guard)
			w.run(31)
			w.aside(p, 1)
			w.skip[1] = true
			w.run(v.quiet) // the last renewal was at 30
			w.want("not renewed, enough left", "")
			w.run(v.alarm - v.quiet)
			w.want("little left", "guard_ends! 2")
			w.wantText("little left", "guard_ends", "Set aside: ", "Whoever holds it")
			if strings.Contains(w.text("guard_ends"), "Repair the loop") {
				t.Error("it blames the loop")
			}
			w.move(1, v.enough)
			w.run(5)
			w.want("moved by hand", "")
			w.move(1, 40)
			w.run(5)
			w.want("moved by hand, not far enough", "guard_ends! 2")
			w.az.power(1, vmDeallocated)
			w.off(1)
			w.run(5)
			w.want("off", "")
		})
	}
	t.Run("on, its agent stopped", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 100, 4200)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.off(1)
		w.az.power(1, vmRunning) // its agent was stopped for the work itself
		w.run(47)
		w.want("Azure says it runs", "guard_ends! 2")
		w.az.power(1, vmStopped)
		w.run(5)
		w.want("Azure says it is stopped", "")
		w.az.set(func() { w.az.fail["read"] = &azureError{Code: "unavailable"} })
		w.move(1, 40)
		w.run(5)
		w.want("no answer for a moment", "")
		for range 9 {
			w.move(1, 40)
			w.run(5)
		}
		w.want("no answer for 40 minutes counts as on", "guard_ends! 2")
	})
	t.Run("its time passes", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 100, 4200)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.run(98) // off at 130
		w.want("just before", "guard_ends! 2")
		w.az.power(1, vmDeallocated)
		w.off(1)
		w.run(10)
		w.want("just after", "guard_ends! 2")
		w.wantText("just after", "guard_ends", "Azure has turned off ")
		w.run(40)
		w.want("later", "")
	})
	t.Run("released", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.run(120)
		w.want("set aside for two hours", "")
		w.aside(p)
		w.want("released with the old time", "")
		w.run(15)
		w.want("the loop needs a while", "")
		w.run(32)
		w.want("the loop does not take it up", "guard_ends! 2")
	})
	t.Run("set aside while its alert is up", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.skip[1] = true
		w.run(48)
		w.want("before", "guard_ends! 2")
		w.aside(p, 1)
		w.want("after", "")
	})
	t.Run("the loop stops as well", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 100, 4200)
		w.run(31)
		w.aside(p, 1)
		w.dead = true
		w.run(48)
		w.want("both", "guard_ends! 1 2")
		w.wantText("both", "guard_ends", "Repair the loop", "Set aside: ")
	})
	t.Run("the rules can't be read", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.off(1)
		w.az.power(1, vmDeallocated)
		w.run(10)
		w.exec(`UPDATE settings SET value_json = '{}' WHERE key = 'scaler_handsoff'`)
		w.run(120)
		w.want("the last known rule counts", "")
	})
	t.Run("its time can't be read", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.run(70)
		w.failing("forbidden")
		w.run(17)
		w.want("no alarm for an old renewal", "guard_unread 1 2")
		w.wantText("marked", "guard_unread", "Set aside: ")
	})
	t.Run("its time can't be read, and it is off", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.off(1)
		w.az.power(1, vmDeallocated)
		w.run(5)
		w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "forbidden"}} })
		w.run(60)
		w.want("Azure says it is off", "")
		if got := w.note(); !strings.Contains(got, "(off") || strings.Contains(got, "turns it off") {
			t.Errorf("settings: %q", got)
		}
		w.e.advance(3 * time.Hour)
		w.restart()
		w.move(0, 360)
		w.look()
		w.want("after a downtime", "")
		w.az.set(func() { w.az.fail["read"] = &azureError{Code: "unavailable"} })
		w.run(38)
		w.want("no answer for a while", "")
		w.run(10)
		w.want("nobody knows whether it is on", "guard_unread! 2")
	})
	t.Run("off through a downtime", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 100, 4200)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.off(1)
		w.az.power(1, vmDeallocated)
		w.run(50)
		w.want("little left, but off", "")
		w.e.advance(3 * time.Hour)
		w.restart()
		w.want("before the first round", "")
	})
	t.Run("off, with a schedule that is wrong", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.off(1)
		w.az.power(1, vmDeallocated)
		w.schedule(1, func(s *azureSchedule) { s.Clock = "" })
		w.run(60)
		w.want("a warning, never critical", "guard_missing 2")
	})
	t.Run("little left by the last read", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.move(1, 190) // 25 minutes more than has to be left
		w.run(5)
		w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "unavailable"}} })
		w.run(13)
		w.want("enough left", "guard_unread 2")
		w.run(10)
		w.want("too little", "guard_unread! 2")
	})
	t.Run("turned off on purpose, then unread", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.move(1, 170) // that old time is near when the reads fail
		w.run(5)
		w.schedule(1, func(s *azureSchedule) { s.Enabled = false })
		p.Machines[1].ShutdownProtected = false
		if _, err := w.e.st.ChangeHandsOff(t.Context(), *p, store.HandsOffOptions{Apply: true, WithdrawShutdown: true}, w.e.now()); err != nil {
			t.Fatal(err)
		}
		w.run(30)
		w.want("on purpose", "")
		w.az.set(func() { w.az.failVM = map[string]error{testVM(1): &azureError{Code: "unavailable"}} })
		w.run(18)
		w.want("its old time doesn't count", "guard_unread 2")
	})
	t.Run("no shutdown time", func(t *testing.T) {
		t.Parallel()
		w, p := ownedWatch(t, 360, 19800)
		w.run(31)
		w.aside(p, 1)
		w.skip[1] = true
		w.schedule(1, func(s *azureSchedule) { s.Enabled = false })
		w.run(60)
		w.want("the owner says it protects the machine", "guard_missing 2")
		p.Machines[1].ShutdownProtected = false
		if _, err := w.e.st.ChangeHandsOff(t.Context(), *p, store.HandsOffOptions{Apply: true, WithdrawShutdown: true}, w.e.now()); err != nil {
			t.Fatal(err)
		}
		w.want("and does not", "")
	})
}

// The shared views name no reason and no Azure id, and MCP no machine in its summary.
func TestGuardWatchViews(t *testing.T) {
	t.Parallel()
	w, p := ownedWatch(t, 100, 4200)
	w.run(31)
	if got := w.note(); !strings.Contains(got, "2 of 2 renewed, last read ") {
		t.Errorf("settings: %q", got)
	}
	w.aside(p, 1)
	w.dead = true
	w.run(48)
	if got := w.note(); !strings.Contains(got, "0 of 1 renewed") || !strings.Contains(got, "Set aside: ") {
		t.Errorf("settings, one set aside: %q", got)
	}
	overview := decode[api.Overview](t, w.e.mustStatus(200, "GET", "/api/ui/overview", nil))
	raw, err := json.Marshal(overview.ScalerAlerts)
	if err != nil {
		t.Fatal(err)
	}
	for _, not := range []string{"guard_watch", "maintenance", "/subscriptions/"} {
		if strings.Contains(string(raw), not) {
			t.Errorf("%q on the Overview: %s", not, raw)
		}
	}
	att, err := w.e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range att.Items {
		if it.Kind == mcp.KindScaler && it.Evidence.ScalerCode == "guard_ends" {
			if !strings.HasPrefix(it.Summary, "Shutdown time not moved on for 2 machines. Azure turns off the first at ") || it.Evidence.RunnersAffected != 2 {
				t.Errorf("MCP: %+v", it)
			}
			return
		}
	}
	t.Error("not in MCP")
}

// A job in progress on GitHub speaks against off, however silent the agent is.
func TestGuardWatchJobInProgress(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 360, 19800)
	w.run(32)
	w.dead = true
	w.job("in_progress", "build-1-a", time.Minute)
	w.off(0)
	w.run(48)
	w.want("the first has a job", "guard_ends! 1 2")
	if w.found()[0].DueAt == nil || strings.Contains(w.text("guard_ends"), "Also not renewed") {
		t.Errorf("it counts as off: %+v", w.found())
	}
}

// Its due time is long past, and nobody could read since.
func TestGuardWatchLongPast(t *testing.T) {
	t.Parallel()
	w := newWatch(t, api.ScalerDryRun, 100, 4200)
	w.hub(func() { w.runner[0].Busy, w.runner[1].Busy = true, true })
	w.run(32)
	w.dead = true
	w.run(48)
	w.failing("unavailable")
	w.run(110) // due at 130, now 190
	w.want("still up", "guard_ends! 1 2")
	w.wantText("still up", "guard_ends", "Azure was due to turn off 2 machines")
}

// Azure answers nothing at all: one alarm. A missing right on the VM is another cause.
func TestGuardWatchAllFails(t *testing.T) {
	for _, c := range []struct {
		schedule, vm string
		want         []string
	}{
		{azureUnavailable, azureUnavailable, []string{"guard_unread"}},
		{azureUnavailable, "rate_limited", []string{"guard_unread"}},
		{azureUnavailable, azureForbidden, []string{"cant_read 1", "guard_unread"}},
		{azureForbidden, azureForbidden, []string{"cant_read 1", "guard_unread"}},
		{azureForbidden, azureUnavailable, []string{"cant_read 1", "guard_unread"}},
	} {
		t.Run(c.schedule+" "+c.vm, func(t *testing.T) {
			t.Parallel()
			l := idling(t)
			l.renew(100)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
			l.az.set(func() {
				l.az.fail["schedule"], l.az.fail["read"] = &azureError{Code: c.schedule}, &azureError{Code: c.vm}
			})
			for range 14 {
				l.e.srv.readGuards(t.Context())
				l.minute()
			}
			if got := l.refusal(0, "stop"); got != "azure_unreadable "+c.vm {
				t.Fatalf("refused: %q", got)
			}
			l.wantAlerts(c.want...)
		})
	}
}
