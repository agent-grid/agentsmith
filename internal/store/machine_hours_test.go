package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

const costH0 = int64(1_800_000_000) // a full UTC hour, 08:00

type hoursEnv struct {
	t *testing.T
	*Store
}

func newHoursEnv(t *testing.T, machines ...string) hoursEnv {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "hours.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e := hoursEnv{t, s}
	for _, m := range machines {
		e.exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES (?, ?, ?, ?)`, "m_"+m, m, m, costH0-100*3600)
	}
	return e
}

func (e hoursEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.DB.Exec(q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// beat is a heartbeat at costH0+at with one sample.
func (e hoursEnv) beat(machine string, at int64, busy int, bootedAt int64) {
	e.t.Helper()
	now := Time(costH0 + at)
	hb := api.Heartbeat{SentAt: now, Host: api.Host{Hostname: machine, UptimeS: uint64(at - bootedAt)},
		Samples: []api.Sample{{T: now, RunnersBusy: &busy}}}
	if _, err := e.ApplyHeartbeat(e.t.Context(), "m_"+machine, now, hb); err != nil {
		e.t.Fatal(err)
	}
}

func (e hoursEnv) roll() {
	e.t.Helper()
	if err := e.RollMachineHours(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

func (e hoursEnv) on(at int64) map[string]MachineOn {
	e.t.Helper()
	rows, err := e.MachinesOn(e.t.Context(), Time(costH0), Time(costH0+at))
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]MachineOn{}
	for _, m := range rows {
		out[m.Name] = m
	}
	return out
}

func (e hoursEnv) want(step string, m MachineOn, onS, idleS int64, onNow, missing bool) {
	e.t.Helper()
	if m.OnS != onS || m.IdleS != idleS || m.OnNow != onNow || m.Missing != missing {
		e.t.Errorf("%s: %+v, want on %d idle %d now %v missing %v", step, m, onS, idleS, onNow, missing)
	}
}

func TestMachineHours(t *testing.T) {
	e := newHoursEnv(t, "build-1", "build-2")
	for at := int64(0); at <= 300; at += 60 {
		e.beat("build-1", at, 0, -50)
	}
	e.want("before the first count", e.on(310)["build-1"], 0, 0, true, true)
	e.exec(`UPDATE machines SET created_at = ?`, costH0)
	e.want("just enrolled", e.on(310)["build-1"], 310, 0, true, false)
	e.roll()
	e.roll() // counts nothing twice
	e.want("idle", e.on(310)["build-1"], 310, 310, true, false)
	e.want("never seen", e.on(310)["build-2"], 0, 0, false, false)
	e.want("silent: off", e.on(1000)["build-1"], 300, 300, false, false)

	// Back after an hour, still the same boot: it was on all along.
	e.beat("build-1", 3900, 1, -50)
	e.roll()
	e.want("network failure", e.on(3900)["build-1"], 3900, 300, true, false)
	// Back after another hour with a new boot: off until then.
	e.beat("build-1", 7500, 1, 7400)
	e.roll()
	e.want("rebooted", e.on(7500)["build-1"], 4000, 300, true, false)

	var hours int
	if err := e.DB.QueryRow(`SELECT COUNT(*) FROM machine_hours`).Scan(&hours); err != nil || hours != 3 {
		t.Errorf("%d hours, want 3 (%v)", hours, err)
	}
	// The hours outlive the samples.
	e.exec(`DELETE FROM samples`)
	e.roll()
	e.want("samples pruned", e.on(7500)["build-1"], 4000, 300, true, false)
	if since, err := e.MachineHoursSince(t.Context()); err != nil || since.Unix() != costH0 {
		t.Errorf("since %v (%v)", since, err)
	}
}

// An agent's clock behind the server's: its first sample after a boot must not
// seem older than that boot, or the night before it would count as on.
func TestMachineHoursAgentClockBehind(t *testing.T) {
	for _, behind := range []int64{0, 90, 180} {
		e := newHoursEnv(t, "build-1")
		beat := func(at, bootedAt int64) {
			t.Helper()
			busy, sent := 1, Time(costH0+at-behind)
			if _, err := e.ApplyHeartbeat(t.Context(), "m_build-1", Time(costH0+at), api.Heartbeat{SentAt: sent, Host: api.Host{Hostname: "build-1", UptimeS: uint64(at - bootedAt)},
				Samples: []api.Sample{{T: sent, RunnersBusy: &busy}}}); err != nil {
				t.Fatal(err)
			}
		}
		beat(1000, -50)
		beat(1300, -50)
		beat(37000, 36970)
		beat(37060, 36970)
		e.roll()
		var on int64
		if err := e.DB.QueryRow(`SELECT SUM(on_s) FROM machine_hours`).Scan(&on); err != nil || on != 390 {
			t.Errorf("%d s behind: on for %d s, want 390 (%v)", behind, on, err)
		}
	}
}

// A clock far ahead right after a boot, corrected a minute later: neither that
// night nor the next one counts.
func TestMachineHoursAgentClockAhead(t *testing.T) {
	for _, ahead := range []int64{0, 2 * 3600, 365 * 86400} {
		e := newHoursEnv(t, "build-1")
		beat := func(at, bootedAt, ahead int64) {
			t.Helper()
			busy, sent := 1, Time(costH0+at+ahead)
			if _, err := e.ApplyHeartbeat(t.Context(), "m_build-1", Time(costH0+at), api.Heartbeat{SentAt: sent, Host: api.Host{Hostname: "build-1", UptimeS: uint64(at - bootedAt)},
				Samples: []api.Sample{{T: sent, RunnersBusy: &busy}}}); err != nil {
				t.Fatal(err)
			}
		}
		beat(0, -50, 0)
		beat(300, -50, 0)
		beat(36030, 36000, ahead)
		beat(36060, 36000, 0)
		beat(36100, 36000, 0)
		beat(72060, 72000, 0)
		beat(72100, 72000, 0)
		e.roll()
		var on int64
		if err := e.DB.QueryRow(`SELECT SUM(on_s) FROM machine_hours`).Scan(&on); err != nil || on != 500 {
			t.Errorf("%d s ahead: on for %d s, want 500 (%v)", ahead, on, err)
		}
	}
}

func TestRecordMachinePower(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	power := func(on bool, at int64) {
		t.Helper()
		if err := e.RecordMachinePower(t.Context(), "m_build-1", on, Time(costH0+at)); err != nil {
			t.Fatal(err)
		}
	}
	e.beat("build-1", 0, 0, -50)
	e.roll()
	power(false, 100)
	e.roll()
	e.want("stopped", e.on(110)["build-1"], 100, 100, false, false)
	power(true, 5000)
	e.want("started, no agent yet", e.on(5060)["build-1"], 160, 100, true, false)
	e.want("started long ago, no agent", e.on(6000)["build-1"], 1100, 100, true, true)
	e.beat("build-1", 5100, 1, 5030)
	e.roll()
	e.want("agent reports", e.on(5100)["build-1"], 200, 100, true, false)
	// Silent, but nobody stopped it: it may still bill, so the count is short.
	e.want("silent since", e.on(9000)["build-1"], 200, 100, false, true)

	if err := e.RecordMachinePower(t.Context(), "m_none", true, Time(costH0)); err == nil {
		t.Error("an unknown machine must be an error")
	}
}

func TestVMComputeToday(t *testing.T) {
	e := newHoursEnv(t, "build-1", "build-2", "mac-1", "off-1")
	price := 3.6
	if err := e.PutSetting(t.Context(), SettingVMPrices, []api.VMPrice{{Names: []string{"build-*", "off-*"}, ComputeUSDPerHour: &price}}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"build-1", "build-2", "mac-1"} {
		e.beat(m, 0, 1, -50)
		e.beat(m, 100, 1, -50)
	}
	e.roll()
	got, err := e.VMComputeToday(t.Context(), vmcost.DayStart(Time(costH0+100), time.UTC), Time(costH0+100), []string{"m_build-1", "m_build-1", "m_off-1", "m_mac-1", "m_none"}, nil)
	if err != nil || got.USD < 0.0999 || got.USD > 0.1001 || !slices.Equal(got.NoPrice, []string{"m_mac-1"}) || !slices.Equal(got.NotRecorded, []string{"m_none"}) {
		t.Errorf("%+v (%v)", got, err)
	}
	// The next UTC day starts at nothing.
	got, err = e.VMComputeToday(t.Context(), vmcost.DayStart(Time(costH0+20*3600), time.UTC), Time(costH0+20*3600), []string{"m_build-1"}, nil)
	if err != nil || got.USD != 0 || got.NoPrice != nil || got.NotRecorded != nil {
		t.Errorf("next day: %+v (%v)", got, err)
	}
}

// v30 seeds each machine's last boot from its stored uptime, so the first gap
// after the upgrade is judged like any other.
func TestMigrateMachineHours(t *testing.T) {
	const version = 30
	if len(migrations) < version || !strings.Contains(migrations[version-1], "CREATE TABLE machine_hours") {
		t.Fatalf("machine_hours must be migration v%d among %d", version, len(migrations))
	}
	all := migrations
	defer func() { migrations = all }()
	path := filepath.Join(t.TempDir(), "v29.db")
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at, uptime_s) VALUES
		('m_1', 'build-1', 'x', 1, 1000, 400), ('m_2', 'build-2', 'y', 1, NULL, 0)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var id, kind string
	var at int64
	if err := s.DB.QueryRow(`SELECT machine_id, at, kind FROM machine_power`).Scan(&id, &at, &kind); err != nil || id != "m_1" || at != 600 || kind != "boot" {
		t.Errorf("%s %d %s (%v)", id, at, kind, err)
	}
}

func TestRecordBootOncePerBoot(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	e.beat("build-1", 0, 0, -500)
	e.beat("build-1", 60, 0, -470) // the clock was corrected
	e.beat("build-1", 120, 0, 100)
	var boots int
	if err := e.DB.QueryRow(`SELECT COUNT(*) FROM machine_power`).Scan(&boots); err != nil || boots != 2 {
		t.Errorf("%d boots, want 2 (%v)", boots, err)
	}
}
