package store

import (
	"fmt"
	"math"
	"slices"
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
	got, err := e.VMComputeToday(e.t.Context(), vmcost.DayStart(Time(at), time.UTC), Time(at), []string{"m_build-1"}, nil)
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
		got, err := e.VMComputeToday(t.Context(), vmcost.DayStart(Time(costH0+5400), time.UTC), Time(costH0+5400), []string{id, id}, nil)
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
	midnight := vmcost.DayStart(Time(costH0), time.UTC).Unix()
	e.closedStart("m_build-1", midnight-3600, midnight-2700)
	e.closedStart("m_build-1", midnight-1800, midnight+900)
	e.charge(midnight, 0)
	e.charge(midnight+3600, 900)
	e.exec("UPDATE scaler_actions SET ended_at=? WHERE off_at>?", midnight-60, midnight)
	e.charge(midnight+3600, 900)
	e.charge(midnight+int64((24*time.Hour)/time.Second), 0)

	// Roll across midnight. Only today's 15 minutes belong to the
	// current day, already charged. Keep the previous day's positions
	// until the next day's roll replaces them.
	const id = "m_build-1"
	e.exec("INSERT INTO machine_tracks VALUES (?,?,?)", id, midnight-2000, vmcost.Off)
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, midnight-1800, id, midnight+900)
	e.roll()
	e.charge(midnight+3600, 0)
	// A day after 25 hours still finds the one before it, whole.
	next := midnight + 49*3600
	e.closedStart(id, next, next+600)
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, next, id, next+600)
	e.roll()
	var kept vmcost.Spans
	if _, err := e.GetState(t.Context(), "scaler_start_spans/"+id, &kept); err != nil || len(kept) != 2 || kept[0].End != midnight+900 {
		t.Fatalf("the day before is gone: %v, %v", kept, err)
	}
	later := midnight + 5*86400
	e.closedStart(id, later, later+900)
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, later, id, later+900)
	e.roll()
	e.charge(later+3600, 0)
	var spans []struct{ Start, End int64 }
	if ok, err := e.GetState(t.Context(), "scaler_start_spans/"+id, &spans); err != nil || !ok || len(spans) != 1 || spans[0].Start != later {
		t.Fatalf("old proof retained or new proof lost: %v, %v", spans, err)
	}
}

// What a machine cost before it was disconnected stays spent, its closed starts
// at their upper bound. An id that never was a machine counts nothing.
func TestStartChargeGone(t *testing.T) {
	e := newHoursEnv(t, "build-1", "build-2", "mac-1")
	price := 1.0
	if err := e.PutSetting(t.Context(), SettingVMPrices, []api.VMPrice{{Names: []string{"build-*"}, ComputeUSDPerHour: &price}}); err != nil {
		t.Fatal(err)
	}
	e.exec("INSERT INTO machine_hours VALUES ('m_build-1', ?, 1800, 0), ('m_build-2', ?, 3600, 0)", costH0, costH0)
	e.closedStart("m_build-1", costH0+3600, costH0+4500)
	e.closedStart("m_mac-1", costH0+3600, costH0+4500)
	now := Time(costH0 + 7200)
	for _, id := range []string{"m_build-1", "m_mac-1"} {
		if err := e.RevokeMachine(t.Context(), id, now); err != nil {
			t.Fatal(err)
		}
	}
	read := func(gone ...string) DayCompute {
		t.Helper()
		got, err := e.VMComputeToday(t.Context(), vmcost.DayStart(now, time.UTC), now, []string{"m_build-2"}, gone)
		if err != nil || len(got.StartSeconds) != 0 || got.NotRecorded != nil {
			t.Fatalf("%+v (%v)", got, err)
		}
		return got
	}
	if got := read("m_build-1", "m_none"); got.USD != 1.5 || got.GoneUSD != 0.25 || got.NoPrice != nil {
		t.Errorf("half an hour, a start of 15 minutes and the other machine's hour: %+v", got)
	}
	if got := read("m_mac-1"); got.USD != 1 || got.GoneUSD != 0 || !slices.Equal(got.NoPrice, []string{"m_mac-1"}) {
		t.Errorf("a start without a price: %+v", got)
	}
}

// Time that was in no record yet when a machine was disconnected counts until
// then, by the rules for a connected one, and never as measured.
func TestStartChargeGoneUnrecorded(t *testing.T) {
	const id = "m_build-1"
	price := 1.0
	for name, tc := range map[string]struct {
		set  func(e hoursEnv)
		want int64
	}{
		"started, never reported": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_power VALUES (?, ?, 'on')", id, costH0+1800)
		}, 5400},
		"with a closed start in the same time": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_power VALUES (?, ?, 'on')", id, costH0+1800)
			e.closedStart(id, costH0+900, costH0+2700)
		}, 6300},
		"started, then stopped": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0+1800, id, costH0+2700)
		}, 0},
		"started by us, silent": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_power VALUES (?, ?, 'on')", id, costH0)
			e.exec("INSERT INTO machine_hours VALUES (?, ?, 1800, 0)", id, costH0)
			e.exec("INSERT INTO machine_tracks VALUES (?, ?, ?)", id, costH0+1800, vmcost.Idle)
		}, 5400},
		"silent, then started again": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_hours VALUES (?, ?, 1800, 0)", id, costH0)
			e.exec("INSERT INTO machine_tracks VALUES (?, ?, ?)", id, costH0+1800, vmcost.On)
			e.exec("INSERT INTO machine_power VALUES (?, ?, 'on')", id, costH0+3600)
		}, 5400},
		"stopped": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_tracks VALUES (?, ?, ?)", id, costH0+1800, vmcost.Off)
		}, 0},
		"reporting": {func(e hoursEnv) {
			e.exec("INSERT INTO machine_tracks VALUES (?, ?, ?)", id, costH0+7140, vmcost.On)
		}, 60},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHoursEnv(t, "build-1")
			if err := e.PutSetting(t.Context(), SettingVMPrices, []api.VMPrice{{Names: []string{"build-*"}, ComputeUSDPerHour: &price}}); err != nil {
				t.Fatal(err)
			}
			tc.set(e)
			if err := e.RevokeMachine(t.Context(), id, Time(costH0+7200)); err != nil {
				t.Fatal(err)
			}
			for _, later := range []int64{7200, 9000, 10800} { // it does not grow
				now := Time(costH0 + later)
				got, err := e.VMComputeToday(t.Context(), vmcost.DayStart(now, time.UTC), now, nil, []string{id})
				if err != nil || got.NotRecorded != nil || len(got.StartSeconds) != 0 || math.Abs(got.GoneUSD*3600-float64(tc.want)) > 1e-6 {
					t.Errorf("after %d s: %+v (%v), want %d s", later, got, err, tc.want)
				}
			}
			next := vmcost.DayStart(Time(costH0), time.UTC).Add(24 * time.Hour)
			if got, err := e.VMComputeToday(t.Context(), next, next.Add(time.Hour), nil, []string{id}); err != nil || got.USD != 0 || got.GoneUSD != 0 {
				t.Errorf("the next day: %+v (%v)", got, err)
			}
		})
	}
}

func TestStartChargeExcluded(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	// Even plausible timestamps cannot turn a decision into a dispatch.
	for i, change := range []string{
		"kind='dry_run'", "start_state='never_sent'", "start_request=''", "refused='held'",
		"stage=''", "action='stop'", "off_at=0, ended_at=0, ended=''",
	} {
		sent := costH0 + int64(i)
		e.closedStart("m_build-1", sent, costH0+1200)
		e.exec("UPDATE scaler_actions SET "+change+" WHERE sent_at=?", sent)
	}
	e.charge(costH0+1800, 0)
}

func TestStartChargeReadError(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	e.exec("DROP TABLE scaler_actions")
	if _, err := e.VMComputeToday(t.Context(), vmcost.DayStart(Time(costH0), time.UTC), Time(costH0), []string{"m_build-1"}, nil); err == nil {
		t.Fatal("unreadable evidence treated as no exposure")
	}
}

func TestStartChargeGaps(t *testing.T) {
	const id = "m_build-1"
	t.Run("first sample after deallocation", func(t *testing.T) {
		e := newHoursEnv(t, "build-1")
		e.closedStart(id, costH0, costH0+2700)
		e.exec("UPDATE scaler_actions SET confirmed_at=sent_at+1")
		e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0, id, costH0+2700)
		e.roll()
		e.charge(costH0+3600, 2700)
		e.beat("build-1", 3700, 0, 3650)
		e.roll()
		e.charge(costH0+3900, 2700)
	})
	t.Run("confirmation after a sample", func(t *testing.T) {
		e := newHoursEnv(t, "build-1")
		e.closedStart(id, costH0, costH0+2700)
		e.beat("build-1", 900, 0, 850)
		e.roll()
		// Only the last 30 minutes are ever measured. The first
		// sample advanced the track before the start event was known.
		e.exec("UPDATE scaler_actions SET confirmed_at=sent_at+1200")
		e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0, id, costH0+2700)
		e.roll()
		e.charge(costH0+3600, 900)
	})
	t.Run("earlier failure survives", func(t *testing.T) {
		e := newHoursEnv(t, "build-1")
		e.closedStart(id, costH0, costH0+1200)
		e.closedStart(id, costH0+1800, costH0+4500)
		e.exec("UPDATE scaler_actions SET confirmed_at=sent_at+1 WHERE sent_at>?", costH0)
		e.exec("INSERT INTO machine_tracks VALUES (?, ?, ?)", id, costH0-60, vmcost.Off)
		e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0+1800, id, costH0+4500)
		e.roll()
		e.charge(costH0+7200, 1200)
	})
}

func TestStartChargeAtomic(t *testing.T) {
	const id = "m_build-1"
	e := newHoursEnv(t, "build-1")
	e.closedStart(id, costH0, costH0+2700)
	e.exec("INSERT INTO machine_tracks VALUES (?,?,?)", id, costH0-10, vmcost.Off)
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0, id, costH0+2700)
	e.exec(`CREATE TRIGGER fail_proof BEFORE INSERT ON state
		WHEN NEW.key LIKE 'scaler_start_spans/%' BEGIN SELECT RAISE(ABORT, 'no space'); END`)
	if err := e.RollMachineHours(t.Context()); err == nil {
		t.Fatal("hour committed without its proof")
	}
	if got := e.on(3600)["build-1"].OnS; got != 0 {
		t.Fatal("partial commit", got)
	}
	e.charge(costH0+3600, 2700)
	e.exec("DROP TRIGGER fail_proof")
	e.roll()
	e.roll()
	if got := e.on(3600)["build-1"].OnS; got != 2700 {
		t.Fatal("retry", got)
	}
	e.charge(costH0+3600, 0)
	// If the proof cannot be decoded, the ordinary cap still
	// applies. The next roll must not stall on invalid state.
	e.exec("UPDATE state SET value_json='invalid' WHERE key LIKE 'scaler_start_spans/%'")
	e.charge(costH0+3600, 900)
	e.closedStart(id, costH0+3600, costH0+4200)
	e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, costH0+3600, id, costH0+4200)
	e.roll()
	e.charge(costH0+7200, 900)
}

func TestStartChargeTwoSpans(t *testing.T) {
	const id = "m_build-1"
	e := newHoursEnv(t, "build-1")
	e.closedStart(id, costH0, costH0+2700)
	e.exec("INSERT INTO machine_tracks VALUES (?,?,?)", id, costH0-10, vmcost.Off)
	for _, a := range []int64{costH0, costH0 + 1800} {
		e.exec("INSERT INTO machine_power VALUES (?, ?, 'on'), (?, ?, 'off')", id, a, id, a+900)
		e.roll()
	}
	// Two 15-minute portions measured with a 15-minute gap.
	e.charge(costH0+3600, 900)
}
