package server

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/agent-grid/agentsmith/internal/api"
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
	put(store.SettingVMLimit, api.VMLimit{USDPerDay: 24.5})
	put(store.SettingScaler, api.ScalerSettings{Machines: []api.ScalerMachine{{MachineID: "m_build-1"}}})
	exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_build-1', 'build-1', 'x', 1)`)
	exec(`INSERT INTO machine_tracks (machine_id, through, state) VALUES ('m_build-1', 1, 0)`)

	for name, c := range map[string]struct {
		midnight    time.Time // the server's, in UTC
		hours       int
		starts, off string
	}{
		"23 hours": {time.Date(2026, 3, 28, 23, 0, 0, 0, time.UTC), 23, "00:00 CET (UTC+1)", "+01:00"},
		"24 hours": {time.Date(2026, 5, 9, 22, 0, 0, 0, time.UTC), 24, "00:00 CEST (UTC+2)", "+02:00"},
		"25 hours": {time.Date(2026, 10, 24, 22, 0, 0, 0, time.UTC), 25, "00:00 CEST (UTC+2)", "+02:00"},
	} {
		exec(`DELETE FROM machine_hours`)
		exec(`DELETE FROM jobs`)
		for h := -30; h < 30; h++ {
			at := c.midnight.Add(time.Duration(h) * time.Hour).Unix()
			exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES ('m_build-1', ?, 3600, 0)`, at)
			exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, created_at, ran_on) VALUES (?, ?, 'acme/web', 'test', 'completed', 'success', ?, 'fleet')`, h+100, h+100, at)
		}
		// The hours after now are recorded too, so what is read is the whole day.
		for _, now := range []time.Time{c.midnight, c.midnight.Add(time.Duration(c.hours)*time.Hour - time.Second)} {
			got, err := e.srv.costs(t.Context(), now)
			if err != nil {
				t.Fatal(err)
			}
			want := 30.0 // all from this midnight on
			if !got.DayStart.Equal(c.midnight) || got.DayStarts != c.starts || got.DayStart.Format("15:04Z07:00") != "00:00"+c.off {
				t.Errorf("%s: the day starts %s, %q", name, got.DayStart, got.DayStarts)
			}
			if !sameUSD(got.Today.ComputeUSD, want) || got.Limit == nil || !sameUSD(got.Limit.USD, want) || got.RunsToday != 30 {
				t.Errorf("%s at %s: today %v, limit %+v, %d runs; want %v each", name, now, got.Today.ComputeUSD, got.Limit, got.RunsToday, want)
			}
			spend, err := e.st.VMComputeToday(t.Context(), vmcost.DayStart(now, zone), now, []string{"m_build-1"})
			if err != nil || !sameUSD(spend.USD, want) {
				t.Errorf("%s: the scaler counts %v, %v", name, spend.USD, err)
			}
		}
		// One second later it is the next day, with its own budget.
		got, err := e.srv.costs(t.Context(), c.midnight.Add(time.Duration(c.hours)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if want := float64(30 - c.hours); !sameUSD(got.Today.ComputeUSD, want) || !sameUSD(got.Limit.USD, want) || got.Limit.Reached {
			t.Errorf("%s: the day after has %v, limit %+v; want %v", name, got.Today.ComputeUSD, got.Limit, want)
		}
	}
}
