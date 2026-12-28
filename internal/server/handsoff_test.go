//go:build !windows

package server

import (
	"crypto/sha256"
	"encoding/hex"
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
		c := historyCLI(raw, nil)
		err := c.main(append([]string{"scaler", "handsoff", which, "--data-dir", dir}, args...))
		return c.out.String(), c.errOut.String(), err
	}
	for _, bad := range [][]string{{"set", "--apply", "--wait", "0s"}, {"show", "--wait", "0s"}, {"show", "--apply"}} {
		if _, _, err := run("", bad[0], bad[1:]...); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	raw := `{"controller":"owner","version":0,"machines":[{"machine_id":"build-1","azure_id":"` + testVM(0) + `","hands_off":true,"idle_s":900,"reason":"maintenance","shutdown_protected":true}]}`
	for _, bad := range []string{
		strings.Replace(raw, `"hands_off":true,`, "", 1),
		strings.Replace(raw, `"hands_off":true`, `"hands_off":null`, 1),
		strings.Replace(raw, `"hands_off":true`, `"hands_off":true,"hands_off":false`, 1),
		strings.Replace(raw, `"version":0`, `"version":0,"Version":0`, 1),
		raw + "{}",
	} {
		if _, _, err := inventory(bad); err == nil {
			t.Fatal("accepted malformed inventory")
		}
	}
	if _, _, err := run(raw, "set", "--apply"); cliutil.Code(err) != 5 {
		t.Fatal("missing proof", err)
	}
	original := raw
	_, digest := ownerExample(0)
	raw = strings.TrimSuffix(raw, "}") + `,"acquire":[{"machine_id":"build-1","azure_id":"` + testVM(0) + `","token_sha256":"` + digest + `"}]}`
	if out, diff, err := run(raw, "set"); err != nil || !strings.Contains(out, `"outcome":"preview"`) || strings.Contains(out, "protected_clear") || strings.Contains(out+diff, digest) || !strings.Contains(diff, "build-1") {
		t.Fatal(out, diff, err)
	}
	if out, _, err := run(raw, "set", "--apply", "--wait", "1s"); cliutil.Code(err) != 8 || !strings.Contains(out, "history_unverified") {
		t.Fatal("empty history", err)
	}
	st, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	previouslyVerified(t, st, "build-1", testVM(0))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	out, _, err := run(raw, "set", "--apply", "--wait", "1s")
	if err != nil || !strings.Contains(out, "protected_clear") {
		t.Fatal(out, err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var receipt, readBack inventoryLine
	if len(lines) != 2 || json.Unmarshal([]byte(lines[1]), &receipt) != nil || receipt.Phase != "final" || receipt.Outcome != "cleared" || len(receipt.Affected) != 1 || strings.Contains(out, digest) {
		t.Fatal("expected final receipt")
	}
	if read, _, err := run("", "show"); err != nil || json.Unmarshal([]byte(read), &readBack) != nil || readBack.Status[0].ExclusionID != receipt.Affected[0].ExclusionID || readBack.Status[0].State != "protected_clear" {
		t.Fatal("read after reopen", err)
	}
	if again, diff, err := run(raw, "set", "--apply"); err != nil || diff != "" || !strings.Contains(again, `"outcome":"replayed"`) {
		t.Fatal("replay", err)
	}
	if _, _, err := run(original, "set", "--apply"); !errors.Is(err, store.ErrHandsOffVersion) {
		t.Fatal("old writer", err)
	}
	st, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.DB.Exec("UPDATE settings SET value_json='{}' WHERE key='scaler_handsoff'")
	if err = errors.Join(err, st.Close()); err != nil {
		t.Fatal(err)
	}
	if out, _, err := run("", "show"); err == nil || !strings.Contains(out, "\"unreadable\":true") || strings.Contains(out, "protected_clear") {
		t.Fatal(out, err)
	}
	if out, _, err := run("", "repair", "--version", "1"); err != nil || strings.Contains(out, "protected_clear") {
		t.Fatal(out, err)
	}
	if out, _, err := run("", "repair", "--version", "1", "--apply"); err != nil || strings.Contains(out, "protected_clear") || !strings.Contains(out, "history_unverified") {
		t.Fatal(out, err)
	}
}

func (l *liveFixture) inventory() store.HandsOff {
	l.t.Helper()
	l.live(false, false)
	p := store.HandsOff{Controller: "owner"}
	for i, id := range l.id {
		previouslyVerified(l.t, l.e.st, id, testVM(i))
		p.Machines = append(p.Machines, store.Restriction{MachineID: id, AzureID: testVM(i), ShutdownProtected: true})
	}
	l.publish(&p)
	p.Controller = "scaler"
	l.publish(&p)
	l.live(true, true)
	return p
}
func ownerExample(seed int) (string, string) {
	var b [32]byte
	for i := range b {
		b[i] = byte(i + seed)
	}
	h := sha256.Sum256(b[:])
	return hex.EncodeToString(b[:]), hex.EncodeToString(h[:])
}

func (l *liveFixture) releaseExample(p *store.HandsOff, i int) {
	l.t.Helper()
	r, err := l.e.st.ReadHandsOff(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	token, _ := ownerExample(i)
	m := p.Machines[i]
	released, err := l.e.st.ReleaseExclusion(l.t.Context(), store.Release{MachineID: m.MachineID, AzureID: m.AzureID, Version: p.Version, ExclusionID: r.Status[i].ExclusionID, Token: token}, true, l.e.now())
	if err != nil {
		l.t.Fatal(err)
	}
	*p = released.HandsOff
}

func (l *liveFixture) publish(p *store.HandsOff) store.HandsOffStatus {
	l.t.Helper()
	old, err := l.e.st.HandsOff(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	var proofs []store.Acquisition
	for i, m := range p.Machines {
		if m.HandsOff && !slices.ContainsFunc(old.Machines, func(o store.Restriction) bool { return m.MachineID == o.MachineID && o.HandsOff }) {
			_, digest := ownerExample(i)
			proofs = append(proofs, store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest})
		}
	}
	r, err := l.e.st.SetHandsOff(l.t.Context(), *p, false, l.e.now(), proofs...)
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
			strings.Contains(a.Text, "maintenance") && strings.Contains(a.Text, "15 min") && strings.Contains(a.Text, "25 hours")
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
	if err := historyCLI("", nil).waitHandsOff(st, r, time.Millisecond, sink); err == nil || cliutil.Code(err) != 3 {
		t.Fatalf("timeout %v", err)
	}
	if err := st.ReleaseHold(ctx, h.ID, l.e.now(), "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseHold(ctx, h.ID, l.e.now()); err != nil {
		t.Fatal(err)
	}
	if err := historyCLI("", nil).waitHandsOff(st, r, time.Second, sink); err != nil {
		t.Fatal(err)
	}
	l.publish(&p)
	if err := historyCLI("", nil).waitHandsOff(st, r, time.Second, sink); !errors.Is(err, store.ErrHandsOffVersion) {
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
	l.releaseExample(&p, 0)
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

func TestHandsoffUnclear(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	l.az.set(func() { l.az.quiet = true; l.az.fail["start"] = &azureError{Code: azureUnavailable} })
	l.minute()
	l.wantSent("start 1")
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	if got := l.publish(&p); got.Status[0].State != "protected_pending" {
		t.Fatal(got)
	}
	l.e.advance(time.Minute)
	l.look()
	before, err := l.e.st.ReadHandsOff(t.Context())
	if err != nil || len(before.Starts) != 1 {
		t.Fatal("no pending request", err)
	}
	l.e.srv = l.restart()
	l.e.advance(16 * time.Minute)
	l.look()
	l.wantSent("start 1")
	if got, err := l.e.st.ReadHandsOff(t.Context()); err != nil || got.Status[0].State != "protected_pending" || len(got.Starts) != 1 || got.Starts[0].RequestID == "" || got.Starts[0].RequestID != before.Starts[0].RequestID || got.Starts[0].State != store.StartUnknown {
		t.Fatal(got, err)
	}
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool {
		return a.Code == "start_unresolved" && strings.Contains(a.Text, "unknown")
	}) {
		t.Fatal(l.read().Alerts)
	}
}

func TestHandsoffOperation(t *testing.T) {
	for _, state := range []azureOperation{azureOperationSucceeded, azureOperationFailed} {
		t.Run(string(state), func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() { l.az.operation = "private-ref"; l.az.state = azureOperationOpen })
			l.minute()
			l.on(0)
			l.minute()
			a := l.auto()[0]
			if a.Stage == store.ScalerConfirmed || a.EndedAt != nil {
				t.Fatal(a)
			}
			l.restart()
			now := l.e.now()
			l.az.set(func() { l.az.state = state; l.az.over = now })
			l.look()
			a = l.auto()[0]
			// Both operations left a running VM. Failure is not a power reading.
			if a.Stage != store.ScalerConfirmed || a.EndedAt != nil || !slices.Equal(l.powers(), []string{"on 1"}) {
				t.Fatal(a)
			}
			var end int64
			if err := l.e.st.DB.QueryRow("SELECT start_op_end FROM scaler_actions WHERE id=?", a.ID).Scan(&end); err != nil || end != now.Unix() {
				t.Fatal(end, err)
			}
			l.wantSent("start 1")
		})
	}
}

func TestHandsoffReplacement(t *testing.T) {
	l := waiting(t)
	l.inventory()
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	l.wantSent("start 1")
	for range 12 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	for range 12 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	if rows := l.auto(); len(rows) != 2 || rows[0].EndedAt != nil {
		t.Fatal(rows)
	}
}

func TestHandsoffSettle(t *testing.T) {
	for _, ref := range []string{"", "private-ref"} {
		l := waiting(t)
		l.inventory()
		l.az.set(func() { l.az.operation = ref; l.az.quiet = true; l.az.state = azureOperationOpen })
		l.minute()
		ctx := t.Context()
		// Request ids belong to the local receipt. The dashboard omits
		// them, so using its row here would test only an empty id.
		receipt, err := l.e.st.ReadHandsOff(ctx)
		if err != nil || len(receipt.Starts) != 1 || receipt.Starts[0].RequestID == "" {
			t.Fatalf("missing local request: %v %+v", err, receipt.Starts)
		}
		row := receipt.Starts[0]
		if l.auto()[0].RequestID != "" {
			t.Fatal("dashboard leaked the request id")
		}
		settle := func(apply bool) error { return settleStart(ctx, l.e.st, l.az, row.RequestID, l.e.now(), apply) }
		if settle(true) == nil {
			t.Fatal("early")
		}
		l.e.advance(16 * time.Minute)
		if err := settleStart(ctx, l.e.st, l.az, "other", l.e.now(), true); err == nil {
			t.Fatal("wrong request")
		}
		if ref != "" {
			if settle(true) == nil {
				t.Fatal("running operation")
			}
			l.az.set(func() { l.az.fail["operation"] = errors.New("missing") })
			if settle(true) == nil {
				t.Fatal("unreadable operation")
			}
			l.az.set(func() { delete(l.az.fail, "operation"); l.az.state = azureOperationSucceeded })
			if settle(true) == nil {
				t.Fatal("successful operation")
			}
			l.az.set(func() { l.az.state = azureOperationFailed })
		}
		for _, power := range []azurePowerState{vmRunning, vmStarting, vmUnknown, vmStopped} {
			l.az.power(0, power)
			if settle(true) == nil {
				t.Fatal(power)
			}
		}
		l.az.power(0, vmDeallocated)
		if err := settle(false); err != nil || l.auto()[0].EndedAt != nil {
			t.Fatal("preview", err)
		}
		if ref == "" {
			// Azure answers the owner's read with "deallocated", but the
			// follower records "stopped" before that answer can commit.
			// Both reads are in one second and the request stays unknown.
			l.az.set(func() {
				l.az.during = func(string) {
					l.az.set(func() { l.az.during = nil })
					l.az.power(0, vmStopped)
					l.look()
				}
			})
			if settle(true) == nil || l.auto()[0].EndedAt != nil {
				t.Fatal("stale manual settlement over a newer power reading")
			}
			l.az.power(0, vmDeallocated)
		}
		if err := settle(true); err != nil || l.auto()[0].Ended != "failed" {
			t.Fatal("apply", err)
		}
		if settle(true) == nil {
			t.Fatal("repeated settlement")
		}
		var n int
		if err := l.e.st.DB.QueryRow("SELECT COUNT(*) FROM scaler_history WHERE machine_id=?", row.MachineID).Scan(&n); err != nil || (n == 1) != (ref != "") {
			t.Fatal("wrong verification after manual settlement", n, err)
		}
		if err := l.e.st.DB.QueryRow("SELECT COUNT(*) FROM audit_log WHERE action='scaler_start_failed' AND json_extract(detail_json,'$.owner_uid') IS NOT NULL AND json_extract(detail_json,'$.reason')='owner_confirmed_failed' AND json_extract(detail_json,'$.request_id')=?", row.RequestID).Scan(&n); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		l.wantSent("start 1")
	}
}

func TestHandsoffCurrent(t *testing.T) {
	l := waiting(t)
	l.live(false, false)
	l.minute()
	if l.read().Machines[0].State != scaler.StateWouldStart {
		t.Fatal(l.read().Machines)
	}
	p := l.inventory()
	l.live(false, false)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	l.publish(&p)
	if l.read().Machines[0].State == scaler.StateWouldStart {
		t.Fatal("old preview")
	}
	l.minute()
	if l.read().Machines[1].State != scaler.StateWouldStart {
		t.Fatal(l.read().Machines)
	}
}

func TestHandsoffVersionChange(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	changed := false
	l.e.srv.scaler.checking = func(inside bool) {
		if inside && !changed {
			changed = true
			p.Machines[1].IdleS = 1300
			l.publish(&p)
		}
	}
	l.minute()
	if !changed {
		t.Fatal("did not cross version")
	}
	l.wantSent("start 1")
}
func TestHandsoffMissingProtection(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	p.Machines[0].HandsOff, p.Machines[0].Reason, p.Machines[0].ShutdownProtected = true, "repair", false
	_, digest := ownerExample(0)
	a := store.Acquisition{MachineID: l.id[0], AzureID: testVM(0), TokenSHA256: digest}
	if _, err := l.e.st.SetHandsOff(t.Context(), p, false, l.e.now(), a); err == nil {
		t.Fatal("acquisition withdrew shutdown protection")
	}
	got, err := l.e.st.ChangeHandsOff(t.Context(), p, store.HandsOffOptions{Apply: true, WithdrawShutdown: true}, l.e.now(), a)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status[0].State != "blocked" || !strings.Contains(got.Status[0].BlockedBy, "independent") {
		t.Fatal(got)
	}
	if err := historyCLI("", nil).waitHandsOff(l.e.st, got, time.Second, json.NewEncoder(io.Discard)); err == nil || cliutil.Code(err) == 3 {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool {
		return a.Code == "hands_off" && a.Severity == "warning" && strings.Contains(a.Text, "shutdown protection")
	}) {
		t.Fatal(l.read().Alerts)
	}
}
func TestHandsoffWarnings(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "private_reason"
	l.publish(&p)
	l.e.advance(25 * time.Hour)
	check := func(want string) {
		t.Helper()
		alerts, err := l.e.srv.scalerAlerts(t.Context(), l.e.now())
		if err != nil || !slices.ContainsFunc(alerts, func(a api.ScalerAlert) bool { return a.Code == "hands_off" && strings.Contains(a.Text, want) }) || slices.ContainsFunc(alerts, func(a api.ScalerAlert) bool { return strings.Contains(a.Text, "private_reason") }) {
			t.Fatal(alerts, err)
		}
	}
	check("25 hours")
	l.exec("DELETE FROM settings WHERE key='scaler_handsoff'")
	check("handsoff show")
}

func TestHandsoffWaiting(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	l.publish(&p)
	l.minute()
	l.wantSent()
	check := func(want bool) {
		t.Helper()
		got := l.read()
		found := slices.ContainsFunc(got.Alerts, func(a api.ScalerAlert) bool {
			return a.Code == "hands_off_wait" && a.Machine == buildN(0) && a.Requires != "" && strings.Contains(a.Text, a.Requires) && strings.Contains(a.Text, "maintenance")
		})
		if found != want {
			t.Fatal(got.Alerts)
		}
	}
	check(true)
	l.releaseExample(&p, 1)
	check(false)
	l.minute()
	check(false)
	l.wantSent("start 2")
}

func TestHandsoffUnsent(t *testing.T) {
	l := waiting(t)
	l.inventory()
	l.e.srv.scaler.written = func() { l.e.advance(scalerSendAge + time.Second) }
	l.minute()
	l.wantSent()
	if a := l.auto(); len(a) != 1 || a[0].Ended != "dropped" {
		t.Fatal(a)
	}
}
