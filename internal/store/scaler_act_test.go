package store

import (
	"errors"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

func TestLinuxWakePermissionAtSend(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StartEnabled = api.ScalerDryRun, true
	set.Machines = []api.ScalerMachine{{MachineID: "m1", OS: "linux", LinuxWakeLabels: []string{"docs"}}}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	a := api.ScalerAction{MachineID: "m1", Action: "start", Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) || a.ID != 0 {
		t.Fatal(err, a)
	}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{WakeLabels: []string{"docs"}}); err != nil {
		t.Fatal(err)
	}
	set.Machines[0].LinuxWakeLabels = []string{"check"}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{WakeLabels: []string{"docs"}}); !errors.Is(err, ErrScalerSwitchedOff) || a.Tries != 1 {
		t.Fatal(err, a)
	}
}

func TestScalerWakeClaim(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StartEnabled = api.ScalerDryRun, true
	set.Machines = []api.ScalerMachine{{MachineID: "a"}, {MachineID: "b"}}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	a := api.ScalerAction{At: now, MachineID: "a", Action: "start", Takes: []string{"1"}}
	b := api.ScalerAction{At: now, MachineID: "b", Action: "start", Takes: []string{"1", "2"}}
	send := func(row *api.ScalerAction, want error) {
		t.Helper()
		if err := s.SendScalerAction(ctx, now, row, ScalerCheck{}); !errors.Is(err, want) {
			t.Fatalf("%s: got %v, want %v", row.MachineID, err, want)
		}
	}
	send(&a, nil)
	// An older start could check another job from the batch. Preserve
	// that assignment while open and after success, without changing
	// the list displayed for the original decision.
	if err := s.ObserveCall(ctx, a.ID, now, "", ScalerTrigger{ID: 3}); err != nil {
		t.Fatal(err)
	}
	if open, err := s.OpenScalerActions(ctx, now); err != nil || len(open) != 1 || len(open[0].Takes) != 2 || open[0].Takes[1] != "3" {
		t.Fatal(open, err)
	}
	if rows, err := s.ScalerActions(ctx, 1); err != nil || len(rows) != 1 || len(rows[0].Takes) != 1 {
		t.Fatal(rows, err)
	}
	legacy := api.ScalerAction{At: now, MachineID: "b", Action: "start", Takes: []string{"3"}}
	send(&legacy, ErrScalerClaimed)
	send(&a, nil) // same action can retry
	send(&b, ErrScalerClaimed)
	if err := s.EndScalerAction(ctx, a.ID, now, "on", "", false); err != nil {
		t.Fatal(err)
	}
	send(&b, ErrScalerClaimed)
	send(&legacy, ErrScalerClaimed)
	b.Takes = []string{"2"}
	send(&b, nil)
	if err := s.EndScalerAction(ctx, b.ID, now, "failed", "", false); err != nil {
		t.Fatal(err)
	}
	woken, _, err := s.ScalerWoken(ctx, now, true)
	if err != nil || !woken["1"] || !woken["3"] || woken["2"] {
		t.Fatalf("woken %v, %v", woken, err)
	}
}

func TestScalerWakeHistory(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1750000000, 0)
	rows := []api.ScalerAction{
		{At: now, Kind: api.ScalerAuto, Action: "start", MachineID: "a", Stage: ScalerConfirmed, Takes: []string{"1"}, Ended: scaler.EndDone, EndedAt: &now},
		{At: now, Kind: api.ScalerDryRun, Action: "start", MachineID: "b", Refused: scaler.Held, Takes: []string{"2"}, Ended: scaler.EndOn, EndedAt: &now},
	}
	if err := s.RecordScaler(ctx, now, "", struct{}{}, rows, nil); err != nil {
		t.Fatal(err)
	}
	for _, live := range []bool{false, true} {
		got, _, err := s.ScalerWoken(ctx, now, live)
		if err != nil || got["1"] || got["2"] == live {
			t.Errorf("real starts %v: covered %v, err %v", live, got, err)
		}
	}
}

// A stop is recorded once, at its first confirmation, and sent only while
// the switch is on and nothing else of the machine is under way.
func TestScalerActionRecordedOnce(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StopEnabled = api.ScalerDryRun, true
	set.Machines = []api.ScalerMachine{{MachineID: "m1"}, {MachineID: "m2"}}
	put := func() {
		t.Helper()
		if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
			t.Fatal(err)
		}
	}
	put()
	a := api.ScalerAction{MachineID: "m1", Action: "stop"}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); !errors.Is(err, ErrNoHold) || a.ID != 0 {
		t.Fatalf("sent without a hold: %+v, %v", a, err)
	}
	if rows, err := s.ScalerActions(ctx, 10); err != nil || len(rows) != 0 {
		t.Fatalf("a stop that was not sent left a row: %+v, %v", rows, err)
	}
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{Hold: h.ID}); !errors.Is(err, ErrNoPermit) || a.ID != 0 {
		t.Fatalf("sent without a permit: %+v, %v", a, err)
	}
	r, err := s.PermitStop(ctx, "m1", "", h.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	a.RequestID = r.ID
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{Hold: h.ID}); err != nil || a.ID == 0 || a.Tries != 1 {
		t.Fatalf("%+v, %v", a, err)
	}
	for _, other := range []api.ScalerAction{{MachineID: "m1", Action: "stop"}, {MachineID: "m2", Action: "start"}, {MachineID: "m3", Action: "stop"}} {
		if err := s.SendScalerAction(ctx, now, &other, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) {
			t.Errorf("%+v was sent: %v", other, err)
		}
	}
	set.StopEnabled = false
	put()
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); !errors.Is(err, ErrNoPermit) || a.Tries != 1 {
		t.Errorf("sent again: %+v, %v", a, err)
	}
	for i := range 3 {
		if _, _, err := s.ConfirmScalerAction(ctx, a, now.Add(time.Duration(i+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var at int64
	if err := s.DB.QueryRow(`SELECT COUNT(*), MIN(at) FROM machine_power WHERE kind = 'off'`).Scan(&n, &at); err != nil || n != 1 || at != now.Add(time.Minute).Unix() {
		t.Errorf("%d stops recorded, at %d, %v", n, at, err)
	}
	rows, err := s.ScalerActions(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].Ended != "off" || !rows[0].EndedAt.Equal(now.Add(time.Minute)) {
		t.Errorf("%+v, %v", rows, err)
	}
}

func TestSharedDisabledRegistration(t *testing.T) {
	s := openTokens(t)
	exec := func(q string) {
		t.Helper()
		if _, err := s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO machines (id,display_name,created_at,last_seen_at) VALUES ('m','build-1',1,2)")
	exec(`INSERT INTO runners (machine_id,root_hash,name,github_runner_id,listener,service_state,first_seen_at,last_seen_at,quiet_since,idle_at)
	VALUES ('m','a','build-a',10,1,'enabled',1,2,1,2),('m','b','build-b',11,0,'disabled',1,2,0,0)`)
	c := ScalerCheck{Listeners: []StopListener{
		{ID: 10, Root: "a", Name: "build-a"},
		{ID: 11, Root: "b", Name: "build-b", Disabled: true, Repos: []string{"acme/web"}},
	}}
	check := func() error { return c.recheckStop(t.Context(), s.DB, "m", time.Unix(1000, 0), 420) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if !c.HoldsStop("acme/web", 11, "", nil) {
		t.Fatal("ignored an assignment on a disabled registration")
	}
	for _, field := range []string{"service_state=''", "service_state='enabled'", "listener=1", "managed=1", "busy=1", "github_runner_id=12"} {
		exec("UPDATE runners SET " + field + " WHERE root_hash='b'")
		if err := check(); !errors.Is(err, ErrScalerWork) {
			t.Errorf("%s: %v", field, err)
		}
		exec("UPDATE runners SET service_state='disabled',listener=0,managed=0,busy=0,github_runner_id=11 WHERE root_hash='b'")
	}
	// A job last seen waiting for this machine holds the stop, but not once its
	// run has finished: only its end is not read yet.
	exec(`INSERT INTO runs (id,repo,status,run_attempt,created_at,updated_at) VALUES (1,'acme/web','in_progress',1,900,900)`)
	exec(`INSERT INTO jobs (id,run_id,repo,name,status,runner_id,labels_json,created_at) VALUES (1,1,'acme/web','test','queued',11,'[]',900)`)
	if err := check(); !errors.Is(err, ErrScalerWork) {
		t.Fatal("a waiting job", err)
	}
	// One created longer ago than any job runs holds it only when it was let go since (#686).
	exec("UPDATE jobs SET created_at=-600000")
	if err := check(); err != nil {
		t.Fatal("one queued for good", err)
	}
	for _, status := range []string{"queued", "in_progress"} {
		exec("UPDATE jobs SET released_at=900, status='" + status + "'")
		if err := check(); !errors.Is(err, ErrScalerWork) {
			t.Fatal("one let go after days", status, err)
		}
	}
	if w, err := s.RunnerWork(t.Context(), time.Unix(1000, 0), time.Unix(0, 0)); err != nil || len(w) != 1 || !w[0].Running {
		t.Fatalf("work of the job let go: %+v %v", w, err)
	}
	exec("UPDATE jobs SET created_at=900, released_at=NULL, status='queued'")
	exec("UPDATE runs SET status='completed'")
	if err := check(); err != nil {
		t.Fatal("a job of a finished run", err)
	}
	exec("UPDATE jobs SET status='in_progress'")
	if err := check(); !errors.Is(err, ErrScalerWork) {
		t.Fatal("one last seen running", err)
	}
	exec("DELETE FROM jobs")
	exec("DELETE FROM runners WHERE root_hash='b'")
	if err := check(); !errors.Is(err, ErrScalerWork) {
		t.Fatal("missing registration", err)
	}
}

// A competing send and a later failed replacement both spend the one
// alternative. A different job remains independent, including after restart.
func TestMissingListenerReplacementAtSend(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1750000000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StartEnabled = api.ScalerDryRun, true
	set.Machines = []api.ScalerMachine{{MachineID: "a"}, {MachineID: "b"}, {MachineID: "c"}}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	start := func(machine, job string, want error) api.ScalerAction {
		t.Helper()
		a := api.ScalerAction{At: now, MachineID: machine, Action: "start", Takes: []string{job}}
		if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); !errors.Is(err, want) {
			t.Fatalf("start %s: %v, want %v", machine, err, want)
		}
		return a
	}
	a := start("a", "1", nil)
	if _, _, err := s.ConfirmScalerAction(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordScaler(ctx, now, "", struct{}{}, nil, map[int64]ScalerEnd{a.ID: {How: scaler.EndMissing}}); err != nil {
		t.Fatal(err)
	}
	start("a", "1", ErrScalerClaimed)
	if woken, replace, err := s.ScalerWoken(ctx, now, true); err != nil || woken["1"] || replace["1"] != "a" {
		t.Fatal(woken, replace, err)
	}
	b := start("b", "1", nil)
	start("c", "1", ErrScalerClaimed)
	if err := s.SendScalerAction(ctx, now, &b, ScalerCheck{}); err != nil {
		t.Fatal("retry of the same row", err)
	}
	if err := s.EndScalerAction(ctx, b.ID, now, "failed", "no_effect", false); err != nil {
		t.Fatal(err)
	}
	start("c", "1", ErrScalerClaimed)
	woken, _, err := s.ScalerWoken(ctx, now, true)
	if err != nil || !woken["1"] || len(woken) != 1 {
		t.Fatal(woken, err)
	}
	start("c", "2", nil)
}

// A start that ended without a listener for each of its jobs keeps those it
// covers, and no others, up to the transaction before the next send.
func TestShortStartReleasesTheRestAtSend(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1750000000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StartEnabled = api.ScalerDryRun, true
	set.Machines = []api.ScalerMachine{{MachineID: "a"}, {MachineID: "b"}}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	var released map[int64][]string
	start := func(machine string, want error, jobs ...string) api.ScalerAction {
		t.Helper()
		a := api.ScalerAction{At: now, MachineID: machine, Action: "start", Takes: jobs}
		if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{ReleasedStarts: released}); !errors.Is(err, want) {
			t.Fatalf("start %s for %q: %v, want %v", machine, jobs, err, want)
		}
		return a
	}
	a := start("a", nil, "1", "2")
	released = map[int64][]string{a.ID: {"2"}}
	start("b", ErrScalerClaimed, "2") // not confirmed: nothing is released
	// Job 2 was the one checked right before the send.
	if _, err := s.DB.Exec(`UPDATE scaler_actions SET trigger_json='{"id":2}' WHERE id=?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ConfirmScalerAction(ctx, a, now); err != nil {
		t.Fatal(err)
	}
	// Late, still open, and only job 2 has no runner.
	start("b", ErrScalerClaimed, "1")
	start("b", ErrScalerClaimed, "1", "2")
	released = map[int64][]string{a.ID + 1: {"2"}, a.ID: {"1"}}
	start("b", ErrScalerClaimed, "2")
	released = nil
	start("b", ErrScalerClaimed, "2")
	if err := s.RecordScaler(ctx, now, "", struct{}{}, nil, map[int64]ScalerEnd{a.ID: {How: scaler.EndOn, Covers: []string{"1"}}}); err != nil {
		t.Fatal(err)
	}
	if woken, _, err := s.ScalerWoken(ctx, now, true); err != nil || !woken["1"] || woken["2"] {
		t.Fatal(woken, err)
	}
	start("b", ErrScalerClaimed, "1")
	start("b", ErrScalerClaimed, "1", "2")
	start("b", nil, "2")
}

// While Azure says that the VM of a start does not run, no runner on a list
// ends that start: it still holds its place, and the machine may cost money.
func TestAStoppedVMKeepsItsStartOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		request, power string
		ends           bool
	}{
		"stopped":         {"r1", "stopped", false},
		"not read":        {"r1", "unknown", false},
		"running":         {"r1", "running", true},
		"never looked at": {"r1", "", true},
		"no enrolled one": {"", "stopped", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTokens(t)
			ctx, now := t.Context(), time.Unix(1750000000, 0)
			if err := s.RecordScaler(ctx, now, "", 1, []api.ScalerAction{{At: now, MachineID: "a", Action: "start", Kind: api.ScalerAuto, Stage: ScalerConfirmed}}, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`UPDATE scaler_actions SET confirmed_at=?, start_request=?, start_power=?`, now.Unix(), tc.request, tc.power); err != nil {
				t.Fatal(err)
			}
			for _, how := range []string{scaler.EndMissing, scaler.EndOn} {
				var prev string
				if err := s.DB.QueryRow(`SELECT value_json FROM state WHERE key=?`, stateScaler).Scan(&prev); err != nil {
					t.Fatal(err)
				}
				if err := s.RecordScaler(ctx, now, prev, 2, nil, map[int64]ScalerEnd{1: {How: how}}); err != nil {
					t.Fatal(err)
				}
				var ended bool
				if err := s.DB.QueryRow(`SELECT ended_at<>0 FROM scaler_actions`).Scan(&ended); err != nil || ended != tc.ends {
					t.Fatalf("%s: ended %v, want %v: %v", how, ended, tc.ends, err)
				}
			}
		})
	}
}

// A job that succeeded or was skipped is never lost, even when GitHub's clock puts
// its completion after the stop ended on this server's clock.
func TestScalerLostJobSucceededAfterStop(t *testing.T) {
	s := openTokens(t)
	ctx := t.Context()
	// The stop ended at 120; the job began before it and GitHub says it
	// ended at 121.
	if _, err := s.DB.Exec(`INSERT INTO scaler_actions
		(at, machine_id, kind, action, stage, tried_at, ended_at, ended)
		VALUES (100, 'm1', 'auto', 'stop', 'sent', 100, 120, 'off')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO jobs
		(id, run_id, repo, name, status, conclusion, created_at, started_at, completed_at, machine_id)
		VALUES (1, 1, 'acme/web', 'build', 'completed', 'success', 90, 110, 121, 'm1')`); err != nil {
		t.Fatal(err)
	}
	for _, conclusion := range []string{"success", "skipped"} {
		if _, err := s.DB.Exec(`UPDATE jobs SET conclusion = ?`, conclusion); err != nil {
			t.Fatal(err)
		}
		found, err := s.MarkScalerLostJobs(ctx, time.Unix(200, 0))
		if err != nil || found != 0 {
			t.Fatalf("%s: found %d, err %v, want no lost job", conclusion, found, err)
		}
		var lost string
		if err := s.DB.QueryRow(`SELECT lost_job FROM scaler_actions`).Scan(&lost); err != nil || lost != "" {
			t.Fatalf("%s: lost_job %q, err %v", conclusion, lost, err)
		}
	}
	// The same shape with a failure is still lost.
	if _, err := s.DB.Exec(`UPDATE jobs SET conclusion = 'failure'`); err != nil {
		t.Fatal(err)
	}
	found, err := s.MarkScalerLostJobs(ctx, time.Unix(200, 0))
	if err != nil || found != 1 {
		t.Fatalf("found %d, err %v, want the failed job lost", found, err)
	}
}
