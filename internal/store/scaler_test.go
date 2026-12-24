package store

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestScalerRows(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_800_000_000, 0).UTC()
	usd, wait := 0.5, int64(130)
	old := now.Add(-ScalerRetention - time.Second)
	rows := []api.ScalerAction{
		{At: old, MachineID: "m_1", Action: "stop", Kind: "dry_run", EndedAt: &old, Ended: "off"},
		{At: now, MachineID: "m_1", Action: "start", Kind: "dry_run", Refused: "held", Requires: "acme/web: linux", Demand: []string{"7", "8"}, Takes: []string{"7"},
			WaitedS: &wait, USDPerHour: &usd, Steps: []api.ScalerEstimate{{Step: 1, USD: &usd, USDPerHour: []float64{0.5}}}},
		{At: now, Action: "start", Kind: "dry_run", Refused: "max_on", EndedAt: &now},
	}
	if err := s.RecordScaler(ctx, now, "", map[string]int{"n": 1}, rows, nil); err != nil {
		t.Fatal(err)
	}
	open, err := s.OpenScalerActions(ctx, now.Add(-time.Hour))
	if err != nil || len(open) != 1 {
		t.Fatalf("%d open, %v", len(open), err)
	}
	a := open[0]
	if a.Refused != "held" || len(a.Demand) != 2 || a.Takes[0] != "7" || *a.WaitedS != 130 || a.IdleS != nil || *a.USDPerHour != 0.5 || *a.Steps[0].USD != 0.5 || a.Steps[0].WaitS != nil {
		t.Errorf("%+v", a)
	}
	var state map[string]int
	prev, err := s.ScalerState(ctx, &state)
	if err != nil || state["n"] != 1 {
		t.Fatalf("%v, %v", state, err)
	}
	if err := s.RecordScaler(ctx, now, prev, map[string]int{"n": 2}, nil, map[int64]string{a.ID: "failed"}); err != nil {
		t.Fatal(err)
	}
	// A failed start is still asked about for a while.
	if open, _ := s.OpenScalerActions(ctx, now.Add(-time.Hour)); len(open) != 1 || open[0].EndedAt == nil {
		t.Errorf("failed: %+v", open)
	}
	if open, _ := s.OpenScalerActions(ctx, now.Add(time.Second)); len(open) != 0 {
		t.Errorf("failed long ago: %+v", open)
	}
	res, err := s.Janitor(ctx, now)
	if err != nil || res.ScalerActions != 1 {
		t.Errorf("janitor %+v, %v", res, err)
	}
	if all, _ := s.ScalerActions(ctx, 10); len(all) != 2 || all[0].Refused != "max_on" {
		t.Errorf("%+v", all)
	}
	const version = 31
	if len(migrations) < version || !strings.Contains(migrations[version-1], "CREATE TABLE scaler_actions") {
		t.Errorf("scaler_actions must be migration v%d", version)
	}
}

func TestScalerDryRunUSD(t *testing.T) {
	s := openTokens(t)
	ctx, midnight := t.Context(), time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	now, usd := midnight.Add(2*time.Hour), 3.0
	at := func(h float64) time.Time { return midnight.Add(time.Duration(h * float64(time.Hour))) }
	ended := func(h float64) *time.Time { v := at(h); return &v }
	rows := []api.ScalerAction{
		{At: at(-5), Action: "start", Kind: "dry_run", USDPerHour: &usd},                                      // 2 h of today
		{At: at(1), Action: "start", Kind: "dry_run", Refused: "held", USDPerHour: &usd, EndedAt: ended(1.5)}, // half an hour
		{At: at(-5), Action: "start", Kind: "dry_run", USDPerHour: &usd, EndedAt: ended(-1)},                  // yesterday
		{At: at(0), Action: "start", Kind: "auto", USDPerHour: &usd},                                          // real: in the real spend
		{At: at(0), Action: "stop", Kind: "dry_run", USDPerHour: &usd},                                        // a stop
		{At: at(0), Action: "start", Kind: "dry_run", Refused: "max_on", EndedAt: ended(0)},                   // a refusal
	}
	if err := s.RecordScaler(ctx, now, "", 1, rows, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerDryRunUSD(ctx, midnight, now); err != nil || got != 7.5 {
		t.Errorf("$%v, %v, want 7.5", got, err)
	}
}

// Every decision runs these, so they must not read the whole job history.
func TestScalerQueriesUseAnIndex(t *testing.T) {
	s := openTokens(t)
	for q, want := range map[string][]string{runnerWorkSQL: {"jobs_by_status", "jobs_by_completed"}, jobLabelSetsSQL: {"jobs_by_created"}} {
		rows, err := s.DB.Query(`EXPLAIN QUERY PLAN `+q, 1, 2)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var a, b, c int
			var d string
			if err := rows.Scan(&a, &b, &c, &d); err != nil {
				t.Fatal(err)
			}
			plan += d + "\n"
		}
		rows.Close()
		for _, w := range want {
			if !strings.Contains(plan, w) || strings.Contains(plan, "SCAN jobs\n") {
				t.Errorf("want %s in the plan:\n%s", w, plan)
			}
		}
	}
}
