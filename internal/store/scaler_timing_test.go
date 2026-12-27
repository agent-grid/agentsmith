package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestScalerTimingUpgrade(t *testing.T) {
	all := migrations
	i := slices.IndexFunc(all, func(m string) bool { return strings.Contains(m, "ADD COLUMN called_at") })
	if i < 1 {
		t.Fatal("missing timing migration")
	}
	path := filepath.Join(t.TempDir(), "fleet.db")
	migrations = all[:i]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.DB.Exec(`INSERT INTO scaler_actions(at,machine_id,action,kind,refused,stage,sent_at,confirmed_at)
		VALUES (10,'build-1','start','auto','','confirmed',11,44),
		       (80,'build-1','stop','auto','','confirmed',81,95),
		       (90,'build-2','start','dry_run','','',0,0),
		       (91,'build-3','start','auto','held','',0,0)`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A dispatch observer cannot turn a simulation or refusal into a sample.
	if _, err := db.DB.Exec(`UPDATE scaler_actions SET tries=1,tried_at=90,sent_at=90 WHERE id IN (3,4)`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{3, 4} {
		if err := db.ObserveCall(t.Context(), id, Time(100), "", ScalerTrigger{ID: 1}); err != nil {
			t.Fatal(err)
		}
	}
	var calls, endpoints, first, last int
	err = db.DB.QueryRow(`SELECT COUNT(called_at),COUNT(running_at)+COUNT(ready_at)+COUNT(matching_at),
		MIN(NULLIF(sent_at,0)),MAX(CASE WHEN id<=2 THEN sent_at END) FROM scaler_actions`).Scan(&calls, &endpoints, &first, &last)
	if err != nil || calls != 0 || endpoints != 0 || first != 11 || last != 81 {
		t.Fatalf("calls %d, inferred %d, range %d to %d, %v", calls, endpoints, first, last, err)
	}
	if starts, err := db.WaitingStarts(t.Context(), time.Time{}); err != nil || len(starts) > 0 {
		t.Fatalf("cannot assign today's runners to an old start: %v %v", starts, err)
	}
}

func timingStart(t *testing.T) hoursEnv {
	t.Helper()
	e := newHoursEnv(t, "build-1")
	e.exec(`INSERT INTO scaler_actions(id,at,machine_id,action,kind,stage,sent_at,tried_at,tries)
		VALUES (1,?1,'m_build-1','start','auto','sent',?1,?1,1)`, costH0+100)
	if err := e.ObserveCall(t.Context(), 1, Time(costH0+100), "small", ScalerTrigger{ID: 1}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e hoursEnv) see(ready, matching int64) {
	e.t.Helper()
	var match time.Time
	if matching > 0 {
		match = Time(costH0 + matching)
	}
	if err := e.ObserveRunners(e.t.Context(), 1, Time(costH0+ready), match); err != nil {
		e.t.Fatal(err)
	}
}

func (e hoursEnv) wantTimes(call, running, ready, matching int64) {
	e.t.Helper()
	var got [4]int64
	if err := e.DB.QueryRow(`SELECT COALESCE(called_at-?1,0),COALESCE(running_at-?1,0),
		COALESCE(ready_at-?1,0),COALESCE(matching_at-?1,0) FROM scaler_actions WHERE id=1`, costH0).
		Scan(&got[0], &got[1], &got[2], &got[3]); err != nil {
		e.t.Fatal(err)
	}
	if want := [4]int64{call, running, ready, matching}; got != want {
		e.t.Errorf("call, running, ready, matching %v, want %v", got, want)
	}
}

func TestScalerTimingOverlap(t *testing.T) {
	e := timingStart(t)
	e.see(150, 0)
	e.see(142, 0)
	e.wantTimes(100, 0, 142, 0)
	e.see(150, 150)
	e.see(130, 135)
	e.see(125, 0)
	e.wantTimes(100, 0, 125, 135)
	// A job confirmed it before a direct read returned.
	e.exec(`UPDATE scaler_actions SET confirmed_at=?,stage='confirmed',ended='on'`, costH0+140)
	for _, at := range []int64{151, 144} {
		if err := e.ObserveRunning(t.Context(), 1, Time(costH0+at)); err != nil {
			t.Fatal(err)
		}
	}
	e.wantTimes(100, 144, 125, 135)
	e.exec(`INSERT INTO machine_power(machine_id,at,kind) VALUES('m_build-1',?,'off')`, costH0+141)
	if err := e.ObserveRunning(t.Context(), 1, Time(costH0+142)); err != nil {
		t.Fatal(err)
	}
	e.wantTimes(100, 144, 125, 135)
}

func TestScalerTimingRetry(t *testing.T) {
	e := timingStart(t)
	e.see(123, 0)
	e.exec(`UPDATE scaler_actions SET tries=2,tried_at=?`, costH0+200)
	if err := e.ObserveCall(t.Context(), 1, Time(costH0+201), "large", ScalerTrigger{ID: 2}); err != nil {
		t.Fatal(err)
	}
	e.see(130, 150)
	e.wantTimes(100, 0, 123, 0)
	e.see(235, 235)
	e.wantTimes(100, 0, 123, 235)
	var n int
	if err := e.DB.QueryRow(`SELECT COUNT(*) FROM scaler_actions WHERE vm_size='small' AND json_extract(trigger_json,'$.id')=1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("first trigger or size replaced: %d %v", n, err)
	}
}

func TestScalerTimingRollback(t *testing.T) {
	e := timingStart(t)
	e.Clock = func() time.Time { return Time(costH0 + 130) }
	e.exec(`UPDATE scaler_actions SET tries=2,tried_at=?,confirmed_at=?`, costH0+180, costH0+185)
	e.exec(`INSERT INTO scaler_actions(at,machine_id,action,kind,stage,sent_at,tried_at,tries,called_at)
		VALUES (?1,'m_build-2','stop','auto','sent',?1,?1,1,?1)`, costH0+160)
	e.see(190, 0)
	if err := e.RecordScaler(t.Context(), Time(costH0+130), "", struct{}{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.see(150, 155)
	if err := e.ObserveCall(t.Context(), 1, Time(costH0+155), "small", ScalerTrigger{ID: 1}); err != nil {
		t.Fatal(err)
	}
	if starts, err := e.WaitingStarts(t.Context(), time.Time{}); err != nil || len(starts) != 0 {
		t.Errorf("waiting after rollback: %v %v", starts, err)
	}
	var n int
	if err := e.DB.QueryRow(`SELECT COUNT(*) FROM scaler_actions WHERE timing_reset=1`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("actions retained with invalid timing: %d %v", n, err)
	}
}

// Ordinary time sync moves a clock by less than ClockSlack. That is not a reset.
func TestScalerTimingClockSlack(t *testing.T) {
	for _, tc := range []struct {
		back  time.Duration
		reset bool
	}{{ClockSlack, false}, {ClockSlack + time.Second, true}} {
		t.Run(tc.back.String(), func(t *testing.T) {
			e := timingStart(t)
			e.exec(`UPDATE scaler_actions SET confirmed_at=?`, costH0+130)
			now := Time(costH0 + 130).Add(-tc.back)
			e.Clock = func() time.Time { return now }
			if err := e.RecordScaler(t.Context(), now, "", struct{}{}, nil, nil); err != nil {
				t.Fatal(err)
			}
			var reset bool
			if err := e.DB.QueryRow(`SELECT timing_reset FROM scaler_actions WHERE id=1`).Scan(&reset); err != nil || reset != tc.reset {
				t.Fatalf("confirmed %v ahead of the clock: reset %v, %v", tc.back, reset, err)
			}
		})
	}
}

func TestScalerTimingBoot(t *testing.T) {
	e := timingStart(t)
	e.beat("build-1", 110, 0, 100)
	e.beat("build-1", 510, 0, 500)
	e.see(530, 530)
	e.wantTimes(100, 0, 0, 0)
}

func TestScalerTimingLate(t *testing.T) {
	e := timingStart(t)
	e.exec(`UPDATE scaler_actions SET confirmed_at=?1,running_at=?1,stage='confirmed',ended='failed',ended_at=?2`, costH0+120, costH0+720)
	for _, how := range []string{"gone", "failed"} {
		e.exec(`UPDATE scaler_actions SET ended=?,off_at=?`, how, costH0+720)
		e.see(730, 730)
		e.wantTimes(100, 120, 0, 0)
	}
	e.exec(`UPDATE scaler_actions SET off_at=0`)
	if got, err := e.WaitingStarts(t.Context(), time.Time{}); err != nil || len(got) != 1 {
		t.Errorf("waiting after timeout: %v, %v", got, err)
	}
	e.see(750, 760)
	e.wantTimes(100, 120, 750, 760)
	var ended string
	var end int64
	if err := e.DB.QueryRow(`SELECT ended,ended_at FROM scaler_actions WHERE id=1`).Scan(&ended, &end); err != nil || ended != "failed" || end != costH0+720 {
		t.Fatalf("timeout changed on late readiness: %q %d %v", ended, end, err)
	}
	if res, err := e.Janitor(t.Context(), Time(costH0+721).Add(ScalerRetention)); err != nil || res.ScalerActions != 1 {
		t.Fatalf("expired actions: %v %v", res, err)
	}
}

func TestScalerTimingConcurrentDecision(t *testing.T) {
	for _, failed := range []bool{false, true} {
		e := timingStart(t)
		decision := Time(costH0 + 130)
		e.Clock = func() time.Time { return Time(costH0 + 135) }
		// The follower confirms or fails the start while the decision
		// reads the fleet, before RecordScaler takes the write lock.
		finished := Time(costH0 + 131)
		if failed {
			if err := e.EndScalerAction(t.Context(), 1, finished, "failed", "no_effect", true); err != nil {
				t.Fatal(err)
			}
		} else if first, _, err := e.ConfirmScalerAction(t.Context(), api.ScalerAction{ID: 1, Action: "start"}, finished); err != nil || !first {
			t.Fatalf("confirmation: %t %v", first, err)
		}
		if err := e.RecordScaler(t.Context(), decision, "", struct{}{}, nil, nil); err != nil {
			t.Fatal(err)
		}
		var reset bool
		if err := e.DB.QueryRow(`SELECT timing_reset FROM scaler_actions WHERE id=1`).Scan(&reset); err != nil || reset {
			t.Errorf("spurious clock reset after failure=%t: %v", failed, err)
		}
		e.see(170, 175)
		if failed {
			e.wantTimes(100, 0, 0, 0)
		} else {
			e.wantTimes(100, 0, 170, 175)
		}
	}
}
