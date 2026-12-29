//go:build !windows

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/mcp"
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
	st, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	previouslyVerified(t, st, "build-1", testVM(0))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	token, digest := ownerExample(0)
	pair := `"machine_id":"build-1","azure_id":"` + testVM(0) + `"`
	raw := `{"version":0,"controller":"owner","machines":[{` + pair + `,"hands_off":true,"reason":"maintenance","idle_s":0,"shutdown_protected":true}],"acquire":[{` + pair + `,"token_sha256":"` + digest + `"}]}`
	run := func(code int, want, cmd, input string, opts ...string) inventoryLine {
		t.Helper()
		c := historyCLI(input, nil)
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
	c := historyCLI(raw, nil)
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
	if _, err := st.AskHold(ctx, l.id[1], []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, l.e.now(), nil); err != nil {
		t.Fatal(err)
	}
	p.Machines[1].HandsOff, p.Machines[1].Reason = true, "repair"
	pending := l.publish(&p)
	var output bytes.Buffer
	wait := func(r store.HandsOffStatus, code int, want string) {
		t.Helper()
		output.Reset()
		err := historyCLI("", nil).waitHandsOff(st, r, time.Millisecond, json.NewEncoder(&output))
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
	// Two emergency releases in the same second, followed by a new
	// exclusion with a missing shutdown attestation. All three warnings
	// must coexist, even after the ordinary one has been dismissed.
	next := release.HandsOff
	acquire := func(seed int, protected bool) store.HandsOffStatus {
		t.Helper()
		next.Machines[0].HandsOff, next.Machines[0].Reason = true, "repair"
		next.Machines[0].ShutdownProtected = protected
		_, digest := ownerExample(seed)
		opts := store.HandsOffOptions{Apply: true, WithdrawShutdown: !protected}
		out, err := l.e.st.ChangeHandsOff(ctx, next, opts, at, store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	second := acquire(8, true)
	id := second.Status[0].ExclusionID
	release, err = l.e.st.BreakGlass(ctx, store.Release{Version: second.Version, MachineID: m.MachineID, AzureID: m.AzureID, ExclusionID: id, Reason: "private_recovery"}, true, at)
	if err != nil {
		t.Fatal(err)
	}
	next = release.HandsOff
	active := "active-" + acquire(9, false).Status[0].ExclusionID
	check := func(events ...string) {
		t.Helper()
		alerts := decode[api.Overview](t, l.e.mustStatus(200, "GET", "/api/ui/overview", nil)).ScalerAlerts
		var got []string
		for _, a := range alerts {
			if strings.Contains(a.Text, "private_recovery") {
				t.Fatal("reason in public alert")
			}
			if a.Code == "hands_off" && a.MachineID == m.MachineID {
				emergency := strings.Contains(a.Text, "Emergency release")
				if emergency != (a.EventID != active) || emergency && (a.Severity != "warning" || a.Since == nil || a.Since.Unix() != at.Unix()) {
					t.Fatal("lost emergency identity or warning time")
				}
				got = append(got, a.EventID)
			}
		}
		slices.Sort(got)
		slices.Sort(events)
		if !slices.Equal(got, events) {
			t.Fatalf("overview events %v, want %v", got, events)
		}
		att, err := l.e.srv.attention(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, it := range att.Items {
			if it.Kind == mcp.KindScaler && it.Evidence.ScalerCode == "hands_off" && it.Subject.Machine != nil && it.Subject.Machine.ID == m.MachineID {
				ids = append(ids, it.ID)
			}
		}
		base := mcp.KindScaler + ":hands_off:" + m.MachineID
		want := make([]string, len(events))
		for i, event := range events {
			want[i] = strings.TrimSuffix(base+":"+event, ":")
		}
		slices.Sort(ids)
		if !slices.Equal(ids, want) {
			t.Fatalf("MCP ids %v, want %v", ids, want)
		}
	}
	check(active, m.ExclusionID, id)
	check(active, m.ExclusionID, id)
	l.e.advance(24 * time.Hour)
	check(active)
}

func TestExclusionDowngrade(t *testing.T) {
	// Keep the read-only verification in SPEC §10 usable even if no
	// settings were ever saved and the CLI rightly writes nothing.
	const query = `SELECT CASE WHEN count(*)=0 THEN 'defaults' WHEN json_extract(value_json,'$.mode')='off' AND json_type(value_json,'$.start_enabled')='false' AND json_type(value_json,'$.stop_enabled')='false' THEN 'off' ELSE 'check' END FROM settings WHERE key='scaler'`
	for _, want := range []string{"defaults", "off"} {
		t.Run(want, func(t *testing.T) {
			dir := initForTest(t)
			st, err := openStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			if want == "off" {
				set := api.DefaultScalerSettings()
				set.StartEnabled, set.StopEnabled = true, true
				if err := st.PutSetting(t.Context(), store.SettingScaler, set); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.Close(); err != nil {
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
			var got string
			if err := st.DB.QueryRow(query).Scan(&got); err != nil || got != want {
				t.Fatalf("restore check got %s, want %s: %v", got, want, err)
			}
			if err := st.PutSetting(t.Context(), store.SettingScaler, map[string]any{"mode": "off", "start_enabled": false, "stop_enabled": "false"}); err != nil {
				t.Fatal(err)
			}
			if err := st.DB.QueryRow(query).Scan(&got); err != nil || got != "check" {
				t.Fatal("invalid switch passed the restore check", got, err)
			}
		})
	}
}

func TestExclusionPermissions(t *testing.T) {
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := store.HandsOff{Controller: "owner", Machines: []store.Restriction{{MachineID: "build-1", AzureID: testVM(0), ShutdownProtected: true}}}
	set := api.DefaultScalerSettings()
	set.Machines = []api.ScalerMachine{{MachineID: "build-1", AzureID: testVM(0)}}
	if err := st.PutSetting(t.Context(), store.SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	_, err = st.SetHandsOff(t.Context(), p, false, time.Now())
	if err := errors.Join(err, st.Close()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, dbFileName+".handsoff")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	verify := func(path string, mode os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("want mode %o, got %v: %v", mode, info, err)
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
			t.Fatal("checkpoint bytes changed", err)
		}
	}
	report := serverDoctor(t.Context(), dir, func(context.Context, string) (healthInfo, error) { return healthInfo{}, nil })
	if check := doctorCheck(report, "server.data_dir"); check.Status != api.CheckFail || !strings.Contains(check.Message, dbFileName+".handsoff") {
		t.Fatalf("doctor missed checkpoint permissions: %+v", check)
	}
	verify(path, 0644)
	show := func() error { return newTestCLI("").main([]string{"scaler", "handsoff", "show", "--data-dir", dir}) }
	if err := show(); err != nil {
		t.Fatal("matching checkpoint refused", err)
	}
	verify(path, 0600)
	target := path + ".saved"
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if show() == nil {
		t.Fatal("accepted symlink")
	}
	verify(target, 0644)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if show() == nil {
		t.Fatal("accepted directory")
	}
}
