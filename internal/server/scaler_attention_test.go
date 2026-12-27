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
	// Leave 30 seconds before midnight after twelve passes of 61 seconds each.
	now := l.e.now().UTC()
	until := 12*61*time.Second + 30*time.Second
	midnight := now.Add(until).Truncate(24 * time.Hour).Add(24 * time.Hour)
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
	for _, a := range l.read().Alerts {
		if a.Severity != mcp.SeverityWarning || a.Machine != "build-1" || a.Requires != requires || a.USDPerHour == nil || *a.USDPerHour != 0.125 {
			t.Errorf("alert %+v", a)
		}
		for _, part := range []string{requires, "0.125 USD per hour", "daily limit", "another machine", "00:00 UTC"} {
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
			!strings.Contains(it.Summary, "acme") && !strings.Contains(it.Summary, "size-s") && strings.Contains(it.Summary, "0.125 USD")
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
	l.set(func(s *api.ScalerSettings) { l.setUp(s); s.Mode = api.ScalerOff })
	l.wantAlerts("job_lost 1")
	l.e.advance(25 * time.Hour)
	l.wantAlerts()
}
