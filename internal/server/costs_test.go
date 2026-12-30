package server

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func usd(v float64) *float64 { return &v }

func sameUSD(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestCosts(t *testing.T) {
	e := newTestEnv(t)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/costs", nil)
	e.login()
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	e.mu.Lock()
	e.frozen = now
	e.mu.Unlock()
	// The admin's session is older than the frozen clock allows for.
	e.login()

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	enrolled := now.AddDate(0, -1, 0).Unix()
	for _, m := range []string{"build-1", "build-2", "mac-1", "new-1"} {
		exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES (?, ?, ?, ?)`, "m_"+m, m, m, enrolled)
	}
	hour := func(m string, ago time.Duration, on, idle int) {
		exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, ?, ?)`, "m_"+m, now.Add(-ago).Unix(), on, idle)
	}
	hour("build-1", 1*time.Hour, 3600, 1800)
	hour("build-1", 24*time.Hour, 3600, 0) // yesterday
	hour("build-1", 73*time.Hour, 3600, 0) // the first hour known
	hour("mac-1", 1*time.Hour, 3600, 0)
	hour("new-1", 1*time.Hour, 3600, 0)
	for _, m := range []string{"build-1", "mac-1", "new-1"} {
		exec(`INSERT INTO machine_tracks (machine_id, through, state) VALUES (?, ?, 0)`, "m_"+m, now.Unix())
	}

	// Without prices nothing is $0 by accident: every machine that is on is
	// counted as not priced.
	got := decode[api.VMCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/costs", nil))
	if got.Now.NoPrice != 3 || got.Today.Unpriced != 3 || got.Limit != nil || got.Machines[0].Price != nil {
		t.Errorf("no prices: %+v", got)
	}

	disk := func(v float64) []api.VMDisk {
		return []api.VMDisk{{SizeGB: 128, Tier: "Premium P10", USDPerMonth: usd(v)}}
	}
	prices := []api.VMPrice{
		{Names: []string{"build-*"}, ComputeUSDPerHour: usd(0.5), Disks: disk(73), AddressUSDPerMonth: usd(7.3)},
		{Names: []string{"mac-1"}, ComputeUSDPerHour: usd(0), PurchaseUSD: usd(1460), LifetimeMonths: 20},
		{Names: []string{"spare-1"}, Disks: disk(20)},
		{Names: []string{"old disk"}, Disks: disk(36.5), Unattached: true},
	}
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings",
		api.SettingsPatch{VMPrices: &prices, VMLimit: &api.VMLimit{USDPerDay: 1}}))
	if len(st.VMPrices) != 4 || st.VMLimit.USDPerDay != 1 {
		t.Fatalf("settings: %+v %+v", st.VMPrices, st.VMLimit)
	}
	// No list, no limit.
	if got = decode[api.VMCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/costs", nil)); got.Limit != nil {
		t.Errorf("limit without a machine list: %+v", got.Limit)
	}
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"scaler":{"machines":[{"machine_id":"m_build-1"},{"machine_id":"m_build-2"},{"machine_id":"m_new-1"}]}}`)
	got = decode[api.VMCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/costs", nil))

	if got.Since == nil || !got.Since.Equal(now.Add(-73*time.Hour)) {
		t.Errorf("since %v", got.Since)
	}
	// Two build machines at 80.3 a month, stopped or not, 73 for the Mac and 36.5
	// for the disk attached to nothing.
	if n := got.Now; !sameUSD(n.ComputeUSDPerHour, 0.5) || !sameUSD(n.FixedUSDPerHour, (2*80.3+73+36.5)/730) || n.On != 3 || n.Off != 1 || n.NoPrice != 1 {
		t.Errorf("now %+v", n)
	}
	if d := got.Today; !sameUSD(d.ComputeUSD, 0.5) || !sameUSD(d.IdleUSD, 0.25) || !sameUSD(d.DiskUSD, (2*73+36.5)*12/730) || !sameUSD(d.AddressUSD, 2*7.3*12/730) ||
		!sameUSD(d.OwnedUSD, 73*12.0/730) || !sameUSD(d.TotalUSD, d.ComputeUSD+d.DiskUSD+d.AddressUSD+d.OwnedUSD) || d.Unpriced != 1 {
		t.Errorf("today %+v", d)
	}
	// The month counts from the first known hour, disks as well.
	if m := got.Month; !sameUSD(m.ComputeUSD, 1.5) || !sameUSD(m.DiskUSD, (2*73+36.5)*73/730) {
		t.Errorf("month %+v", m)
	}
	stopped := got.Machines[1]
	if stopped.Name != "build-2" || stopped.On || !sameUSD(stopped.Today.TotalUSD, 80.3*12/730) || len(stopped.Price.Disks) != 1 {
		t.Errorf("stopped machine %+v", stopped)
	}
	if len(got.NoAgent) != 1 || got.NoAgent[0].Name != "spare-1" || !sameUSD(*got.NoAgent[0].Price.Disks[0].USDPerMonth, 20) {
		t.Errorf("no agent %+v", got.NoAgent)
	}
	if len(got.Unattached) != 1 || got.Unattached[0].Name != "old disk" {
		t.Errorf("unattached %+v", got.Unattached)
	}
	if l := got.Limit; l == nil || !sameUSD(l.USD, 0.5) || l.Machines != 3 || l.Reached || !slices.Equal(l.NoPrice, []string{"new-1"}) || l.NotRecorded != nil {
		t.Errorf("limit %+v", l)
	}

	// A machine removed this month keeps its costs until then, and says so.
	exec(`UPDATE machines SET revoked_at = ? WHERE id = 'm_build-2'`, now.Unix())
	if got = decode[api.VMCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/costs", nil)); !got.Machines[1].Removed || got.Machines[0].Removed || !sameUSD(got.Machines[1].Today.TotalUSD, 80.3*12/730) {
		t.Errorf("removed: %+v", got.Machines[1])
	}

	// Runs count once, whatever their number of jobs, and only on our machines.
	job := func(id, run int, ranOn string, created time.Time) {
		exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, created_at, ran_on) VALUES (?, ?, 'acme/web', 'test', 'completed', 'success', ?, ?)`, id, run, created.Unix(), ranOn)
	}
	job(1, 1, "fleet", now.Add(-time.Hour))
	job(2, 1, "fleet", now.Add(-time.Hour))
	job(3, 2, "hosted", now.Add(-time.Hour))
	job(4, 3, "fleet", now.Add(-24*time.Hour))
	job(5, 4, "fleet", now)
	if got = decode[api.VMCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/costs", nil)); got.RunsToday != 2 {
		t.Errorf("runs today %d, want 2", got.RunsToday)
	}

	// Agents hear of the limit once it is reached: $0.50 of $1 is not yet.
	limitItems := func() (out []map[string]any) {
		for _, x := range items(toolResult(t, e, "what_needs_attention"), "items") {
			if it := x.(map[string]any); it["kind"] == "cost_limit" {
				out = append(out, it)
			}
		}
		return out
	}
	if l := limitItems(); l != nil {
		t.Errorf("below the limit: %v", l)
	}
	hour("build-1", 2*time.Hour, 3600, 0)
	if l := limitItems(); len(l) != 1 || l[0]["severity"] != "warning" || !strings.Contains(l[0]["summary"].(string), "$1.00 in compute since 00:00 UTC; the limit is $1.00") || l[0]["evidence"].(map[string]any)["cost_usd"] != 1.0 {
		t.Errorf("limit reached: %v", l)
	}

	// A PUT, as an older page sends it, changes neither.
	st.VMPrices, st.VMLimit = nil, api.VMLimit{}
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if len(st.VMPrices) != 4 || st.VMLimit.USDPerDay != 1 {
		t.Errorf("after PUT: %+v %+v", st.VMPrices, st.VMLimit)
	}
}

func TestCostSettingsValidation(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.VMPrices == nil || st.VMLimit.USDPerDay != 0 {
		t.Errorf("defaults: %+v %+v", st.VMPrices, st.VMLimit)
	}
	for body, want := range map[string]string{
		`{"vm_prices":[{"names":["build-1"]}]}`:                                                                                             "at least one price",
		`{"vm_prices":[{"names":[],"compute_usd_per_hour":1}]}`:                                                                             "at least one machine",
		`{"vm_prices":[{"names":[" "],"compute_usd_per_hour":1}]}`:                                                                          "1–100",
		`{"vm_prices":[{"names":["a\u0007"],"compute_usd_per_hour":1}]}`:                                                                    "control",
		`{"vm_prices":[{"names":["a"],"compute_usd_per_hour":1},{"names":["A"],"compute_usd_per_hour":2}]}`:                                 "row 2: \"A\" is there twice",
		`{"vm_prices":[{"names":["a"],"compute_usd_per_hour":-1}]}`:                                                                         "compute_usd_per_hour must be 0–1000",
		`{"vm_prices":[{"names":["a"],"purchase_usd":500}]}`:                                                                                "lifetime_months",
		`{"vm_prices":[{"names":["a"],"compute_usd_per_hour":1,"lifetime_months":12}]}`:                                                     "lifetime_months",
		`{"vm_prices":[{"names":["a"],"disks":[{"size_gb":128,"tier":"P10"}]}]}`:                                                            "disk 1: usd_per_month",
		`{"vm_prices":[{"names":["a"],"disks":[{"size_gb":0,"tier":"P10","usd_per_month":1}]}]}`:                                            "disk 1: size_gb",
		`{"vm_prices":[{"names":["a"],"disks":[{"size_gb":128,"tier":" ","usd_per_month":1}]}]}`:                                            "disk 1: tier",
		`{"vm_prices":[{"names":["a, b"],"compute_usd_per_hour":1}]}`:                                                                       "comma",
		`{"vm_prices":[{"names":["a"],"unattached":true,"compute_usd_per_hour":1,"disks":[{"size_gb":1,"tier":"P10","usd_per_month":1}]}]}`: "attached to nothing",
		`{"vm_prices":[{"names":["a*"],"unattached":true,"disks":[{"size_gb":1,"tier":"P10","usd_per_month":1}]}]}`:                         "attached to nothing",
		`{"vm_limit":{"usd_per_day":0.5}}`:                                                                                                  "usd_per_day must be 1",
	} {
		if out := string(e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", body)); !strings.Contains(strings.ReplaceAll(out, `\"`, `"`), want) {
			t.Errorf("%s: %s, want %q", body, out, want)
		}
	}
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"vm_prices":[{"names":[" a "],"disks":[{"size_gb":128,"tier":" P10 ","usd_per_month":0}]}]}`))
	if p := st.VMPrices[0]; p.Names[0] != "a" || p.Disks[0].Tier != "P10" {
		t.Errorf("trimmed: %+v", p)
	}
	// A full list fits, and does not stop a PUT that sends it back.
	full := make([]api.VMPrice, maxVMPrices)
	for i := range full {
		full[i] = api.VMPrice{Names: []string{fmt.Sprintf("build-%d", i)}, Disks: slices.Repeat([]api.VMDisk{{SizeGB: 128, Tier: "Premium P10", USDPerMonth: usd(20)}}, 8)}
	}
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{VMPrices: &full}))
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", `{"vm_prices":[]}`))
	if len(st.VMPrices) != 0 {
		t.Errorf("cleared: %+v", st.VMPrices)
	}
	// The names of an earlier build, stored or sent, mean nothing.
	if err := e.st.PutSetting(t.Context(), store.SettingVMLimit, map[string]any{"usd_per_day": 7, "names": []string{"build-*"}}); err != nil {
		t.Fatal(err)
	}
	if out := string(e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)); !strings.Contains(out, `"vm_limit":{"usd_per_day":7}`) {
		t.Errorf("stored names: %s", out)
	}
}

func TestCloudCosts(t *testing.T) {
	e := newTestEnv(t)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/cloud-costs", nil)
	e.mustStatus(http.StatusUnauthorized, "PUT", "/api/ui/cloud-costs", `{"rows":[]}`)
	e.login()
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
	e.mu.Lock()
	e.frozen = now
	e.mu.Unlock()
	e.login()
	if got := decode[api.CloudCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/cloud-costs", nil)); got.ImportedAt != nil || got.Month != "" || got.Days == nil || got.Services == nil || got.Regions == nil {
		t.Errorf("nothing imported: %+v", got)
	}
	for body, want := range map[string]string{
		`{}`: "send 1",
		`{"rows":[{"day":"2026-5-9","service":"a","region":"b","usd":1}]}`:                                                           "row 1: day",
		`{"rows":[{"day":"2026-05-12","service":"a","region":"b","usd":1}]}`:                                                         "row 1: day",
		`{"rows":[{"day":"2026-05-09","service":"a","region":"b","usd":1},{"day":"2026-05-09","service":" ","region":"b","usd":1}]}`: "row 2: service",
		`{"rows":[{"day":"2026-05-09","service":"a","region":"b\u0007","usd":1}]}`:                                                   "row 1: service",
		`{"rows":[{"day":"2026-05-09","service":"a","region":"b","usd":1e9}]}`:                                                       "row 1: usd",
	} {
		if out := string(e.mustStatus(http.StatusBadRequest, "PUT", "/api/ui/cloud-costs", body)); !strings.Contains(out, want) {
			t.Errorf("%s: %s, want %q", body, out, want)
		}
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	day := func(d int) time.Time { return time.Date(2026, 5, d, 0, 0, 0, 0, time.UTC) }
	exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_1', 'build-1', 'x', 1), ('m_2', 'mac-1', 'y', 1)`)
	exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES ('m_1', ?, 3600, 0), ('m_1', ?, 3600, 0), ('m_1', ?, 7200, 0)`, day(7).Add(5*time.Hour).Unix(), day(8).Unix(), day(9).Unix())
	prices := []api.VMPrice{
		{Names: []string{"build-1"}, ComputeUSDPerHour: usd(0.5), AddressUSDPerMonth: usd(730)},
		{Names: []string{"mac-1"}, PurchaseUSD: usd(1460), LifetimeMonths: 20},
		{Names: []string{"old disk"}, Unattached: true, Disks: []api.VMDisk{{SizeGB: 1, Tier: "P1", USDPerMonth: usd(73)}}},
	}
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{VMPrices: &prices})

	put := func(rows ...api.CloudCostRow) api.CloudCosts {
		t.Helper()
		return decode[api.CloudCosts](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/cloud-costs", api.CloudCostsPut{Rows: rows}))
	}
	put(api.CloudCostRow{Day: "2025-12-31", Service: "VMs", Region: "eastus", USD: 1000}, api.CloudCostRow{Day: "2026-04-30", Service: "VMs", Region: "eastus", USD: 7},
		api.CloudCostRow{Day: "2026-05-09", Service: "Wrong", Region: "eastus", USD: 99})
	// A later file replaces the days it has, and only those.
	got := put(api.CloudCostRow{Day: "2026-05-07", Service: "VMs", Region: "eastus", USD: 1}, api.CloudCostRow{Day: "2026-05-08", Service: "VMs", Region: "EastUS", USD: 2},
		api.CloudCostRow{Day: "2026-05-08", Service: "VMs", Region: "eastus", USD: 3}, api.CloudCostRow{Day: "2026-05-09", Service: "Disks", Region: "westus", USD: 4},
		api.CloudCostRow{Day: "2026-05-10", Service: "VMs", Region: "eastus", USD: -0.5})
	if got.Month != "2026-05" || !sameUSD(got.MonthUSD, 9.5) || !sameUSD(got.YearUSD, 16.5) || got.ImportedAt == nil || !got.ImportedAt.Equal(now) {
		t.Errorf("month %+v", got)
	}
	if s, r := got.Services, got.Regions; len(s) != 2 || s[0].Name != "VMs" || !sameUSD(s[0].USD, 5.5) || len(r) != 2 || r[1].Name != "westus" || !sameUSD(r[1].USD, 4) {
		t.Errorf("parts %+v %+v", s, r)
	}
	// The day of the import and the one before are not final yet.
	for i, want := range []bool{true, true, false, false} {
		if got.Days[i].Provisional != want {
			t.Errorf("provisional: %+v", got.Days[i])
		}
	}
	// Whole days of recorded hours have an estimate: address and loose disk are
	// $26.40 a day, the owned Mac is not in it.
	for i, want := range []float64{-1, 27.4, 26.9, -1} {
		if e := got.Days[i].EstimateUSD; (want < 0) != (e == nil) || (e != nil && !sameUSD(*e, want)) {
			t.Errorf("estimate of %s: %+v, want %v", got.Days[i].Day, e, want)
		}
	}

	// A machine that was on without a compute price is said, never $0: beside
	// the estimate of the others, or in place of one.
	estimateOf := func(day string) api.CloudCostDay {
		t.Helper()
		for _, d := range decode[api.CloudCosts](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/cloud-costs", nil)).Days {
			if d.Day == day {
				return d
			}
		}
		t.Fatalf("no %s", day)
		return api.CloudCostDay{}
	}
	exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_3', 'new-1', 'z', 1)`)
	exec(`INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES ('m_3', ?, 3600, 0), ('m_2', ?, 3600, 0)`, day(9).Unix(), day(9).Unix())
	if d := estimateOf("2026-05-09"); d.Unpriced != 1 || d.EstimateUSD == nil || !sameUSD(*d.EstimateUSD, 27.4) {
		t.Errorf("one without a price: %+v", d)
	}
	prices = prices[1:2] // the owned Mac alone
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{VMPrices: &prices})
	if d := estimateOf("2026-05-09"); d.Unpriced != 2 || d.EstimateUSD != nil {
		t.Errorf("none with a price: %+v", d)
	}
}
