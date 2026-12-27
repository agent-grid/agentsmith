package store

import (
	"errors"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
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
	a := api.ScalerAction{MachineID: "m1", Action: "start"}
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
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); err != nil || a.ID == 0 || a.Tries != 1 {
		t.Fatalf("%+v, %v", a, err)
	}
	for _, other := range []api.ScalerAction{{MachineID: "m1", Action: "stop"}, {MachineID: "m2", Action: "start"}, {MachineID: "m3", Action: "stop"}} {
		if err := s.SendScalerAction(ctx, now, &other, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) {
			t.Errorf("%+v was sent: %v", other, err)
		}
	}
	set.StopEnabled = false
	put()
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) || a.Tries != 1 {
		t.Errorf("sent again while off: %+v, %v", a, err)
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
