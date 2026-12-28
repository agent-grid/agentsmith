package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

func (e hoursEnv) closedStart(id string, sent, off int64) {
	e.t.Helper()
	e.exec(`INSERT INTO scaler_actions (machine_id, at, kind, action, stage, start_request, start_state, sent_at, ended_at, off_at, ended)
		VALUES (?, ?, 'auto', 'start', 'starting', ?, 'failed', ?, ?, ?, 'failed')`,
		id, sent, fmt.Sprintf("test-%s-%d", id, sent), sent, off, off)
}

func (e hoursEnv) charge(at int64, want int64) {
	e.t.Helper()
	got, err := e.VMComputeToday(e.t.Context(), Time(at), []string{"m_build-1"})
	if err != nil || got.StartSeconds["m_build-1"] != want || got.StartSeconds["m_build-2"] != 0 {
		e.t.Fatalf("at %v want %d seconds on build-1 only, got %+v, err=%v", Time(at), want, got, err)
	}
}

func TestStartChargeIntervals(t *testing.T) {
	e := newHoursEnv(t, "build-1", "build-2")
	const id = "m_build-1"
	price := 1.0
	if err := e.PutSetting(t.Context(), SettingVMPrices, []api.VMPrice{{Names: []string{"build-*"}, ComputeUSDPerHour: &price}}); err != nil {
		t.Fatal(err)
	}
	e.closedStart("m_build-2", costH0, costH0+3600)
	e.closedStart(id, costH0+600, costH0+1800)
	e.closedStart(id, costH0+900, costH0+1200) // contained
	e.closedStart(id, costH0+1500, costH0+3900)
	e.closedStart(id, costH0+4200, costH0+4800)
	e.charge(costH0+4500, 3600) // clip to the decision clock
	e.charge(costH0+5400, 3900)
	// Independent earlier hour, half the next hour and a complete
	// 30 minutes of the last hour already recorded. At most another
	// 1800 seconds are possible, all in the middle hour.
	for i, s := range []int{900, 1800, 1800} {
		e.exec("INSERT INTO machine_hours VALUES (?, ?, ?, 0)", id, costH0+int64(i-1)*3600, s)
	}
	for range 2 {
		got, err := e.VMComputeToday(t.Context(), Time(costH0+5400), []string{id, id})
		if err != nil || got.USD != 1.25 || got.StartSeconds[id] != 1800 {
			t.Fatal(got, err)
		}
	}
	// A live tail is positioned exactly, even across an hour boundary.
	e.exec("DELETE FROM machine_hours")
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on')", id, costH0+3300)
	e.charge(costH0+5400, 2700)
}

func TestStartChargeDay(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	midnight := vmcost.DayStart(Time(costH0)).Unix()
	e.closedStart("m_build-1", midnight-3600, midnight-2700)
	e.closedStart("m_build-1", midnight-1800, midnight+900)
	e.charge(midnight, 0)
	e.charge(midnight+3600, 900)
	e.charge(midnight+int64((24*time.Hour)/time.Second), 0)
}

func TestStartChargeExcluded(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	// Even plausible timestamps cannot turn a decision into a dispatch.
	for i, change := range []string{"kind='dry_run'", "start_state='never_sent'", "start_request='', refused='held'", "action='stop'", "off_at=0, ended_at=0, ended=''"} {
		sent := costH0 + int64(i)
		e.closedStart("m_build-1", sent, costH0+1200)
		e.exec("UPDATE scaler_actions SET "+change+" WHERE sent_at=?", sent)
	}
	e.charge(costH0+1800, 0)
}

func TestStartChargeReadError(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	e.exec("DROP TABLE scaler_actions")
	if _, err := e.VMComputeToday(t.Context(), Time(costH0), []string{"m_build-1"}); err == nil {
		t.Fatal("unreadable evidence treated as no exposure")
	}
}
