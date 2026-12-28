//go:build !windows

package server

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestHandsoffCLI(t *testing.T) {
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB.ExecContext(t.Context(), `INSERT INTO machines(id,display_name,os,created_at) VALUES ('build-1','Build','linux',1)`)
	if err := errors.Join(err, st.Close()); err != nil {
		t.Fatal(err)
	}
	set := newTestCLI(`{"machines":[{"machine_id":"build-1","azure_id":"` + testVM(0) + `"}]}`)
	if err := set.main([]string{"scaler", "set", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	run := func(raw, which string, args ...string) (string, string, error) {
		c := newTestCLI(raw)
		err := c.main(append([]string{"scaler", "handsoff", which, "--data-dir", dir}, args...))
		return c.out.String(), c.errOut.String(), err
	}
	raw := `{"controller":"owner","version":0,"machines":[{"machine_id":"build-1","azure_id":"` + testVM(0) + `","hands_off":true,"idle_s":900,"reason":"maintenance","shutdown_protected":true}]}`
	for _, bad := range []string{
		strings.Replace(raw, `"hands_off":true,`, "", 1),
		strings.Replace(raw, `"hands_off":true`, `"hands_off":null`, 1),
		strings.Replace(raw, `"hands_off":true`, `"hands_off":true,"hands_off":false`, 1),
		strings.Replace(raw, `"version":0`, `"version":0,"Version":0`, 1),
		raw + "{}",
	} {
		if _, err := inventory(bad); err == nil {
			t.Fatal("accepted malformed inventory")
		}
	}
	if out, diff, err := run(raw, "set"); err != nil || out != "" || !strings.Contains(diff, "build-1") {
		t.Fatal(out, diff, err)
	}
	out, _, err := run(raw, "set", "--apply", "--wait", "1s")
	if err != nil || !strings.Contains(out, "protected_clear") {
		t.Fatal(out, err)
	}
	if read, _, err := run("", "show"); err != nil || read != out {
		t.Fatal("read after reopen", read, err)
	}
	if _, _, err := run(raw, "set", "--apply"); !errors.Is(err, store.ErrHandsOffVersion) {
		t.Fatal("old writer", err)
	}
}

func (l *liveFixture) inventory() store.HandsOff {
	l.t.Helper()
	l.live(false, false)
	p := store.HandsOff{Controller: "owner"}
	for i, id := range l.id {
		p.Machines = append(p.Machines, store.Restriction{MachineID: id, AzureID: testVM(i), ShutdownProtected: true})
	}
	l.publish(&p)
	p.Controller = "scaler"
	l.publish(&p)
	l.live(true, true)
	return p
}
func (l *liveFixture) publish(p *store.HandsOff) store.HandsOffStatus {
	l.t.Helper()
	r, err := l.e.st.SetHandsOff(l.t.Context(), *p, false, l.e.now())
	if err != nil {
		l.t.Error(err)
	}
	p.Version = r.Version
	return r
}

func TestHandsoffSend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture func(*testing.T) *liveFixture
	}{
		{"start", waiting}, {"ordinary stop", idling}, {"cap stop", roomFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := tc.fixture(t)
			p := l.inventory()
			if tc.name == "cap stop" {
				l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
			}
			var update store.HandsOffStatus
			l.e.srv.scaler.checking = func(inside bool) {
				if inside && update.Version == 0 {
					p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
					update = l.publish(&p)
				}
			}
			l.minute()
			l.wantSent()
			if update.Version == 0 || len(l.auto()) != 0 {
				t.Fatal("transaction boundary not exercised or power row saved", update, l.auto())
			}
			if tc.name == "start" {
				if update.Status[0].State != "protected_clear" {
					t.Fatal(update)
				}
				l.minute()
				l.wantSent("start 2")
			} else {
				if update.Status[0].State != "protected_pending" || !slices.Contains(update.Status[0].Open, "permit") {
					t.Fatal(update)
				}
				if state, _ := l.request(); state != store.StopNeverSent {
					t.Fatal(state)
				}
			}
		})
	}
}

func TestHandsoffStatus(t *testing.T) {
	l := idling(t)
	p := l.inventory()
	p.Machines[0].IdleS = 900
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	l.publish(&p)
	l.minute()
	l.wantSent()
	l.e.advance(25 * time.Hour)
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool {
		return a.Code == "hands_off" && a.Severity == "warning" && a.Machine == buildN(0) && !strings.Contains(a.Text, l.id[0]) &&
			strings.Contains(a.Text, "maintenance") && strings.Contains(a.Text, "900") && strings.Contains(a.Text, "25 hours")
	}) {
		t.Fatal(l.read().Alerts)
	}
}

func TestHandsoffWait(t *testing.T) {
	l := idling(t)
	p := l.inventory()
	st, ctx := l.e.st, t.Context()
	h, err := st.AskHold(ctx, l.id[0], []scaler.Listener{{ID: 1}}, l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	r := l.publish(&p)
	sink := json.NewEncoder(io.Discard)
	if err := waitHandsOff(st, r, time.Millisecond, sink); err == nil || cliutil.Code(err) != 3 {
		t.Fatalf("timeout %v", err)
	}
	if err := st.ReleaseHold(ctx, h.ID, l.e.now(), "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseHold(ctx, h.ID, l.e.now()); err != nil {
		t.Fatal(err)
	}
	if err := waitHandsOff(st, r, time.Second, sink); err != nil {
		t.Fatal(err)
	}
	l.publish(&p)
	if err := waitHandsOff(st, r, time.Second, sink); !errors.Is(err, store.ErrHandsOffVersion) {
		t.Fatal("superseded", err)
	}
}

func TestHandsoffIdleHistory(t *testing.T) {
	l := idling(t)
	p := l.inventory()
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.IdleS = 420 })
	p.Machines[0].IdleS = 900
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	l.publish(&p)
	for range 6 {
		l.minute()
	}
	l.wantSent()
	// The machine looks quiet for 15 minutes. The last completion is
	// outside the seven-minute pool window, inside its own fifteen.
	id := l.job("completed", buildN(0)+"-a", time.Hour)
	l.exec("UPDATE jobs SET machine_id=?,completed_at=? WHERE id=?", l.id[0], l.e.now().Add(-8*time.Minute).Unix(), id)
	p.Machines[0].HandsOff = false
	l.publish(&p)
	for range 6 {
		l.minute()
	}
	l.wantSent()
	l.minute()
	l.wantSent("deallocate 1")
	if rows := l.auto(); len(rows) != 1 || rows[0].DueAt == nil || rows[0].IdleSince == nil || rows[0].DueAt.Sub(*rows[0].IdleSince) != 15*time.Minute {
		t.Fatal(rows)
	}
}
