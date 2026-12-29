package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStartReadUpgrade(t *testing.T) {
	all := migrations
	i := slices.IndexFunc(all, func(m string) bool { return strings.Contains(m, "ADD COLUMN start_read_error") })
	if i < 1 {
		t.Fatal("missing start read migration")
	}
	path := filepath.Join(t.TempDir(), "fleet.db")
	migrations = all[:i]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.DB.Exec(`INSERT INTO scaler_actions
		(id,at,machine_id,action,kind,stage,sent_at,confirmed_at,start_request,start_state,start_operation,error,start_power,start_power_since)
		VALUES (1,10,'build-1','start','auto','confirmed',11,12,'request-1','failed','private-ref','operation_failed','unknown',13)`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Store {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	ctx := t.Context()
	rows, err := s.ScalerActions(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].StartReadError != nil ||
		rows[0].Error != "operation_failed" || rows[0].StartPower != "unknown" || rows[0].StartPowerSince != 13 {
		t.Fatal("upgrade changed the saved observation", rows, err)
	}
	before, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(before), "private-ref") {
		t.Fatal("invalid action history", err)
	}
	if err := s.ObserveStartPower(ctx, 1, "unknown", "credential", Time(20)); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	rows, err = s.OpenScalerActions(ctx, time.Time{})
	if err != nil || len(rows) != 1 || rows[0].StartReadError == nil || *rows[0].StartReadError != "credential" ||
		rows[0].StartPowerSince != 13 || rows[0].Error != "operation_failed" {
		t.Fatal("lost the read error or the earlier evidence", rows, err)
	}
	if after, err := json.Marshal(rows); err != nil || string(before) != string(after) || strings.Contains(string(after), "credential") {
		t.Fatal("private diagnosis changed action JSON", err)
	}
	if err := s.EndScalerAction(ctx, 1, Time(30), "failed", "turned_off", true); err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveStartPower(ctx, 1, "running", "", Time(31)); err != nil {
		t.Fatal(err)
	}
	rows, err = s.ScalerActions(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].Ended != "failed" || rows[0].Error != "turned_off" ||
		rows[0].StartPower != "unknown" || rows[0].StartPowerSince != 13 ||
		rows[0].StartReadError == nil || *rows[0].StartReadError != "credential" {
		t.Fatal("late read changed a closed start", rows, err)
	}
}
