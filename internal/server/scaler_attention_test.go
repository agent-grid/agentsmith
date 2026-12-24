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
