//go:build !windows

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

const exampleIdentity = "00000000-0000-4000-8000-00000000000a"

type historyReader struct {
	machinePower
	vm     azureVM
	during func()
	err    error
}

func (p *historyReader) Read(ctx context.Context, vm string) (azureVM, error) {
	if p.during != nil {
		p.during()
	}
	return p.vm, p.err
}

func historyCLI(raw string, reader *historyReader) *testCLI {
	c := newTestCLI(raw)
	if reader == nil {
		reader = &historyReader{vm: azureVM{UniqueID: exampleIdentity, Power: vmDeallocated}}
	}
	c.historyPower = func(api.ScalerAzure) (machinePower, error) { return reader, nil }
	return c
}

func previouslyVerified(t *testing.T, st *store.Store, id, vm string) {
	t.Helper()
	if _, err := st.DB.Exec("INSERT OR IGNORE INTO machines(id,display_name,created_at) VALUES(?,?,1)", id, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO scaler_history SELECT id,?,created_at,?,98000,'owner','records','none',95000,97000 FROM machines WHERE id=?`, vm, exampleIdentity, id); err != nil {
		t.Fatal(err)
	}
}

func historyPair(t *testing.T) (string, string) {
	t.Helper()
	dir := initForTest(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	set := api.DefaultScalerSettings()
	set.Machines = []api.ScalerMachine{{MachineID: "build-1", AzureID: testVM(0)}}
	if err := st.PutSetting(t.Context(), store.SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec("INSERT INTO machines(id,display_name,created_at) VALUES('build-1','Build',1)"); err != nil {
		t.Fatal(err)
	}
	_, digest := ownerExample(0)
	pair := `"machine_id":"build-1","azure_id":"` + testVM(0) + `"`
	return dir, `{"version":0,"controller":"owner","machines":[{` + pair + `,"hands_off":true,"reason":"maintenance","idle_s":0,"shutdown_protected":true}],"acquire":[{` + pair + `,"expected_power":"running","token_sha256":"` + digest + `"}]}`
}

func historyRun(t *testing.T, dir string, p *historyReader, code int, input string, args ...string) inventoryLine {
	t.Helper()
	c := historyCLI(input, p)
	c.now = func() time.Time { return time.Unix(97000, 0) }
	err := c.main(append(append([]string{"scaler", "handsoff"}, args...), "--data-dir", dir))
	if cliutil.Code(err) != code {
		t.Fatalf("want %d got %d: %v", code, cliutil.Code(err), err)
	}
	lines := strings.Split(strings.TrimSpace(c.out.String()), "\n")
	var got inventoryLine
	for i, s := range lines {
		got = inventoryLine{}
		if err := json.Unmarshal([]byte(s), &got); err != nil {
			t.Fatal(err)
		}
		if i < len(lines)-1 && strings.Contains(s, "protected_clear") {
			t.Fatal("intermediate clearance")
		}
	}
	return got
}

func TestExclusionHistoryCommand(t *testing.T) {
	dir, raw := historyPair(t)
	v := `{"version":1,"machine_id":"build-1","azure_id":"` + testVM(0) + `","vm_id":"` + exampleIdentity + `","verified_by":"person","evidence":"log","other_writers":"settled","all_requests_resolved":true,"quiet_until":95000,"activity_read_at":97000}`
	pending := historyRun(t, dir, nil, 8, raw, "set", "--apply", "--wait", "1s")
	if pending.Status[0].BlockedBy != "history_unverified" || pending.Status[0].HistoryMissing == "" {
		t.Fatal("no history warning")
	}
	historyRun(t, dir, nil, 2, strings.Replace(v, `"evidence":"log",`, "", 1), "verify-history", "--apply")
	historyRun(t, dir, nil, 1, strings.Replace(v, "97000", "96999", 1), "verify-history", "--apply")
	historyRun(t, dir, nil, 0, v, "verify-history")
	if got := historyRun(t, dir, nil, 0, "", "show"); got.Version != 1 || got.Status[0].State != "blocked" {
		t.Fatal("preview applied")
	}
	if got := historyRun(t, dir, nil, 0, v, "verify-history", "--apply"); got.Version != 2 || got.Status[0].State == "protected_clear" {
		t.Fatal("verification itself gave clearance")
	}
	reader := &historyReader{vm: azureVM{UniqueID: exampleIdentity, Power: vmRunning}}
	got := historyRun(t, dir, reader, 0, raw, "set", "--wait", "1s", "--apply")
	if got.Version != 2 || got.CommittedVersion != 1 || got.Outcome != "cleared" || got.Status[0].ExclusionID != pending.Affected[0].ExclusionID || got.Status[0].OtherWriters != "settled" || !strings.Contains(got.Note, "separate controllers") {
		t.Fatal("replay after verification")
	}
	reader.during = func() {
		reader.during = nil
		st, err := openStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.SetHandsOff(t.Context(), got.HandsOff, false, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if got := historyRun(t, dir, reader, 9, raw, "set", "--wait", "1s", "--apply"); got.Outcome != "version_changed" {
		t.Fatal("changed inventory cleared")
	}
}

func TestExclusionHistoryBatch(t *testing.T) {
	l := waiting(t)
	p := l.inventory()
	var proofs []store.Acquisition
	for i := range 2 {
		m := &p.Machines[i]
		m.HandsOff, m.Reason = true, "maintenance"
		_, digest := ownerExample(i)
		proofs = append(proofs, store.Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: digest, ExpectedPower: "running"})
	}
	st := l.e.st
	r, err := st.SetHandsOff(t.Context(), p, false, l.e.now(), proofs...)
	if err != nil {
		t.Fatal(err)
	}
	reader := &historyReader{vm: azureVM{UniqueID: exampleIdentity, Power: vmRunning}}
	var clients, reads int
	c := newTestCLI("")
	c.historyPower = func(api.ScalerAzure) (machinePower, error) { clients++; return reader, nil }
	reader.during = func() {
		reads++
		if reads == 2 {
			reader.vm.Power = vmStopped
		}
	}
	var buf bytes.Buffer
	err = c.waitHandsOff(st, r, time.Second, json.NewEncoder(&buf))
	var got inventoryLine
	if cliutil.Code(err) != inventoryBlocked || json.Unmarshal(buf.Bytes(), &got) != nil || got.Outcome != "blocked" || clients != 1 || reads != 2 || len(got.Affected) != 2 || got.Status[1].ObservedPower != "stopped" || got.Status[1].State != "blocked" {
		t.Fatal("second VM changed before final read", err, clients, reads)
	}
}

func TestExclusionHistoryPower(t *testing.T) {
	dir, raw := historyPair(t)
	bad := strings.Replace(raw, `"running"`, `"on"`, 1)
	historyRun(t, dir, nil, 2, bad, "set")
	historyRun(t, dir, nil, 2, bad, "set", "--apply")
	if got := historyRun(t, dir, nil, 0, "", "show"); got.Version != 0 {
		t.Fatal("accepted malformed expected power")
	}

	l := waiting(t)
	p := l.inventory()
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	v := l.publish(&p)
	for _, expected := range []string{"", "stopped", "deallocated", "running"} {
		l.exec("UPDATE scaler_exclusions SET expected_power=? WHERE id=?", expected, v.Affected[0].ExclusionID)
		for _, power := range []azurePowerState{vmRunning, vmDeallocated, vmStopped, vmStarting, vmStopping, vmUnknown} {
			for _, unique := range []string{exampleIdentity, "", "00000000-0000-4000-8000-00000000000b", "read_error"} {
				reader := &historyReader{vm: azureVM{Power: power, UniqueID: unique}}
				if unique == "read_error" {
					reader.err = errors.New("unavailable")
				}
				r, err := l.e.st.ReadHandsOff(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				out, err := historyCLI("", reader).liveReceipt(t.Context(), l.e.st, r, v.Affected)
				if err != nil {
					t.Fatal(err)
				}
				got := out.Status[0]
				stable := power == vmRunning || power == vmDeallocated || power == vmStopped
				want := stable && unique == exampleIdentity && (expected == "" || expected == string(power))
				if (got.State == "protected_clear") != want || got.ExpectedPower != expected || unique == exampleIdentity && got.ObservedPower != string(power) || !want && got.HistoryMissing == "" {
					t.Fatal(expected, power, unique, got)
				}
			}
		}
	}
}

func TestExclusionWithdraw(t *testing.T) {
	dir, raw := historyPair(t)
	historyRun(t, dir, nil, 0, raw, "set", "--apply")
	next := strings.Replace(strings.Split(raw, `,"acquire"`)[0]+"}", `"version":0`, `"version":1`, 1)
	next = strings.Replace(next, `"shutdown_protected":true`, `"shutdown_protected":false`, 1)
	historyRun(t, dir, nil, 1, next, "set")
	historyRun(t, dir, nil, 1, next, "set", "--apply")
	historyRun(t, dir, nil, 2, "", "show", "--withdraw-shutdown")
	historyRun(t, dir, nil, 0, next, "set", "--withdraw-shutdown")
	if got := historyRun(t, dir, nil, 0, "", "show"); got.Version != 1 || !got.Machines[0].ShutdownProtected {
		t.Fatal("implicit withdrawal")
	}
	got := historyRun(t, dir, nil, 0, next, "set", "--apply", "--withdraw-shutdown")
	if got.Version != 2 || got.Machines[0].ShutdownProtected || !strings.Contains(got.Status[0].BlockedBy, "shutdown") {
		t.Fatal("explicit withdrawal")
	}
}

func TestExclusionRepeatWait(t *testing.T) {
	dir, raw := historyPair(t)
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	p, _, err := inventory(raw)
	if err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = false, ""
	if _, err := st.SetHandsOff(ctx, p, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	p.Version, p.Controller = 1, "scaler"
	if _, err := st.SetHandsOff(ctx, p, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	previouslyVerified(t, st, "build-1", testVM(0))
	h, err := st.AskHold(ctx, "build-1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	raw = strings.Replace(strings.Replace(raw, `"version":0`, `"version":2`, 1), "owner", "scaler", 1)
	var id string
	for i := range 2 {
		start := time.Now()
		line := historyRun(t, dir, nil, 3, raw, "set", "--apply", "--wait", "80ms")
		if time.Since(start) < 80*time.Millisecond || line.Phase != "final" || line.Outcome != "timed_out" || line.Version != 3 || len(line.Affected) != 1 || line.Affected[0].ExclusionID == "" || i == 1 && line.Affected[0].ExclusionID != id {
			t.Fatal("short or changed wait")
		}
		id = line.Affected[0].ExclusionID
	}
	if err := st.ReleaseHold(ctx, h.ID, time.Now(), "test"); err != nil {
		t.Fatal(err)
	}
	if err := st.CloseHold(ctx, h.ID, time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	reader := &historyReader{vm: azureVM{Power: vmRunning, UniqueID: exampleIdentity}}
	got := historyRun(t, dir, reader, 0, raw, "set", "--apply", "--wait", "1s")
	if got.Affected[0].ExclusionID != id || got.Outcome != "cleared" || got.Version != 3 {
		t.Fatal("lost exclusion")
	}
}

// End the sender goroutine after acceptance, before the reply is journaled.
type crashPower struct{ machinePower }

func (p crashPower) StartOnce(ctx context.Context, id, req string, look func() bool) azureStop {
	r := p.machinePower.StartOnce(ctx, id, req, look)
	if r.Sent {
		runtime.Goexit()
	}
	return r
}
func (p crashPower) DeallocateOnce(ctx context.Context, id, req string, look func() bool) azureStop {
	r := p.machinePower.DeallocateOnce(ctx, id, req, look)
	if r.Sent {
		runtime.Goexit()
	}
	return r
}

func TestExclusionCrash(t *testing.T) {
	for _, action := range []string{"start", "deallocate"} {
		t.Run(action, func(t *testing.T) {
			makeFixture := waiting
			if action == "deallocate" {
				makeFixture = idling
			}
			l := makeFixture(t)
			p := l.inventory()
			l.az.set(func() { l.az.quiet = true })
			l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return crashPower{l.az}, nil }
			l.scalerFixture.minute()
			l.e.srv.Wait()
			l.wantSent(action + " 1")
			p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
			r := l.publish(&p)
			if r.Status[0].State != "protected_pending" {
				t.Fatal("clear after crash")
			}
			if action == "start" && (len(r.Starts) != 1 || r.Starts[0].State != store.StartSending) {
				t.Fatal("reply was saved")
			}
			if action == "deallocate" {
				if state, _ := l.request(); state != store.StopPossiblySent {
					t.Fatal(state)
				}
			}
			l.e.srv = l.restart()
			l.e.advance(91 * 24 * time.Hour)
			if _, err := l.e.st.Janitor(t.Context(), l.e.now()); err != nil {
				t.Fatal(err)
			}
			l.look()
			l.wantSent(action + " 1")
			got, err := l.e.st.ReadHandsOff(t.Context())
			if err != nil || got.Status[0].State != "protected_pending" || got.Status[0].VerifiedAt != 0 || len(got.Status[0].Open) == 0 {
				t.Fatal("lost unresolved work", err)
			}
			var n int
			if err := l.e.st.DB.QueryRow("SELECT COUNT(*) FROM scaler_history WHERE machine_id=?", l.id[0]).Scan(&n); err != nil || n != 1 {
				t.Fatal("verification pruned", err)
			}
		})
	}
}

func TestExclusionSettlementCommand(t *testing.T) {
	for _, at := range []string{"staging", "commit", "operation", "output"} {
		t.Run(at, func(t *testing.T) {
			dir, raw := historyPair(t)
			first := historyRun(t, dir, nil, 0, raw, "set", "--apply")
			st, err := openStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			previouslyVerified(t, st, "build-1", testVM(0))
			op := ""
			if at == "operation" {
				op = "example" // a recorded operation keeps history, so no file is written
			}
			if _, err := st.DB.Exec(`INSERT INTO scaler_actions(at,machine_id,azure_id,action,kind,stage,sent_at,start_request,start_state,start_operation)
 VALUES(1,'build-1',?,'start','auto','sent',1,'example','unknown',?)`, testVM(0), op); err != nil {
				t.Fatal(err)
			}
			c := newTestCLI("")
			c.historyPower = func(api.ScalerAzure) (machinePower, error) {
				return &fakePower{vm: map[string]azureVM{testVM(0): {Power: vmDeallocated}}, state: azureOperationFailed}, nil
			}
			code, outcome := 7, "unknown"
			switch at {
			case "staging":
				code, outcome = 1, "refused"
				_, err = st.DB.Exec(`CREATE TRIGGER refuse_checkpoint BEFORE INSERT ON scaler_checkpoint
 BEGIN SELECT RAISE(ABORT,'cannot stage checkpoint'); END`)
			case "commit", "operation":
				// Fail only at COMMIT, after the audit and any file publication.
				_, err = st.DB.Exec(`CREATE TABLE fault(id TEXT REFERENCES machines(id) DEFERRABLE INITIALLY DEFERRED);
 CREATE TRIGGER fail_commit AFTER INSERT ON audit_log WHEN NEW.action='scaler_start_failed'
 BEGIN INSERT INTO fault VALUES('missing'); END`)
			case "output":
				c.stdout = lostReceipt{}
			}
			if err != nil {
				t.Fatal(err)
			}
			err = c.main([]string{"scaler", "handsoff", "settle-start", "--data-dir", dir, "--request-id", "example", "--confirm-failed", "--apply"})
			if cliutil.Code(err) != code {
				t.Fatalf("want exit %d, got %d: %v", code, cliutil.Code(err), err)
			}
			var line inventoryLine
			if at != "output" && (json.Unmarshal(c.out.Bytes(), &line) != nil || line.Phase != "final" || line.Outcome != outcome) {
				t.Fatalf("want final %s, got %s", outcome, c.out.String())
			}
			var audits, proofs int
			if err := st.DB.QueryRow(`SELECT (SELECT count(*) FROM audit_log WHERE action='scaler_start_failed'),
 (SELECT count(*) FROM scaler_history WHERE machine_id='build-1' AND verified_at=98000)`).Scan(&audits, &proofs); err != nil {
				t.Fatal(err)
			}
			got, err := st.ReadHandsOff(t.Context())
			switch at {
			case "output":
				if err != nil || got.Version != first.Version+1 || len(got.Starts) != 0 || got.Status[0].BlockedBy != "history_unverified" || audits != 1 || proofs != 0 {
					t.Fatal("missing settlement after output failure", err)
				}
			case "commit":
				if !errors.Is(err, store.ErrRollback) || !got.Unreadable || audits != 0 || proofs != 1 {
					t.Fatal("expected a checkpoint ahead of the rolled-back database", err)
				}
			default:
				if err != nil || got.Version != first.Version || len(got.Starts) != 1 || got.Starts[0].State != store.StartUnknown || got.Status[0].State != "protected_pending" || proofs != 1 || audits != 0 {
					t.Fatal("rollback changed the start, inventory, proof or audit", err)
				}
			}
		})
	}
}
