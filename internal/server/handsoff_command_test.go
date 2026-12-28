//go:build !windows

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

type lostReceipt struct{}

func (lostReceipt) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestExclusionCommand(t *testing.T) {
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	set := api.DefaultScalerSettings()
	set.Machines = []api.ScalerMachine{{MachineID: "build-1", AzureID: testVM(0)}}
	if err := errors.Join(st.PutSetting(t.Context(), store.SettingScaler, set), st.Close()); err != nil {
		t.Fatal(err)
	}
	token, digest := ownerExample(0)
	pair := `"machine_id":"build-1","azure_id":"` + testVM(0) + `"`
	raw := `{"version":0,"controller":"owner","machines":[{` + pair + `,"hands_off":true,"reason":"maintenance","idle_s":0,"shutdown_protected":true}],"acquire":[{` + pair + `,"token_sha256":"` + digest + `"}]}`
	run := func(code int, want, cmd, input string, opts ...string) inventoryLine {
		t.Helper()
		c := newTestCLI(input)
		err := c.main(append([]string{"scaler", "handsoff", cmd, "--data-dir", dir}, opts...))
		visible := c.out.String() + c.errOut.String()
		if err != nil {
			visible += err.Error()
		}
		if strings.Contains(visible, token) || strings.Contains(visible, digest) {
			t.Fatal("credential in output")
		}
		lines := strings.Split(strings.TrimSpace(c.out.String()), "\n")
		var last inventoryLine
		for _, line := range lines {
			last = inventoryLine{}
			if err := json.Unmarshal([]byte(line), &last); err != nil || last.FormatVersion != 1 {
				t.Fatal("invalid wire format", err)
			}
		}
		if cliutil.Code(err) != code || last.Outcome != want || slices.Contains(opts, "--wait") && last.Phase != "final" {
			t.Fatalf("want %d %s, got %d %s %v", code, want, cliutil.Code(err), last.Outcome, err)
		}
		return last
	}
	run(5, "proof_refused", "set", strings.Replace(raw, digest, "short", 1), "--apply")
	run(2, "refused", "set", raw, "--apply", "--wait", "invalid")
	run(2, "refused", "set", strings.Replace(raw, `"version":0`, `"version":0,"version":1`, 1), "--apply")
	run(6, "version_changed", "set", strings.Replace(raw, `"version":0`, `"version":1`, 1), "--apply")
	run(1, "refused", "set", strings.Replace(raw, "owner", "scaler", 1), "--apply")
	c := newTestCLI(raw)
	c.stdout = lostReceipt{}
	if err := c.main([]string{"scaler", "handsoff", "set", "--data-dir", dir, "--apply"}); cliutil.Code(err) != 7 {
		t.Fatal("uncertain commit", err)
	}
	read := run(0, "ok", "show", "")
	got := run(0, "cleared", "set", raw, "--apply", "--wait", "1s")
	if read.Version != 1 || got.Version != 1 || read.Status[0].ExclusionID != got.Affected[0].ExclusionID {
		t.Fatal("lost response")
	}
	id := got.Affected[0].ExclusionID
	release := `{"version":1,` + pair + `,"exclusion_id":"` + id + `","token":"` + token + `"}`
	run(5, "proof_refused", "release", strings.Replace(release, token, digest, 1), "--apply")
	run(5, "proof_refused", "release", strings.Replace(release, `,"token":"`+token+`"`, "", 1), "--apply")
	run(0, "preview", "release", release)
	emergency := strings.Replace(release, `"token":"`+token+`"`, `"reason":"verified"`, 1)
	run(2, "refused", "break-glass", release, "--apply")
	run(0, "committed", "break-glass", emergency, "--apply")
	run(0, "already_released", "break-glass", emergency, "--apply")
	ended := run(5, "ended_by_break_glass", "release", release, "--apply")
	if !ended.Affected[0].Emergency || ended.Affected[0].ExclusionID != id || ended.Version != 2 {
		t.Fatal("wrong emergency history")
	}
	run(5, "exclusion_ended", "set", raw, "--apply", "--wait", "1s")
	dir = filepath.Join(t.TempDir(), "missing")
	run(4, "read_failed", "show", "")
}

func TestExclusionWaitScope(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	ctx := t.Context()
	st := l.e.st
	if _, err := st.AskHold(ctx, l.id[1], []scaler.Listener{{ID: 1}}, l.e.now()); err != nil {
		t.Fatal(err)
	}
	p.Machines[1].HandsOff, p.Machines[1].Reason = true, "repair"
	pending := l.publish(&p)
	var output bytes.Buffer
	wait := func(r store.HandsOffStatus, code int, want string) {
		t.Helper()
		output.Reset()
		err := waitHandsOff(st, r, time.Millisecond, json.NewEncoder(&output))
		var line inventoryLine
		if cliutil.Code(err) != code || json.Unmarshal(output.Bytes(), &line) != nil || line.Phase != "final" || line.Outcome != want {
			t.Fatal("wrong wait outcome", err, line.Outcome)
		}
	}
	wait(pending, 3, "timed_out")
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	clear := l.publish(&p)
	wait(clear, 0, "cleared")
	wait(pending, 9, "version_changed")
	clear.Affected[0].ExclusionID = "wrong"
	wait(clear, 9, "version_changed")
	clear.Affected[0].ExclusionID = clear.Status[0].ExclusionID
	l.exec("DELETE FROM settings WHERE key='scaler_handsoff'")
	wait(clear, 8, "read_failed")
}

func TestExclusionAlert(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "repair"
	got := l.publish(&p)
	ctx := t.Context()
	l.live(false, false)
	m := got.Status[0]
	at := l.e.now()
	release, err := l.e.st.BreakGlass(ctx, store.Release{Version: got.Version, MachineID: m.MachineID, AzureID: m.AzureID, ExclusionID: m.ExclusionID, Reason: "private_recovery"}, true, at)
	if err != nil {
		t.Fatal(err)
	}
	next := release.HandsOff
	next.Machines[0].HandsOff, next.Machines[0].Reason = true, "repair"
	_, digest := ownerExample(8)
	if _, err := l.e.st.SetHandsOff(ctx, next, false, at, store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest}); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		alerts, err := l.e.srv.scalerAlerts(ctx, l.e.now())
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, a := range alerts {
			if strings.Contains(a.Text, "private_recovery") {
				t.Fatal("reason in public alert")
			}
			if a.Code == "hands_off" && a.MachineID == m.MachineID && strings.Contains(a.Text, "Emergency release") {
				if a.Severity != "warning" || a.Since == nil || a.Since.Unix() != at.Unix() {
					t.Fatal("lost warning time")
				}
				found = true
			}
		}
		if found != want {
			t.Fatalf("emergency warning present %v", found)
		}
	}
	check(true)
	l.e.advance(24 * time.Hour)
	check(false)
}

func TestExclusionDowngrade(t *testing.T) {
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	set := api.DefaultScalerSettings()
	set.StartEnabled, set.StopEnabled = true, true
	if err := errors.Join(st.PutSetting(t.Context(), store.SettingScaler, set), st.Close()); err != nil {
		t.Fatal(err)
	}
	c := newTestCLI(`{"mode":"off"}`)
	if err := c.main([]string{"scaler", "set", "--data-dir", dir}); err != nil {
		t.Fatal(err)
	}
	st, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	off, err := st.ScalerSettings(t.Context())
	if err != nil || off.Mode != api.ScalerOff || off.StartEnabled || off.StopEnabled {
		t.Fatal("switches on after offline turn-off", err)
	}
}
