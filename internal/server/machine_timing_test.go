package server

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestMachineTimingViews(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	m := e.seedFleet()[0].MachineID
	e.login()
	e.watch("acme/web")
	_, token := e.apiToken("read")
	now := e.now().UTC().Truncate(time.Second)
	sent := now.Add(-20 * time.Minute)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	get := func(q string) api.Overview {
		t.Helper()
		return decode[api.Overview](t, e.mustStatus(200, "GET", "/api/ui/overview?"+q, nil))
	}
	exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,refused,stage,sent_at,tries,skipped_tries)
		VALUES (?1,'auto','start',?2,'held','',0,0,0),(?1,'dry_run','stop',?2,'','',0,0,0),
		(?1,'auto','stop',?2,'','sent',?2,1,1)`, m, sent.Unix())
	if get("").MachineTiming != nil {
		t.Fatal("no calls yet")
	}
	exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tried_at,tries,ended,ready_at,matching_at,running_at,trigger_json,vm_size)
		VALUES (?1,'auto','start',?2-2,'confirmed',?2,?2,?2+61,2,'on',?2+130,?2+135,?2+100,'{"id":1}','Standard_X4_v2')`, m, sent.Unix())
	exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tries,ended,confirmed_at,due_at)
		VALUES (?1,'auto','stop',?2+298,'confirmed',?2+300,?2+300,1,'off',?2+325,?2+290),
		(?1,'auto','start',?2+400,'sent',?2+400,?2+400,3,'failed',0,0),
		(?1,'auto','start',?2+600,'confirmed',?2+600,NULL,1,'on',?2+650,0),
		(?1,'auto','stop',?2+900,'stopping',?2+900,?2+900,1,'',0,0)`, m, sent.Unix())
	// The trigger ran elsewhere. On this machine a cancelled job, a re-run
	// copy and a skipped job all have GitHub timestamps but never started.
	exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,run_attempt,created_at,first_waiting_at,started_at,runner_name,machine_id)
		VALUES (1,1,'acme/web','test','completed','success',1,?2-900,?2-150,?2+70,'other',NULL),
		(2,1,'acme/web','test','completed','cancelled',1,?2,NULL,?2+1,'',?1),
		(3,1,'acme/web','test','completed','success',2,?2+12,NULL,?2+2,'runner',?1),
		(4,1,'acme/web','test','completed','skipped',1,?2,NULL,?2+3,'runner',?1),
		(5,1,'acme/web','test','completed','success',1,?2,NULL,?2+350,'runner',?1)`, m, sent.Unix())
	history := func() []api.MachineTiming {
		t.Helper()
		return decode[api.MachineDetail](t, e.mustStatus(200, "GET", "/api/ui/machines/"+m, nil)).MachineTiming
	}
	if h := history(); len(h) != 5 || h[4].FirstJobAt != nil {
		t.Fatalf("job after a stop: %+v", h)
	}
	exec("UPDATE jobs SET started_at=? WHERE id=5", sent.Unix()+143)
	h := history()
	start, stop := h[4], h[3]
	if start.ID <= 0 || start.ID >= stop.ID || start.FirstJobAt == nil || !start.FirstJobAt.Equal(sent.Add(143*time.Second)) || start.WaitS == nil || *start.WaitS != 970 || start.CancelledWaiting || start.DurationS == nil || *start.DurationS != 130 || start.MatchingAt == nil || !start.MatchingAt.Equal(sent.Add(135*time.Second)) || !start.Slow || start.Tries != 2 || start.Source != "scaler" || start.VMSize != "Standard_X4_v2" {
		t.Fatalf("start: %+v", start)
	}
	if stop.DueAt == nil || stop.AzureAt == nil || stop.DurationS == nil || *stop.DurationS != 25 || stop.WaitS != nil || stop.FirstJobAt != nil || h[1].SentAt != nil || h[1].AzureAt != nil || h[1].AttemptAt == nil || !h[1].AttemptAt.Equal(sent.Add(600*time.Second)) || start.AttemptAt != nil {
		t.Fatalf("stop or unknown: %+v", h)
	}
	ov := get("window=1h&repos=acme%2Fweb")
	if ov.MachineTiming == nil || !slices.Contains(ov.FleetWide, "machine_timing") {
		t.Fatal("missing fleet scope")
	}
	a, b := ov.MachineTiming.Starts, ov.MachineTiming.Stops
	if a.Total != 3 || a.Measured != 1 || a.Retried != 2 || a.Failed != 1 || a.Unknown != 1 || a.Slow != 1 || a.P95S == nil || *a.P95S != 130 || b.Total != 2 || b.Measured != 1 || b.Pending != 1 || b.P50S == nil || *b.P50S != 25 {
		t.Fatalf("stats: %+v, %+v", a, b)
	}
	slot := func(from, to time.Time) *api.MachineTimingSummary {
		return decode[api.Overview](t, e.mustStatus(200, "GET", customOverviewURL(from, to), nil)).MachineTiming
	}
	if first := slot(sent, sent.Add(time.Minute)); first == nil || first.Starts.Measured != 1 || slot(sent.Add(-time.Minute), sent) != nil {
		t.Fatal("custom range must be half-open by send")
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want any
	}{
		{"fleet_summary", map[string]any{"window": "1h"}, ov.MachineTiming},
		{"get_machine", map[string]any{"machine": m}, h},
	} {
		got := e.mcpCall(token, c.tool, c.args)["machine_timing"]
		// Compare wire data, including omitted fields and both tool schemas.
		raw, _ := json.Marshal(c.want)
		var want any
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", c.tool, got, want)
		}
	}
	// A trigger that was held waits since it was let go (#781), never below 0.
	for let, want := range map[int64]int64{-30: 100, 71: 0} {
		exec("UPDATE jobs SET released_at=? WHERE id=1", sent.Unix()+let)
		if r := history()[4]; r.WaitS == nil || *r.WaitS != want {
			t.Errorf("let go %d s after the call: wait %v, want %v", let, r.WaitS, want)
		}
	}
	exec("UPDATE jobs SET released_at=NULL WHERE id=1")
	// The job's full wait follows the Jobs page, including a cancelled
	// trigger that never ran. Its end is not a job on this machine.
	exec("UPDATE jobs SET conclusion='cancelled',runner_name='',completed_at=? WHERE id=1", sent.Unix()+80)
	if r := history()[4]; !r.CancelledWaiting || r.WaitS == nil || *r.WaitS != 980 {
		t.Fatalf("cancelled while queued: %+v", r)
	}
	exec("UPDATE jobs SET released_at=? WHERE id=1", sent.Unix()+50)
	if r := history()[4]; !r.CancelledWaiting || r.WaitS == nil || *r.WaitS != 30 {
		t.Fatalf("let go, then cancelled while queued: %+v", r)
	}
	exec("UPDATE jobs SET completed_at=created_at,released_at=NULL WHERE id=1")
	if r := history()[4]; r.WaitS != nil {
		t.Fatalf("no wait recorded: %+v", r)
	}
}

func TestMachineTimingWindow(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.login()
	now := e.now().UTC().Truncate(time.Second)
	from := now.Add(-28 * 24 * time.Hour)
	// More than the 100 rows the Settings API reads. Include a very slow
	// last retry and keep it in the distribution as well as its own count.
	_, err := e.st.DB.Exec(`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<100)
		INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tries,ended,ready_at)
		SELECT 'build-1','auto','start',?1+i*300,'confirmed',?1+i*300,?1+i*300,1+(i=100),'on',?1+i*300+10+i+(i=100)*1000 FROM n`, from.Unix())
	if err != nil {
		t.Fatal(err)
	}
	// Actions outlive raw samples. The whole day is outside raw retention.
	get := func(path string) *api.MachineTimingSummary {
		t.Helper()
		return decode[api.Overview](t, e.mustStatus(200, "GET", path, nil)).MachineTiming
	}
	for _, path := range []string{customOverviewURL(from, from.Add(24*time.Hour)), "/api/ui/overview?window=90d"} {
		s := get(path)
		if s == nil || s.Starts.Total != 101 || s.Starts.Slow != 1 || s.Starts.Retried != 1 || deref(s.Starts.P50S) != 60.0 || deref(s.Starts.P95S) != 105.0 || s.Stops.P50S != nil {
			t.Fatalf("window %s: %+v", path, s)
		}
	}
	h, err := e.srv.recentMachineTiming(t.Context(), "build-1", now)
	if err != nil || len(h) != 12 || *h[0].DurationS != 1110 {
		t.Fatalf("recent: %+v %v", h, err)
	}
	// A range spanning raw expiry keeps both sides of the boundary.
	cut := now.Add(-store.SampleRetention)
	_, err = e.st.DB.Exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tries,ended,confirmed_at)
		VALUES ('build-2','auto','stop',?1-60,'confirmed',?1-60,?1-60,1,'off',?1-40),
		       ('build-2','auto','stop',?1,'confirmed',?1,?1,1,'off',?1+30)`, cut.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if s := get(customOverviewURL(cut.Add(-time.Minute), cut.Add(time.Minute))); s == nil || s.Stops.Measured != 2 || deref(s.Stops.P50S) != 25.0 || s.Starts.Total != 0 {
		t.Fatalf("partly expired: %+v", s)
	}
}

func TestMachineTimingLate(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	now := e.now().UTC().Truncate(time.Second)
	exec := func(q string) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, now.Unix()-1200); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tries,ended,running_at,ready_at,matching_at)
		VALUES ('build-1','auto','start',?1,'confirmed',?1,?1,1,'failed',?1+50,?1+721,?1+735)`)
	exec(`INSERT INTO scaler_actions(machine_id,kind,action,at,stage,sent_at,called_at,tries,ended,confirmed_at,timing_reset)
		VALUES ('build-2','auto','stop',?1,'confirmed',?1,?1+100,1,'off',?1+115,1)`)
	exec(`INSERT INTO jobs(id,run_id,repo,name,status,conclusion,run_attempt,created_at,started_at,runner_name,machine_id)
		VALUES (1,1,'acme/web','test','completed','success',1,?1,?1+760,'runner','build-1')`)
	s, err := e.srv.machineTimingSummary(t.Context(), now.Add(-time.Hour), now, now)
	if err != nil || s == nil {
		t.Fatal(err)
	}
	if s.Starts.Failed != 1 || s.Starts.Slow != 1 || s.Starts.P50S != nil || s.Stops.Unknown != 1 || s.Stops.P95S != nil {
		t.Errorf("failure or rollback in percentiles: %+v", s)
	}
	check := func(wantJob bool) {
		t.Helper()
		h, err := e.srv.recentMachineTiming(t.Context(), "build-1", now)
		if err != nil || len(h) != 1 {
			t.Fatalf("history: %+v %v", h, err)
		}
		r := h[0]
		if (r.FirstJobAt != nil) != wantJob || r.Outcome != "failed" || r.DurationS == nil || *r.DurationS != 721 || !r.Slow {
			t.Errorf("late start: %+v", r)
		}
	}
	check(true)
	exec(`INSERT INTO machine_power(machine_id,at,kind) VALUES ('build-1',?1,'boot'),('build-1',?1+750,'boot')`)
	check(false)
}
