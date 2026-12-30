//go:build !windows

package server

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// alerts is what needs a person, as "code 1" with the machine's number. The
// Overview and MCP say the same.
func (l *liveFixture) alerts() []string {
	l.t.Helper()
	out := []string{}
	for _, a := range l.read().Alerts {
		if a.Code == "guard_watch" {
			continue // on the settings card only
		}
		out = append(out, strings.TrimSpace(a.Code+" "+map[string]string{l.id[0]: "1", l.id[1]: "2"}[a.MachineID]))
		if a.Text == "" || a.Severity == "" || (a.MachineID != "") != (a.Machine != "") {
			l.t.Errorf("alert %+v", a)
		}
	}
	att, err := l.e.srv.attention(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	n := 0
	for _, it := range att.Items {
		if it.Kind == mcp.KindScaler {
			n++
		}
	}
	ov := decode[api.Overview](l.t, l.e.mustStatus(200, "GET", "/api/ui/overview", nil))
	if n != len(out) || len(ov.ScalerAlerts) != len(out) {
		l.t.Errorf("%d in MCP and %d on the Overview, want %d", n, len(ov.ScalerAlerts), len(out))
	}
	slices.Sort(out)
	return out
}

// warnings is the alerts on the settings card, without the note on the watch.
func (l *liveFixture) warnings() []api.ScalerAlert {
	l.t.Helper()
	return slices.DeleteFunc(l.read().Alerts, func(a api.ScalerAlert) bool { return a.Code == "guard_watch" })
}

func (l *liveFixture) wantAlerts(want ...string) {
	l.t.Helper()
	if got := l.alerts(); !slices.Equal(got, want) {
		l.t.Errorf("alerts %q, want %q", got, want)
	}
}

func TestScalerAlerts(t *testing.T) {
	fail := func(call, code string) func(*liveFixture) {
		return func(l *liveFixture) {
			l.az.set(func() { l.az.fail[call] = &azureError{Code: code, Definite: true} })
		}
	}
	for name, c := range map[string]struct {
		start   func(*testing.T) *liveFixture
		change  func(*liveFixture)
		minutes int
		want    []string
	}{
		"all is well":      {waiting, func(*liveFixture) {}, 2, nil},
		"start failed":     {waiting, fail("start", "forbidden"), 2, []string{"no_effect 1", "no_effect 2"}},
		"stop failed":      {idling, fail("deallocate", "forbidden"), 3, []string{"no_effect 1"}},
		"sign-in refused":  {waiting, fail("read", azureCredential), 2, []string{"azure_sign_in"}},
		"Azure unreadable": {idling, fail("read", "forbidden"), 14, []string{"cant_read 1"}},
		"not at once":      {idling, fail("read", "forbidden"), 5, nil},
		"no tag":           {idling, func(l *liveFixture) { l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmRunning} }) }, 14, []string{"cant_read 1"}},
		"no guard": {waiting, func(l *liveFixture) {
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.GuardLeadS = 3600 })
			l.az.set(func() { l.az.fail["schedule"] = &azureError{Code: "forbidden", Definite: true} })
			l.e.srv.readGuards(l.t.Context()) // the loop has begun
		}, 14, []string{"guard_unread"}},
		"never idle":       {waiting, func(l *liveFixture) { l.on(1); l.down[1] = true; l.az.power(1, vmRunning) }, 15, []string{"cant_read 2", "start_slow 1"}},
		"limit":            {waiting, func(l *liveFixture) { l.limit(0.001) }, 2, []string{"limit_reached"}},
		"certificate ends": {waiting, func(l *liveFixture) { l.az.set(func() { l.az.ends = l.e.now().Add(13 * 24 * time.Hour) }) }, 1, []string{"certificate"}},
		"files unusable": {waiting, func(l *liveFixture) {
			l.e.srv.scaler.power = nil
			l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return nil, errors.New("azurepower: key_file: not found") }
		}, 1, []string{"azure_sign_in"}},
		"stopping for long": {idling, func(l *liveFixture) {
			l.az.set(func() { l.az.quiet = true })
			l.untilSent("deallocate 1")
			l.az.power(0, vmStopping)
		}, 16, []string{"stop_slow 1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := c.start(t)
			c.change(l)
			for range c.minutes {
				l.minute()
			}
			l.wantAlerts(c.want...)
		})
	}
}

func TestScalerLastOnBudget(t *testing.T) {
	l := newLiveFixture(t)
	l.e.srv.Zone = halfPast
	// Leave 30 seconds before midnight after twelve passes of 61 seconds each.
	// The jump there is always over a day: the App token of the start is then
	// due, whatever the time of day. After a jump of under 55 minutes it was not
	// yet, and expired during the passes, which no token loop runs beside here.
	now := l.e.now().UTC()
	until := 12*61*time.Second + 30*time.Second
	midnight := dayAfter(now)
	l.e.advance(midnight.Sub(now) - until)
	l.e.srv.renewAppToken(t.Context())
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m", "keep-off"} })
	l.job("completed", "", time.Hour)
	l.prices(0.125, 0.875)
	l.limit(1.05) // both fit for an hour again at midnight
	for range 12 {
		l.minute()
	}
	l.wantSent()
	l.wantAlerts("last_on_budget 1")
	if got := l.refusal(0, "stop"); got != "last_on max_usd" {
		t.Errorf("refusal %q", got)
	}
	const requires = "acme/web: linux, self-hosted, size-s"
	for _, a := range l.warnings() {
		if a.DayStart == nil || !a.DayStart.Equal(midnight.Add(-24*time.Hour)) {
			t.Errorf("budget day %v", a.DayStart)
		}
		if a.Severity != mcp.SeverityWarning || a.Machine != "build-1" || a.Requires != requires || a.USDPerHour == nil || *a.USDPerHour != 0.125 {
			t.Errorf("alert %+v", a)
		}
		for _, part := range []string{requires, "0.125 USD per hour", "daily limit", "another machine", "reset at 00:30 UTC+5:30"} {
			if !strings.Contains(a.Text, part) {
				t.Errorf("missing %q in %q", part, a.Text)
			}
		}
	}
	att, err := l.e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(att.Items, func(it mcp.AttentionItem) bool {
		return it.Kind == mcp.KindScaler && it.Evidence.ScalerCode == "last_on_budget" &&
			it.Subject.Repo == "acme/web" && slices.Equal(it.Subject.Labels, []string{"linux", "self-hosted", "size-s"}) &&
			!strings.Contains(it.Summary, "acme") && !strings.Contains(it.Summary, "size-s") && strings.Contains(it.Summary, "0.125 USD") &&
			strings.HasSuffix(it.Summary, "Reset at 00:30 UTC+5:30.")
	}) {
		t.Error("missing budget item with the requirement in the MCP subject")
	}
	l.quiet(midnight.Sub(l.e.now()))
	l.wantAlerts() // yesterday's decision, before the first new one
	l.minute()
	l.wantSent("deallocate 1")
	l.wantAlerts()
}

func TestScalerLastOnBudgetOtherCapacity(t *testing.T) {
	l := idling(t)
	l.job("completed", "", time.Hour)
	l.limit(0.001)
	l.untilSent("deallocate 1") // 2 stays on and serves the same labels
	l.wantAlerts()
}

func TestScalerLastOnBudgetDisconnect(t *testing.T) {
	l := newLiveFixture(t)
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m"} })
	l.job("completed", "", time.Hour)
	l.exec(`UPDATE jobs SET labels_json = '["size-m"]' WHERE id = ?`, l.job("completed", "", time.Hour))
	l.limit(0.001)
	for range 12 {
		l.minute()
	}
	l.wantAlerts("last_on_budget 1", "last_on_budget 2")
	l.off(1)
	if err := l.e.st.RevokeMachine(t.Context(), l.id[1], l.e.now()); err != nil {
		t.Fatal(err)
	}
	l.wantAlerts() // the old decision counted both
	l.minute()
	l.wantAlerts("last_on_budget 1") // settings still name the disconnected one
	l.wantSent()
	l.limit(100)
	l.minute()
	l.wantAlerts()
	l.wantSent("deallocate 1")
}

func TestScalerLastOnBudgetUnknownLabels(t *testing.T) {
	l := idling(t)
	l.off(1)
	l.exec(`UPDATE jobs SET labels_json = '[]' WHERE id = ?`, l.job("completed", "", time.Hour))
	l.limit(0.001)
	for range 3 {
		l.minute()
	}
	for i := range 2 {
		if i == 1 { // group only, then mixed with a known label set
			l.job("completed", "", time.Hour)
			l.minute()
		}
		l.wantAlerts("last_on_budget 1")
		for _, a := range l.warnings() {
			if !strings.Contains(a.Text, "acme/web (labels unknown)") || strings.Contains(a.Text, "these labels") {
				t.Errorf("alert %q", a.Text)
			}
		}
	}
	l.wantSent()
}

func TestScalerLastOnBudgetRules(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m", "keep-off"} })
	l.job("completed", "", time.Hour)
	l.limit(0.001)
	for range 3 {
		l.minute()
	}
	for name, change := range map[string]func(*api.ScalerSettings){
		"maximum":  func(s *api.ScalerSettings) { s.MaxOn = 0 },
		"minimum":  func(s *api.ScalerSettings) { s.MinOn = []api.ScalerMinOn{{Labels: []string{"size-s"}, On: 1}} },
		"hold":     func(s *api.ScalerSettings) { s.HoldLabels = append(s.HoldLabels, "size-s") },
		"idle":     func(s *api.ScalerSettings) { s.IdleS = 3600 },
		"dry stop": func(s *api.ScalerSettings) { s.StopEnabled = false },
	} {
		t.Log(name)
		l.wantAlerts("last_on_budget 1")
		l.set(func(s *api.ScalerSettings) { l.liveSet(s); change(s) })
		l.wantAlerts()
		l.minute()
		l.wantAlerts()
		l.live(true, true)
		l.wantAlerts() // a refusal made under different rules cannot apply yet
		l.minute()
	}
	l.wantAlerts("last_on_budget 1")
	l.wantSent()
	raw, err := l.e.st.ScalerState(t.Context(), &scalerLast{})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"azure_id", "tenant_id", "client_id", "cert_file", "key_file"} {
		if strings.Contains(raw, key) {
			t.Errorf("unexpected %s in scaler state", key)
		}
	}
}

func TestScalerLastOnBudgetStale(t *testing.T) {
	l := idling(t)
	l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m", "keep-off"} })
	l.job("completed", "", time.Hour)
	l.limit(0.001)
	for range 3 {
		l.minute()
	}
	l.wantSent()
	l.wantAlerts("last_on_budget 1")
	l.prices(-1, 0.02)
	l.wantAlerts()
	if got := l.read().Machines; slices.ContainsFunc(got, func(m api.ScalerMachineStatus) bool { return m.MachineID == l.id[0] && m.USDPerHour != nil }) {
		t.Error("removed price still shown")
	}
	l.prices(0.005, 0.02)
	l.wantAlerts()
	l.prices(0.01, 0.02)
	l.limit(100)
	l.wantAlerts()
	l.limit(0.001)
	l.wantAlerts("last_on_budget 1")
	l.quiet(91 * time.Second)
	l.wantAlerts() // the queue has grown old since the decision
	l.decideNow()
	l.sync() // a fresh queue alone cannot revive a carried refusal
	l.wantAlerts()
	l.live(true, false)
	l.minute()
	l.wantAlerts()
	if got := l.refusal(0, "stop"); got != "last_on" {
		t.Errorf("starts switched off, refusal %q", got)
	}
}

// A stop that nothing speaks against and that is not sent is named after three
// minutes; a job lost at a stop for a day, also when all is switched off.
func TestScalerAlertsOfAStop(t *testing.T) {
	l := idling(t)
	hang := make(chan struct{})
	l.az.set(func() { l.az.during = func(string) { <-hang } })
	for range 6 {
		l.scalerFixture.minute()
	}
	l.wantAlerts("stop_late 1")
	l.az.set(func() { l.az.during = nil })
	close(hang)
	l.e.srv.Wait()
	began := l.e.now()
	id := l.job("in_progress", "build-1-a", time.Minute)
	l.exec(`UPDATE jobs SET started_at = ? WHERE id = ?`, began.Unix(), id)
	l.off(0)
	l.look()
	l.minute()
	l.minute()
	l.wantAlerts("job_lost 1")
	look, err := l.e.srv.attention(t.Context())
	if err != nil || !slices.ContainsFunc(look.Items, func(it mcp.AttentionItem) bool { return it.Evidence.ScalerCode == "job_lost" && it.Occurrence != "" }) {
		t.Errorf("the alarms can't tell which stop lost it: %+v %v", look.Items, err)
	}
	l.set(func(s *api.ScalerSettings) { l.setUp(s); s.Mode = api.ScalerOff })
	l.wantAlerts("job_lost 1")
	l.e.advance(25 * time.Hour)
	l.wantAlerts()
}

// The daily limit counts from midnight in the server's time zone, with 30 minutes
// in its offset from the first full UTC hour: a start that it refuses up to then
// is made by the first decision after it, for what yesterday cost is not today's.
func TestScalerStartAfterMidnight(t *testing.T) {
	for name, c := range map[string]struct {
		limit  float64
		before func(l *liveFixture, midnight time.Time)
	}{
		// 1 was on for the last ten hours of the day, 1 USD.
		"recorded hours": {1.05, func(l *liveFixture, midnight time.Time) {
			for h := 1; h <= 10; h++ {
				l.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 3600, 0)`,
					l.id[0], midnight.Add(-time.Duration(h)*time.Hour).Unix())
			}
		}},
		// 2 is on and busy, and none of its hours are recorded: it counts as on
		// since 00:00, over 2.60 USD by the end of the day.
		"hours not recorded": {2.7, func(l *liveFixture, _ time.Time) {
			l.on(1)
			l.az.power(1, vmRunning)
			l.hub(func() { l.agent[1], l.runner[1].Busy = true, true })
		}},
		"another time zone": {1.05, func(l *liveFixture, midnight time.Time) {
			for h := 1; h <= 10; h++ {
				l.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 3600, 0)`,
					l.id[0], midnight.Add(-time.Duration(h)*time.Hour).Unix())
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLiveFixture(t)
			if name == "another time zone" {
				l.e.srv.Zone = halfPast
			}
			// Leave 30 seconds before midnight after six passes of 61 seconds each.
			// The jump is over a day, as in TestScalerLastOnBudget.
			now := l.e.now().UTC()
			until := 6*61*time.Second + 30*time.Second
			midnight := now.Truncate(24 * time.Hour).Add(72 * time.Hour)
			if name == "another time zone" {
				midnight = dayAfter(now)
			}
			l.e.advance(midnight.Sub(now) - until)
			l.e.srv.renewAppToken(t.Context())
			l.live(false, false)
			l.off(0)
			l.off(1)
			c.before(l, midnight)
			l.minute()
			l.prices(0.1, 0.11) // 1 is the cheaper one
			l.limit(c.limit)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.Step = 1 })
			l.job("queued", "", time.Hour)
			for range 5 {
				l.minute()
				if got := l.rows(); !slices.Equal(got, []string{"start - max_usd"}) {
					t.Fatalf("rows %q at %s", got, l.e.now().UTC())
				}
			}
			l.wantSent()
			l.quiet(midnight.Sub(l.e.now()))
			l.wantSent()
			l.minute()
			l.wantSent("start 1")
			l.minute()
			l.wantSent("start 1") // once
		})
	}
}

// Disconnecting a machine that is still in the list gives nothing back: what it
// cost today counts until the day is over.
func TestScalerLimitAfterDisconnect(t *testing.T) {
	l, midnight := beforeMidnight(t, 10*time.Minute)
	l.live(false, false)
	l.off(0)
	l.off(1)
	for h := 1; h <= 10; h++ { // 1 USD
		l.exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, 3600, 0)`,
			l.id[0], midnight.Add(-time.Duration(h)*time.Hour).Unix())
	}
	l.minute()
	l.prices(0.1, 0.11)
	l.limit(1.05)
	l.live(true, true)
	l.job("queued", "", time.Hour)
	if err := l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()); err != nil {
		t.Fatal(err)
	}
	l.minute()
	l.wantSent()
	l.wantAlerts("limit_reached")
	text := ""
	for _, a := range l.warnings() {
		text += a.Text
	}
	if !strings.Contains(text, "wait for 00:30 UTC+5:30.") {
		t.Errorf("the reset is not named: %q", text)
	}
	costs, err := l.e.srv.costs(t.Context(), l.e.now())
	if got := l.read().USDToday; err != nil || costs.Limit == nil || !sameUSD(got, 1) || !sameUSD(costs.Limit.USD, got) {
		t.Errorf("the scaler counts %v, the card %+v (%v)", got, costs.Limit, err)
	}
	l.quiet(midnight.Sub(l.e.now()))
	l.minute()
	l.wantSent("start 2")
}

// The same for a machine whose start never reached the record: its agent did
// not come up. The bound stays out of what the card calls spent.
func TestScalerLimitAfterDisconnectUnreported(t *testing.T) {
	l, midnight := beforeMidnight(t, 10*time.Minute)
	l.live(false, false)
	l.off(0)
	l.off(1)
	l.minute()
	l.prices(0.1, 0.11)
	l.limit(1.05)
	l.live(true, true)
	if err := l.e.st.RecordMachinePower(t.Context(), l.id[0], true, midnight.Add(-10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	l.job("queued", "", time.Hour)
	if err := l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()); err != nil {
		t.Fatal(err)
	}
	l.minute()
	l.wantSent()
	l.wantAlerts("limit_reached")
	if got := l.read().USDToday; got != 0 {
		t.Errorf("measured %v", got)
	}
	l.quiet(midnight.Sub(l.e.now()))
	l.minute()
	l.wantSent("start 2")
}

// halfPast is a server's zone in which no day starts with the UTC day, nor at
// midnight: at 19:00 UTC, 00:30 there.
var halfPast = time.FixedZone("", 5*3600+1800)

// dayAfter is the start of a day in halfPast, two or three days after now.
func dayAfter(now time.Time) time.Time {
	return now.Truncate(24 * time.Hour).Add((48 + 19) * time.Hour)
}

// beforeMidnight is a fixture whose clock is d before the next day in halfPast,
// the server's zone. The jump is
// over a day, as in TestScalerLastOnBudget.
func beforeMidnight(t *testing.T, d time.Duration) (l *liveFixture, midnight time.Time) {
	l = newLiveFixture(t)
	now := l.e.now().UTC()
	l.e.srv.Zone = halfPast
	midnight = dayAfter(now)
	l.e.advance(midnight.Sub(now) - d)
	l.e.srv.renewAppToken(t.Context())
	return l, midnight
}

// The last check refuses a start or stop for the daily limit. That holds the
// machine for two minutes, but not into the next day.
func TestScalerLimitRefusalAfterMidnight(t *testing.T) {
	const pass = 61 * time.Second
	for name, c := range map[string]struct {
		stop   bool
		passes int // before the one whose last check refuses
		why    string
		alert  string
		sent   string
	}{
		"start": {false, 1, "max_usd", "limit_reached", "start 1"},
		"stop":  {true, 10, "last_on max_usd", "", "deallocate 1"},
	} {
		for _, nextDay := range []bool{true, false} {
			day := "same day"
			after := 10 * time.Minute // from the refusal to midnight
			if nextDay {
				day, after = "next day", 30*time.Second
			}
			t.Run(name+"/"+day, func(t *testing.T) {
				t.Parallel()
				l, midnight := beforeMidnight(t, time.Duration(c.passes+1)*pass+after)
				// 2 is never started or stopped, and does not serve the job.
				l.hub(func() { l.labels[1] = []string{"self-hosted", "linux", "size-m", "keep-off"} })
				l.live(false, false)
				if !c.stop {
					l.off(0)
					l.off(1)
				}
				for range c.passes {
					l.minute()
				}
				l.live(true, true)
				if c.stop {
					l.job("completed", "", time.Hour)
				} else {
					l.job("queued", "", time.Hour)
				}
				// The limit is too low only while this one is checked.
				tried := false
				l.az.set(func() {
					l.az.during = func(string) {
						if !tried {
							tried = true
							l.limit(0.001)
						}
					}
				})
				l.minute()
				l.wantSent()
				r := l.e.srv.scaler.refused[refusedKey{l.id[0], c.stop}]
				if got := strings.TrimSpace(r.why.Reason + " " + r.why.Detail); got != c.why || !r.at.Before(midnight) {
					t.Fatalf("refused %q at %s, want %q", got, r.at, c.why)
				}
				l.limit(100)
				l.minute()
				if got := l.e.now().Before(midnight); got == nextDay {
					t.Fatalf("at %s, midnight is %s", l.e.now(), midnight)
				}
				if nextDay {
					l.wantSent(c.sent)
					l.wantAlerts()
					return
				}
				l.wantSent()
				if c.alert != "" {
					l.wantAlerts(c.alert)
				}
				l.minute()
				l.wantSent(c.sent)
			})
		}
	}
}

// limit_reached is about the day of the decision that said so. A stale one
// repeats what was in force, also after midnight.
func TestScalerLimitAlertAfterMidnight(t *testing.T) {
	for name, stale := range map[string]string{"no decision since": "", "stale before midnight": "before", "stale after midnight": "after"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			until := 30 * time.Second
			if stale == "before" {
				until = 150 * time.Second
			}
			l, midnight := beforeMidnight(t, 2*61*time.Second+until)
			l.live(false, false)
			l.off(0)
			l.off(1)
			l.minute()
			l.live(true, true)
			l.limit(0.001)
			l.job("queued", "", time.Hour)
			l.minute()
			l.wantAlerts("limit_reached")
			// has: the stale read has an alert of its own.
			has := func(want bool) {
				t.Helper()
				if got := l.alerts(); slices.Contains(got, "limit_reached") != want {
					t.Errorf("alerts %q at %s, midnight is %s", got, l.e.now(), midnight)
				}
			}
			if stale == "before" {
				l.pass(false)
				l.pass(false)
				if !l.read().Stale {
					t.Fatal("not stale")
				}
				has(true) // the same day
			}
			l.quiet(midnight.Sub(l.e.now()))
			has(false)
			if stale == "" {
				return
			}
			l.quiet(65 * time.Second)
			l.decideNow()
			if !l.read().Stale || !slices.ContainsFunc(l.read().Refusals, func(r api.ScalerRefusal) bool { return r.Reason == "max_usd" }) {
				t.Fatalf("stale %t, refusals %+v", l.read().Stale, l.read().Refusals)
			}
			has(false)
		})
	}
}
