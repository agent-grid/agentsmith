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
		api.SettingsPatch{VMPrices: &prices, VMLimit: &api.VMLimit{USDPerDay: 1, Names: []string{"build-*", "new-1"}}}))
	if len(st.VMPrices) != 4 || st.VMLimit.USDPerDay != 1 {
		t.Fatalf("settings: %+v %+v", st.VMPrices, st.VMLimit)
	}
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
	if st.VMPrices == nil || st.VMLimit.USDPerDay != 100 || len(st.VMLimit.Names) != 0 {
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
		`{"vm_limit":{"usd_per_day":0,"names":["a"]}}`:                                                                                      "usd_per_day must be 1",
		`{"vm_limit":{"usd_per_day":5,"names":["a","a"]}}`:                                                                                  "twice",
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
}
