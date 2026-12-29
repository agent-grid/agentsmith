//go:build !windows

package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// What a row of reads says about the loop that should renew the time.
func TestGuardSeen(t *testing.T) {
	day := time.Date(2030, 1, 2, 0, 0, 0, 0, time.UTC)
	type read struct {
		at    int // minutes after 00:00
		clock string
	}
	const lead = time.Hour
	for name, c := range map[string]struct {
		reads []read
		at    int
		want  string
	}{
		"first read":                          {[]read{{600, "1140"}}, 600, guardWaiting},
		"renewed":                             {[]read{{600, "1140"}, {605, "1145"}}, 605, ""},
		"renewed once, 40 minutes ago":        {[]read{{600, "1300"}, {605, "1315"}, {640, "1315"}}, 640, ""},
		"not since then":                      {[]read{{600, "1300"}, {605, "1315"}, {641, "1315"}}, 641, guardStale},
		"one renewal missed":                  {[]read{{600, "1300"}, {605, "1315"}, {620, "1315"}, {635, "1315"}}, 636, ""},
		"never renewed":                       {[]read{{600, "1500"}, {620, "1500"}, {641, "1500"}}, 641, guardStale},
		"too little left":                     {[]read{{600, "1050"}, {605, "1100"}}, 605, guardShort},
		"just enough left":                    {[]read{{600, "1050"}, {605, "1105"}}, 605, ""},
		"passes during the checks":            {[]read{{600, "1050"}, {605, "1105"}}, 606, guardShort},
		"due after midnight":                  {[]read{{1330, "2350"}, {1335, "0005"}}, 1335, ""},
		"read after midnight":                 {[]read{{1435, "0130"}, {1445, "0145"}}, 1445, ""},
		"passed, and is due again tomorrow":   {[]read{{600, "1030"}, {605, "1035"}, {636, "1035"}}, 636, guardStale},
		"passed, then renewed":                {[]read{{600, "1030"}, {605, "1035"}, {636, "1035"}, {641, "1300"}}, 641, guardWaiting},
		"moved back":                          {[]read{{600, "1300"}, {605, "1315"}, {610, "1200"}}, 610, guardWaiting},
		"moved back, then renewed":            {[]read{{600, "1300"}, {605, "1315"}, {610, "1200"}, {625, "1215"}}, 625, ""},
		"moved back to before now":            {[]read{{600, "1300"}, {605, "1315"}, {610, "0900"}}, 610, guardWaiting},
		"longer lead":                         {[]read{{600, "1140"}, {605, "1605"}}, 605, ""},
		"clock set back":                      {[]read{{600, "1300"}, {605, "1315"}, {500, "1330"}}, 500, guardWaiting},
		"nobody looked for 41 minutes":        {[]read{{600, "1300"}, {605, "1315"}, {646, "1400"}}, 646, guardWaiting},
		"clock set back after the last read":  {[]read{{600, "1300"}, {605, "1315"}}, 500, guardWaiting},
		"read again at once, nothing changed": {[]read{{600, "1300"}, {605, "1315"}, {605, "1315"}}, 605, ""},
	} {
		var g guardSeen
		for _, r := range c.reads {
			g = g.next(r.clock, day.Add(time.Duration(r.at)*time.Minute))
		}
		got := g.why(day.Add(time.Duration(c.at)*time.Minute), lead)
		if got != c.want {
			t.Errorf("%s: %q, want %q (%+v)", name, got, c.want, g)
		}
	}
}

// time.Now carries a monotonic reading, with which a clock that was set back, or
// a host that slept, would not be seen.
func TestGuardWallClock(t *testing.T) {
	g := guardSeen{}.next("1200", time.Now())
	if g = g.next("1200", time.Now()); g.Read != g.Read.Round(0) || g.Since != g.Since.Round(0) {
		t.Errorf("monotonic: %v, %v", g.Read, g.Since)
	}
}

// guarded is waiting with the guard on, and a loop that renewed both machines'
// times a moment ago.
func guarded(t *testing.T) *liveFixture {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
	l.renew(100)
	l.e.srv.readGuards(t.Context())
	l.e.advance(5 * time.Minute)
	l.renew(100)
	return l
}

// renew is one round of the loop: both times are so many minutes ahead.
func (l *liveFixture) renew(minutes int) {
	at := azureSchedule{Enabled: true, Clock: l.e.now().UTC().Add(time.Duration(minutes) * time.Minute).Format("1504")}
	l.az.set(func() { l.az.clock = map[string]azureSchedule{testVM(0): at, testVM(1): at} })
}

func (l *liveFixture) schedule(i int, f func(*azureSchedule)) {
	l.az.set(func() { x := l.az.clock[testVM(i)]; f(&x); l.az.clock[testVM(i)] = x })
}

func TestGuardedStart(t *testing.T) {
	l := guarded(t)
	l.minute()
	l.wantSent("start 1")
	if l.refusal(0, "start") != "" {
		t.Error("refused")
	}
}

// Whatever is wrong is the reason, on the machine it is about; the other one
// gets its turn.
func TestGuardRefusesAStart(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*liveFixture)
		want   string
	}{
		"no right": {func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden", Definite: true} })
		}, "guard_unreadable forbidden"},
		"throttled": {func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "rate_limited", Definite: true} })
		}, "guard_unreadable rate_limited"},
		"no schedule": {func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "not_found", Definite: true} })
		}, "guard_off"},
		"turned off":    {func(l *liveFixture) { l.schedule(0, func(s *azureSchedule) { s.Enabled = false }) }, "guard_off"},
		"of another VM": {func(l *liveFixture) { l.schedule(0, func(s *azureSchedule) { s.Clock = "" }) }, "guard_wrong"},
		"little left":   {func(l *liveFixture) { l.renew(200); l.e.srv.readGuards(l.t.Context()); l.e.advance(141 * time.Minute) }, "guard_short"},
		"moved back":    {func(l *liveFixture) { l.renew(70) }, "guard_waiting"},
		"never seen":    {func(l *liveFixture) { l.e.srv.scaler.guard = guardState{loaded: true, seen: map[string]guardSeen{}} }, "guard_waiting"},
		"loop is dead": {func(l *liveFixture) {
			l.renew(300)
			for range 9 {
				l.e.srv.readGuards(l.t.Context())
				l.e.advance(5 * time.Minute)
			}
		}, "guard_stale"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := guarded(t)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
			c.change(l)
			l.e.srv.renewAppToken(t.Context())
			l.minute()
			l.wantSent()
			why := l.e.srv.scaler.refused[refusedKey{l.id[0], false}].why
			if got := why.Reason + " " + why.Detail; got != c.want && got != c.want+" " {
				t.Errorf("refused %q, want %q", got, c.want)
			}
		})
	}
	l := guarded(t)
	l.schedule(0, func(s *azureSchedule) { s.Enabled = false })
	l.minute()
	l.minute()
	l.wantSent("start 2")
}

// lateSignIn is Azure whose sign-in takes a while, before the one request goes out.
type lateSignIn struct {
	*fakePower
	pass func()
}

func (p lateSignIn) StartOnce(ctx context.Context, id, request string, look func() bool) azureStop {
	p.pass()
	return p.fakePower.StartOnce(ctx, id, request, look)
}

// The time can run out while the row is written, and with the one request of an
// enrolled machine also while the sign-in is renewed.
func TestGuardDuringTheChecks(t *testing.T) {
	for _, c := range []struct {
		name             string
		enrolled, signIn bool
	}{{"row", false, false}, {"row of an enrolled machine", true, false}, {"sign-in", true, true}} {
		t.Run(c.name, func(t *testing.T) {
			l := guarded(t)
			if c.enrolled {
				l.inventory()
			}
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
			// An hour and 2 seconds are left at the last look; then 3 pass. The next
			// minute() passes first.
			l.renew(80)
			l.e.srv.readGuards(t.Context())
			l.e.advance(5 * time.Minute)
			l.renew(80)
			l.e.srv.readGuards(t.Context())
			due := l.e.now().UTC().Add(80 * time.Minute).Truncate(time.Minute)
			l.e.advance(due.Sub(l.e.now()) - time.Hour - 61*time.Second - 2*time.Second)
			l.e.srv.renewAppToken(t.Context())
			passed := 0
			pass := func() { passed++; l.e.advance(3 * time.Second) }
			if c.signIn {
				l.e.srv.scaler.power = nil
				l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return lateSignIn{l.az, pass}, nil }
			} else {
				l.e.srv.scaler.written = pass
			}
			l.minute()
			if passed != 1 {
				t.Fatalf("got there %d times", passed)
			}
			l.wantSent()
			if c.enrolled { // the request is over, so the machine is free, and the next decision names the guard
				if a := l.auto(); len(a) != 1 || a[0].EndedAt == nil {
					t.Errorf("rows %+v", a)
				}
				l.minute()
				l.wantSent()
			}
			if got := l.e.srv.scaler.refused[refusedKey{l.id[0], false}].why.Reason; got != guardShort {
				t.Errorf("refused %q", got)
			}
		})
	}
}

// Every way to start a machine is behind the guard. Only scaler_azure.go may
// use azurepower (TestBurstOneWayOut), so what starts one is a method of
// machinePower. This fails when there is a new method, a call anywhere else, or
// a call without the last look before it.
func TestGuardOnEveryStart(t *testing.T) {
	var methods []string
	for m := range reflect.TypeFor[machinePower]().Methods() {
		methods = append(methods, m.Name)
	}
	if want := []string{"CertExpires", "CertStarts", "DeallocateOnce", "Operation", "Read", "Schedule", "Start", "StartOnce"}; !slices.Equal(methods, want) {
		t.Errorf("machinePower has %q, want %q: one that starts a machine belongs behind startGuard and into starts below", methods, want)
	}
	starts := map[string]int{"Start": 3, "StartOnce": 4} // their number of arguments
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		set := token.NewFileSet()
		f, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			read, looked := false, false // by guard, so far in this function
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if on, ok := sel.X.(*ast.Ident); ok && on.Name == "guard" {
					read, looked = read || sel.Sel.Name == "check", looked || sel.Sel.Name == "expired"
				}
				if args, ok := starts[sel.Sel.Name]; ok && len(call.Args) == args {
					found[sel.Sel.Name]++
					if fn.Name.Name != "sendAction" || !read || !looked {
						t.Errorf("%s: %s starts a machine without the guard", set.Position(call.Pos()), fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	if len(found) != len(starts) {
		t.Errorf("found %v: the test no longer sees the calls", found)
	}
}

// Both ways refuse on the first look too.
func TestGuardOnAnEnrolledMachine(t *testing.T) {
	l := guarded(t)
	l.inventory()
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
	l.schedule(0, func(s *azureSchedule) { s.Enabled = false })
	l.minute()
	l.wantSent()
	if got := l.e.srv.scaler.refused[refusedKey{l.id[0], false}].why.Reason; got != guardOff {
		t.Errorf("refused %q", got)
	}
}

// Every retry looks again. One that can't read is no answer; one that finds the
// guard gone gives the start up.
func TestGuardOnRetry(t *testing.T) {
	l := guarded(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	l.wantSent("start 1")
	l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "unavailable", Definite: true} })
	l.minute()
	l.minute()
	l.wantSent("start 1")
	if a := l.auto(); len(a) != 1 || a[0].EndedAt != nil {
		t.Fatalf("rows %+v", a)
	}
	l.az.set(func() { delete(l.az.fail, "schedule") })
	l.schedule(0, func(s *azureSchedule) { s.Enabled = false })
	l.minute()
	l.wantSent("start 1")
	if a := l.auto(); a[0].Ended != "dropped" || a[0].Error != guardOff {
		t.Fatalf("rows %+v", a)
	}
}

// What was seen outlives the server, but not for longer than it proves.
func TestGuardAfterARestart(t *testing.T) {
	for minutes, want := range map[int]string{10: "", 50: guardWaiting} {
		l := guarded(t)
		l.e.srv.readGuards(t.Context())
		srv := l.restart()
		l.e.advance(time.Duration(minutes) * time.Minute)
		if why, _ := srv.newStartGuard(l.az, testVM(0), api.ScalerSettings{GuardLeadS: 2700}).check(t.Context()); why != want {
			t.Errorf("after %d minutes: %q, want %q", minutes, why, want)
		}
	}
}

// A machine that left the list is forgotten, and without the setting or with
// mode off nothing is read.
func TestGuardReads(t *testing.T) {
	l := guarded(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
	for range 9 {
		l.e.srv.readGuards(t.Context())
		l.e.advance(5 * time.Minute)
	}
	l.e.srv.readGuards(t.Context())
	if n := len(l.e.srv.scaler.guard.seen); n != 1 {
		t.Errorf("%d machines are remembered", n)
	}
	read := l.e.srv.scaler.guard.seen[strings.ToLower(testVM(0))].Read
	l.e.advance(time.Minute)
	for _, f := range []func(*api.ScalerSettings){
		func(s *api.ScalerSettings) { s.GuardLeadS = 0 },
		func(s *api.ScalerSettings) {
			s.GuardLeadS, s.Mode, s.StartEnabled, s.StopEnabled = 3600, "off", false, false
		},
	} {
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); f(s) })
		l.e.srv.readGuards(t.Context())
		if got := l.e.srv.scaler.guard.seen[strings.ToLower(testVM(0))].Read; !got.Equal(read) {
			t.Error("asked Azure")
		}
	}
}

// The setting that a start was checked with is the one it is sent with.
func TestGuardSetDuringAStart(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Machines = s.Machines[:1] })
	l.renew(100)
	changed := false
	l.e.srv.scaler.checking = func(locked bool) {
		if locked && !changed {
			changed = true
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
		}
	}
	l.minute()
	l.wantSent()
	if got := l.e.srv.scaler.refused[refusedKey{l.id[0], false}].why.Reason; !changed || got != refusedOff {
		t.Errorf("changed %v, refused %q", changed, got)
	}
}

// A machine that is added while starts are on is refused once, watched, and
// taken when its time was renewed.
func TestGuardAddsAMachine(t *testing.T) {
	l := guarded(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS, s.Machines = 3600, s.Machines[:1] })
	l.e.srv.scaler.guard = guardState{}
	l.exec(`DELETE FROM state WHERE key = 'scaler_guard'`)
	l.e.srv.readGuards(t.Context())
	l.e.advance(5 * time.Minute)
	l.renew(100)
	l.e.srv.readGuards(t.Context())
	both := `{"scaler":{"machines":[{"machine_id":"` + l.id[0] + `","azure_id":"` + testVM(0) + `"},{"machine_id":"` + l.id[1] + `","azure_id":"` + testVM(1) + `"}]},"password":"` + testPassword + `"}`
	if got := string(l.e.mustStatus(409, "PATCH", "/api/ui/settings", both)); !strings.Contains(got, "waiting to see") {
		t.Fatal(got)
	}
	for i := range 4 {
		l.e.advance(5 * time.Minute)
		if i == 2 {
			l.renew(100)
		}
		l.e.srv.readGuards(t.Context())
	}
	l.e.mustStatus(200, "PATCH", "/api/ui/settings", both)
}

func TestGuardGate(t *testing.T) {
	l := guarded(t)
	l.set(func(s *api.ScalerSettings) { l.setUp(s); s.GuardLeadS = 3600 })
	patch := func(want int, scaler, password string) string {
		t.Helper()
		return string(l.e.mustStatus(want, "PATCH", "/api/ui/settings", `{"scaler":`+scaler+`,"password":"`+password+`"}`))
	}
	for _, c := range []struct {
		f    func()
		want string
	}{
		{func() { l.schedule(1, func(s *azureSchedule) { s.Enabled = false }) }, "turned off"},
		{func() { l.renew(100) }, "waiting to see"},
		{func() { l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden", Definite: true} }) }, "(forbidden)"},
	} {
		c.f()
		if got := patch(409, `{"start_enabled":true}`, testPassword); !strings.Contains(got, `"scaler_guard"`) || !strings.Contains(got, c.want) {
			t.Errorf("%s, want %q", got, c.want)
		}
	}
	patch(200, `{"stop_enabled":true}`, testPassword) // a stop needs no guard
	l.az.set(func() { delete(l.az.fail, "schedule") })
	l.e.advance(5 * time.Minute)
	l.renew(100)
	patch(200, `{"start_enabled":true}`, testPassword)
	// Less of a guard needs the password, more does not.
	patch(200, `{"guard_lead_s":4000}`, "")
	patch(401, `{"guard_lead_s":3600}`, "")
	patch(401, `{"guard_lead_s":0}`, "")
	patch(200, `{"guard_lead_s":0}`, testPassword)
	// So does holding more machines at once, and fewer does not.
	patch(401, `{"max_held":2}`, "")
	patch(200, `{"max_held":2}`, testPassword)
	patch(200, `{"max_held":1}`, "")
}

// What is said of a machine that is on: 1 is busy, 2 is off.
func TestGuardAlerts(t *testing.T) {
	for name, c := range map[string]struct {
		minutes int // since the last renewal, read every 5
		change  func(*liveFixture)
		want    []string
	}{
		"renewed":                     {0, nil, nil},
		"one renewal missed":          {30, nil, nil},
		"loop is dead":                {45, nil, []string{"guard_ends"}},
		"no schedule":                 {0, func(l *liveFixture) { l.schedule(0, func(s *azureSchedule) { s.Enabled = false }) }, []string{"guard_missing 1"}},
		"of another VM":               {0, func(l *liveFixture) { l.schedule(0, func(s *azureSchedule) { s.Clock = "" }) }, []string{"guard_missing 1"}},
		"that of the one that is off": {0, func(l *liveFixture) { l.schedule(1, func(s *azureSchedule) { s.Enabled = false }) }, []string{"guard_missing 2"}},
		"unreadable once":             {0, func(l *liveFixture) { l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden"} }) }, nil},
		"unreadable for 10 minutes": {0, func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden"} })
			l.e.srv.readGuards(l.t.Context())
			l.e.advance(10 * time.Minute)
		}, []string{"guard_unread"}},
		"unreadable for longer than a renewal may take": {0, func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden"} })
			for range 7 {
				l.e.srv.readGuards(l.t.Context())
				l.e.advance(5 * time.Minute)
			}
		}, []string{"guard_unread"}},
		"dead, then unreadable": {45, func(l *liveFixture) {
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden"} })
		}, []string{"guard_ends"}},
		"moved back, more than half left": {0, func(l *liveFixture) { l.renew(40) }, nil},
		"setting is 0":                    {45, func(l *liveFixture) { l.set(l.liveSet) }, nil},
		"moved back, little left":         {0, func(l *liveFixture) { l.renew(29) }, []string{"guard_ends 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
			l.off(1)
			l.hub(func() { l.runner[0].Busy = true })
			l.renew(300)
			l.e.srv.readGuards(t.Context())
			l.e.advance(5 * time.Minute)
			l.renew(300)
			l.e.srv.readGuards(t.Context())
			for range c.minutes / 5 {
				l.e.advance(5 * time.Minute)
				l.e.srv.readGuards(t.Context())
			}
			if c.change != nil {
				c.change(l)
			}
			l.e.srv.readGuards(t.Context())
			l.e.srv.renewAppToken(t.Context())
			l.minute()
			l.wantAlerts(c.want...)
		})
	}
}

// Several machines are one alert, with the earliest time, and it goes away
// when they are renewed again.
func TestGuardAlertsOfSeveral(t *testing.T) {
	t.Parallel()
	l := newLiveFixture(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
	l.hub(func() { l.runner[0].Busy, l.runner[1].Busy = true, true })
	look := func(minutes ...int) {
		t.Helper()
		for i, m := range minutes {
			at := l.e.now().Add(time.Duration(m) * time.Minute).UTC().Format("1504")
			l.schedule(i, func(s *azureSchedule) { s.Clock = at })
		}
		l.e.srv.readGuards(t.Context())
		l.e.advance(5 * time.Minute)
	}
	l.renew(300)
	look(300, 200)
	look(300, 200)
	due := l.e.now().Add(195 * time.Minute).UTC().Format("15:04")
	for range 9 {
		look()
	}
	l.e.srv.renewAppToken(t.Context())
	l.minute()
	l.wantAlerts("guard_ends")
	alerts, err := l.e.srv.scalerMessages(t.Context(), l.e.now())
	if err != nil || len(alerts) != 2 || !strings.Contains(alerts[0].Text, "2 machines (") || !strings.Contains(alerts[0].Text, due+" UTC") {
		t.Errorf("want 2 machines and %s: %v %v", due, alerts, err)
	}
	look(300, 300)
	l.minute()
	l.wantAlerts()
}

// A loop that renews every 15 minutes is no alert, whichever of our own reads
// fail, and with one renewal missed. One that stops is one in time.
func TestGuardAlertsAfterAPause(t *testing.T) {
	for name, c := range map[string]struct {
		blind  [2]int // minutes from and to which no read works
		missed int    // the renewal at this minute does not come
		last   int    // the last renewal
		want   bool   // some guard_ends, with 30 minutes to go at least
	}{
		"all is well":               {[2]int{}, 0, 240, false},
		"reads fail for 30 minutes": {[2]int{35, 65}, 0, 240, false},
		"reads fail for 35 minutes": {[2]int{35, 70}, 0, 240, false},
		"one renewal missed":        {[2]int{}, 64, 240, false},
		"the loop stops":            {[2]int{}, 0, 64, true},
		"it stops while reads fail": {[2]int{60, 90}, 0, 64, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
			l.off(1)
			l.hub(func() { l.runner[0].Busy = true })
			l.renew(100)
			due, found := 100, -1
			for minute := range 160 {
				if minute%15 == 4 && minute != c.missed && minute <= c.last {
					l.renew(100)
					due = minute + 100
				}
				if minute%5 == 0 {
					l.az.set(func() {
						delete(l.az.fail, "schedule")
						if minute >= c.blind[0] && minute < c.blind[1] {
							l.az.fail["schedule"] = &azureError{Code: "throttled"}
						}
					})
					l.e.srv.readGuards(t.Context())
				}
				l.e.srv.renewAppToken(t.Context())
				// Keep the last heartbeat at the usual time before the
				// decision. Nothing here observes the two earlier beats.
				l.e.advance(time.Minute)
				l.beat()
				l.e.advance(time.Second)
				l.sync()
				l.sample()
				l.e.srv.Wait()
				l.look()
				// Only the scaler's own list. The Overview and MCP take most of the
				// time, so alerts compares all three only every 20 minutes, also
				// while the reads fail, and at the end.
				if minute%20 == 0 {
					l.alerts()
				}
				messages, err := l.e.srv.scalerMessages(t.Context(), l.e.now())
				if err != nil {
					t.Fatal(err)
				}
				if slices.ContainsFunc(messages, func(a api.ScalerAlert) bool { return a.Code == "guard_ends" }) {
					found = minute
					break
				}
			}
			if alerts := l.alerts(); slices.Contains(alerts, "guard_ends") != (found >= 0) {
				t.Errorf("alerts %q, guard_ends at minute %d", alerts, found)
			}
			if (found >= 0) != c.want || c.want && due-found < 30 {
				t.Errorf("guard_ends at minute %d, off at %d", found, due)
			}
		})
	}
}

// Nobody looked for long, as when the dashboard was off: what was seen before
// says nothing of now.
func TestGuardAlertsOldRead(t *testing.T) {
	t.Parallel()
	l := newLiveFixture(t)
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
	l.off(1)
	l.hub(func() { l.runner[0].Busy = true })
	l.renew(300)
	for range 10 {
		l.e.srv.readGuards(t.Context())
		l.e.advance(5 * time.Minute)
	}
	l.e.srv.renewAppToken(t.Context())
	l.minute()
	l.wantAlerts("guard_ends")
	l.e.advance(guardMoved)
	l.e.srv.renewAppToken(t.Context())
	l.minute()
	l.wantAlerts("guard_ends") // an alert that is up stays until a read shows a new time
	l.renew(100)
	l.e.srv.readGuards(t.Context())
	l.wantAlerts()
}

// A record is forgotten while its machine is not listed, and without guard_lead_s.
func TestGuardForgetsRecords(t *testing.T) {
	t.Parallel()
	l := guarded(t)
	l.e.srv.readGuards(t.Context())
	records := func() int {
		var seen map[string]guardWatched
		if _, err := l.e.st.GetState(t.Context(), stateGuardWatch, &seen); err != nil {
			t.Fatal(err)
		}
		return len(seen)
	}
	if records() != 2 {
		t.Fatalf("%d records, want 2", records())
	}
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600; s.Machines = s.Machines[:1] })
	l.e.srv.readGuards(t.Context())
	if records() != 1 {
		t.Errorf("%d records with one machine listed", records())
	}
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 0 })
	l.e.srv.readGuards(t.Context())
	if records() != 0 {
		t.Errorf("%d records with the guard off", records())
	}
}

// One that the owner set aside does not keep starts off for the others. Given
// back, it needs its guard again.
func TestGuardGateHandsOff(t *testing.T) {
	l := guarded(t)
	p := l.inventory()
	switchOff := func() {
		t.Helper()
		l.set(func(s *api.ScalerSettings) {
			l.setUp(s)
			s.StopEnabled, s.StartEnabled, s.GuardLeadS = false, false, 3600
		})
	}
	turnOn := func(want int) {
		t.Helper()
		l.e.mustStatus(want, "PATCH", "/api/ui/settings", `{"scaler":{"start_enabled":true},"password":"`+testPassword+`"}`)
	}
	l.schedule(1, func(s *azureSchedule) { s.Enabled = false })
	switchOff()
	turnOn(409)
	p.Machines[1].HandsOff, p.Machines[1].Reason = true, "maintenance"
	l.publish(&p)
	turnOn(200)
	switchOff()
	l.releaseExample(&p, 1)
	turnOn(409)
	// The first exclusion has ended. A new one needs a fresh proof.
	m := &p.Machines[1]
	m.HandsOff, m.Reason = true, "maintenance"
	_, digest := ownerExample(9)
	if _, err := l.e.st.SetHandsOff(t.Context(), p, false, l.e.now(), store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest}); err != nil {
		t.Fatal(err)
	}
	l.schedule(0, func(s *azureSchedule) { s.Enabled = false })
	turnOn(409) // the others still need theirs
}

// The owner's loop leaves out one that is set aside, so only the time left counts.
func TestGuardAlertsHandsOff(t *testing.T) {
	l := newLiveFixture(t)
	p := l.inventory()
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
	l.hub(func() { l.runner[0].Busy, l.runner[1].Busy = true, true })
	l.renew(300)
	l.schedule(0, func(s *azureSchedule) { s.Enabled = false })
	l.schedule(1, func(s *azureSchedule) { s.Enabled = false })
	guards := func() (out []string) {
		l.e.srv.readGuards(t.Context())
		l.e.srv.renewAppToken(t.Context())
		l.minute()
		for _, a := range l.read().Alerts { // among notes about the inventory
			if strings.HasPrefix(a.Code, "guard_") && a.Code != "guard_watch" {
				out = append(out, strings.TrimSpace(a.Code+" "+map[string]string{l.id[0]: "1", l.id[1]: "2"}[a.MachineID]))
			}
		}
		return out
	}
	if got := guards(); !slices.Equal(got, []string{"guard_missing"}) {
		t.Errorf("both: %q", got)
	}
	p.Machines[1].HandsOff, p.Machines[1].Reason = true, "maintenance"
	l.publish(&p)
	if got := guards(); !slices.Equal(got, []string{"guard_missing"}) {
		t.Errorf("one set aside, and the owner says its time protects it: %q", got)
	}
	l.renew(20)
	if got := guards(); !slices.Equal(got, []string{"guard_ends"}) {
		t.Errorf("little time left, one set aside: %q", got)
	}
	l.exec(`UPDATE settings SET value_json = '{}' WHERE key = 'scaler_handsoff'`)
	if got := guards(); !slices.Equal(got, []string{"guard_ends"}) {
		t.Errorf("the owner's rules can't be read: %q", got)
	}
}
