package server

import (
	"fmt"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// The Cost card, its runs, the daily limit and what the scaler counts against
// it all begin at the same midnight, the server's, also on the days with 23
// and 25 hours: no hour is spent twice and none of the day before counts.
func TestCostsCountInTheServersZone(t *testing.T) {
	e := newTestEnv(t)
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Zone = zone
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	put := func(key string, v any) {
		t.Helper()
		if err := e.st.PutSetting(t.Context(), key, v); err != nil {
			t.Fatal(err)
		}
	}
	put(store.SettingVMPrices, []api.VMPrice{{Names: []string{"build-1"}, ComputeUSDPerHour: usd(1)}})
	put(store.SettingVMLimit, api.VMLimit{USDPerDay: 20})
	put(store.SettingScaler, api.ScalerSettings{Machines: []api.ScalerMachine{{MachineID: "m_build-1"}}})
	exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_build-1', 'build-1', 'x', 1)`)
	exec(`INSERT INTO machine_tracks (machine_id, through, state) VALUES ('m_build-1', 1, 0)`)

	for name, c := range map[string]struct {
		midnight time.Time // the server's, in UTC
		hours    int
		starts   string
	}{
		"23 hours": {time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC), 23, "00:00 CET (UTC+1)"},
		"24 hours": {time.Date(2026, 5, 9, 22, 0, 0, 0, time.UTC), 24, "00:00 CEST (UTC+2)"},
		"25 hours": {time.Date(2026, 10, 24, 22, 0, 0, 0, time.UTC), 25, "00:00 CEST (UTC+2)"},
	} {
		exec(`DELETE FROM machine_hours`)
		exec(`DELETE FROM jobs`)
		recorded := -30 // from yesterday on, the machine is on and a run starts every hour
		// at is what counts at now: day hours of today, whose day began at start.
		at := func(now, start time.Time, day int) *api.VMCosts {
			t.Helper()
			for ; c.midnight.Add(time.Duration(recorded) * time.Hour).Before(now); recorded++ {
				hour := c.midnight.Add(time.Duration(recorded) * time.Hour).Unix()
				exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES ('m_build-1', ?, 3600, 900)`, hour)
				exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, created_at, ran_on) VALUES (?, ?, 'acme/web', 'test', 'completed', 'success', ?, 'fleet')`, recorded+100, recorded+100, hour)
			}
			got, err := e.srv.costs(t.Context(), now)
			if err != nil {
				t.Fatal(err)
			}
			want := float64(day)
			if !got.DayStart.Equal(start) || !got.MonthStart.Equal(vmcost.MonthStart(now, zone)) || got.DayStart.Format("15:04") != "00:00" {
				t.Errorf("%s at %s: the day starts %s, the month %s", name, now, got.DayStart, got.MonthStart)
			}
			if !sameUSD(got.Today.ComputeUSD, want) || !sameUSD(got.Today.IdleUSD, want/4) || !sameUSD(got.Month.ComputeUSD, float64(recorded+30)) || got.RunsToday != day {
				t.Errorf("%s at %s: today %+v, month %+v, %d runs; want %d hours", name, now, got.Today, got.Month, got.RunsToday, day)
			}
			if got.Limit == nil || !sameUSD(got.Limit.USD, want) || got.Limit.Reached != (day > 0) {
				t.Errorf("%s at %s: limit %+v, want %d", name, now, got.Limit, day)
			}
			spend, err := e.st.VMComputeToday(t.Context(), vmcost.DayStart(now, zone), now, []string{"m_build-1"}, nil)
			if err != nil || !sameUSD(spend.USD, want) {
				t.Errorf("%s at %s: the scaler counts %v, %v; want %d", name, now, spend.USD, err, day)
			}
			return got
		}
		next := c.midnight.Add(time.Duration(c.hours) * time.Hour)
		at(c.midnight, c.midnight, 0) // nothing of yesterday's 30 hours
		if got := at(next.Add(-time.Second), c.midnight, c.hours); got.DayStarts != c.starts {
			t.Errorf("%s: %q", name, got.DayStarts)
		}
		var said []string
		if _, err := e.srv.attentionCost(t.Context(), next.Add(-time.Second), func(it mcp.AttentionItem) { said = append(said, it.Summary) }); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("$%d.00 in compute since %s;", c.hours, c.starts); len(said) != 1 || !strings.Contains(said[0], want) {
			t.Errorf("%s: agents are told %q, want %q", name, said, want)
		}
		at(next, next, 0) // a budget of its own
	}
}
