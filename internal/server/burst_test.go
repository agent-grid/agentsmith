package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

func burstDryRun() api.BurstSettings {
	b := api.DefaultBurstSettings()
	b.Mode = api.BurstDryRun
	b.Pools = []api.BurstPool{{Repos: []string{"Acme/Web"}, Group: " ci ", Labels: []string{"self-hosted", "linux", "big", "BIG"}}}
	return b
}

func TestBurstSettings(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	get := func() api.BurstSettings {
		return decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)).Burst
	}
	if b := get(); b.Mode != api.BurstOff || b.MaxVMs != 6 || b.WaitS != 600 || b.Pools == nil || len(b.Pools) != 0 {
		t.Fatalf("defaults: %+v", b)
	}
	set := burstDryRun()
	b := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})).Burst
	if b.Mode != api.BurstDryRun || len(b.Pools) != 1 || b.Pools[0].Repos[0] != "acme/web" || b.Pools[0].Group != "ci" || len(b.Pools[0].Labels) != 3 {
		t.Fatalf("saved: %+v", b)
	}

	// A refused object changes nothing, nor does anything sent with it.
	target := 9.0
	for name, edit := range map[string]func(*api.BurstSettings){
		"mode":                      func(b *api.BurstSettings) { b.Mode = "auto" },
		"max_vms 0":                 func(b *api.BurstSettings) { b.MaxVMs = 0 },
		"max_vms 51":                func(b *api.BurstSettings) { b.MaxVMs = 51 },
		"wait":                      func(b *api.BurstSettings) { b.WaitS = 59 },
		"lifetime":                  func(b *api.BurstSettings) { b.MaxLifetimeS = 60 },
		"idle":                      func(b *api.BurstSettings) { b.IdleTimeoutS = 3601 },
		"hours":                     func(b *api.BurstSettings) { b.MaxVMHoursPerDay = 481 },
		"spend":                     func(b *api.BurstSettings) { b.MaxUSDPerDay = 0 },
		"price":                     func(b *api.BurstSettings) { b.VMUSDPerHour = 0 },
		"no repos":                  func(b *api.BurstSettings) { b.Pools[0].Repos = nil },
		"bad repo":                  func(b *api.BurstSettings) { b.Pools[0].Repos = []string{"../x"} },
		"two owners":                func(b *api.BurstSettings) { b.Pools[0].Repos = []string{"acme/web", "other/lib"} },
		"no group":                  func(b *api.BurstSettings) { b.Pools[0].Group = " " },
		"no labels":                 func(b *api.BurstSettings) { b.Pools[0].Labels = nil },
		"label space":               func(b *api.BurstSettings) { b.Pools[0].Labels = []string{"a b"} },
		"mac label":                 func(b *api.BurstSettings) { b.Pools[0].Labels = []string{"macOS"} },
		"release label":             func(b *api.BurstSettings) { b.Pools[0].Labels = []string{"acme-release"} },
		"hosted beside self-hosted": func(b *api.BurstSettings) { b.Pools[0].Labels = []string{"self-hosted", "macos-14"} },
		"hosted label":              func(b *api.BurstSettings) { b.Pools[0].Labels = []string{"ubuntu-latest"} },
		"11 pools": func(b *api.BurstSettings) {
			for len(b.Pools) < 11 {
				b.Pools = append(b.Pools, b.Pools[0])
			}
		},
	} {
		bad := burstDryRun()
		edit(&bad)
		if resp, _ := e.do("PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &bad, MergesPerDayTarget: &target}); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	// Burst can't be turned on yet, whatever is sent.
	on := burstDryRun()
	on.Mode = api.BurstOn
	if resp, body := e.do("PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &on, MergesPerDayTarget: &target, Password: testPassword, ConfirmLimits: true}); resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "burst_unavailable") {
		t.Errorf("on: %d %s", resp.StatusCode, body)
	}
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil))
	if st.Burst.Mode != api.BurstDryRun || st.MergesPerDayTarget != 0 {
		t.Fatalf("after refusals: %+v", st)
	}
	// A full save never touches it: not from an older page, and not to turn
	// it on.
	st.Burst = on
	e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", st)
	if b := get(); b.Mode != api.BurstDryRun || len(b.Pools) != 1 {
		t.Fatalf("after PUT: %+v", b)
	}
}

// The dry run on the Overview and in MCP: the waiting fixture's three jobs
// (12, 5 and 2 minutes old) ask for labels no runner has.
func TestBurstDryRun(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","big"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	overview := func(q string) api.Overview {
		return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil))
	}
	if ov := overview(""); ov.Burst != nil {
		t.Fatalf("off: %+v", ov.Burst)
	}
	now := f.e.now()
	// A sample rests on a sync that was no later than it.
	synced := func(from, to time.Time) {
		t.Helper()
		if _, err := f.e.st.DB.Exec(`UPDATE jobs SET synced_at = ? WHERE synced_at = ?`, to.Unix(), from.Unix()); err != nil {
			t.Fatal(err)
		}
		st, err := f.e.st.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		st.LastSuccessAt = &to
		if err := f.e.st.PutState(t.Context(), "github_status", st); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.e.srv.recordQueueSample(t.Context(), now.Add(-3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	set := burstDryRun()
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	synced(now, now.Add(-time.Minute))
	if err := f.e.srv.recordQueueSample(t.Context(), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	synced(now.Add(-time.Minute), now)
	b := overview("").Burst
	if b == nil || b.Mode != api.BurstDryRun || b.Wanted != 1 || b.Reason != "" || len(b.Groups) != 1 {
		t.Fatalf("dry run: %+v", b)
	}
	if g := b.Groups[0]; g.Repo != "acme/web" || g.Waiting != 3 || g.Overdue != 1 || g.Wanted != 1 || g.Reason != "" {
		t.Fatalf("group: %+v", g)
	}
	// One recorded minute is under a tenth of an hour; the sample from when
	// burst was off is not coverage.
	if b.Day.PeakVMs != 1 || b.Day.VMHours != 0 || b.Day.HoursCovered != 0 {
		t.Fatalf("day: %+v", b.Day)
	}
	// With the oldest two overdue and room for one, the other is counted, now
	// and in the day's samples.
	set.WaitS, set.MaxVMs = 240, 1
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	if err := f.e.srv.recordQueueSample(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if b := overview("").Burst; b.Wanted != 1 || b.Unserved != 1 || b.Reason != api.BurstReasonMaxVMs || b.Day.PeakUnserved != 1 {
		t.Fatalf("one VM at most: %+v", b)
	}
	// 2 VMs in 36 samples of 2 minutes: 2.4 VM-hours, at $5 an hour over a
	// $10 day.
	two := 2
	for m := 190; m > 10; m -= 5 {
		if err := f.e.st.AddQueueSample(t.Context(), store.QueueSample{T: now.Add(-time.Duration(m) * time.Minute), BurstWanted: &two}, nil); err != nil {
			t.Fatal(err)
		}
	}
	set.VMUSDPerHour = 5
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	if b := overview("").Burst; b.Wanted != 0 || b.Reason != api.BurstReasonSpendCap || b.Day.VMHours != 2.4 || b.Day.USD != 12 || b.MaxUSDPerDay != 10 {
		t.Fatalf("spend cap: %+v", b)
	}
	set.VMUSDPerHour = 0.456
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	// A project filter narrows the page, never the decision.
	ov := overview("&repos=acme/api")
	if ov.Waiting.Jobs != 0 || ov.Burst == nil || ov.Burst.Wanted-ov.Burst.Kept != 1 || ov.FleetWide[len(ov.FleetWide)-1] != "burst" {
		t.Fatalf("filtered: waiting %d, burst %+v, fleet_wide %v", ov.Waiting.Jobs, ov.Burst, ov.FleetWide)
	}
	// So does a runner filter, here for runners the fleet does not have.
	ov = overview("&runner_labels=gpu")
	if !ov.Waiting.Scoped || ov.Waiting.IdleRunners != 0 || ov.Burst == nil || ov.Burst.Wanted != 1 || len(ov.Burst.Groups) != 1 {
		t.Fatalf("runner filter: %+v", ov.Burst)
	}
	out, _, err := f.e.srv.toolFleetSummary(t.Context(), json.RawMessage(`{"window":"1h"}`))
	if err != nil {
		t.Fatal(err)
	}
	fs := out.(*mcp.FleetSummary)
	if fs.Burst == nil || fs.Burst.Mode != api.BurstDryRun || fs.Burst.Wanted != 1 || len(fs.Burst.Groups) != 1 || fs.Burst.Groups[0].OldestWaitS == nil || *fs.Burst.Groups[0].OldestWaitS < 720 {
		t.Fatalf("MCP: %+v", fs.Burst)
	}

	// Jobs held for an approval need no runner yet: they still wait on the
	// Overview, and call for no VM.
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET status = 'waiting' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	if ov := overview(""); ov.Waiting.Jobs != 3 || ov.Burst.Wanted != ov.Burst.Kept || len(ov.Burst.Groups) != 0 {
		t.Fatalf("held jobs: waiting %d, burst %+v", ov.Waiting.Jobs, ov.Burst)
	}
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET status = 'queued' WHERE status = 'waiting'`); err != nil {
		t.Fatal(err)
	}
	// Syncing is paused: the queue is not known, and the sample says so
	// instead of storing a 0.
	status, err := f.e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paused := status
	paused.PauseReason = api.GitHubPauseReserve
	if err := f.e.st.PutState(t.Context(), "github_status", paused); err != nil {
		t.Fatal(err)
	}
	if b := overview("").Burst; b.Wanted != b.Kept || b.Reason != api.BurstReasonStale {
		t.Fatalf("paused: %+v", b)
	}
	if err := f.e.srv.recordQueueSample(t.Context(), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	samples, err := f.e.st.BurstSamples(t.Context(), now.Add(time.Second), now.Add(time.Second))
	if err != nil || len(samples) != 1 || samples[0].BurstWanted != nil {
		t.Fatalf("paused sample: %+v, %v", samples, err)
	}
	// GitHub last read 6 minutes ago.
	old := now.Add(-6 * time.Minute)
	status.LastSuccessAt = &old
	if err := f.e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	if b := overview("").Burst; b.Wanted != b.Kept || b.Reason != api.BurstReasonStale {
		t.Fatalf("stale: %+v", b)
	}
}

func TestBurstUsage(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration, n int) store.QueueSample {
		return store.QueueSample{T: now.Add(-ago), BurstWanted: &n}
	}
	span := 10 * time.Minute
	for _, tc := range []struct {
		name    string
		samples []store.QueueSample
		want    api.BurstUsage
	}{
		{"none", nil, api.BurstUsage{}},
		{"a gap counts for one span only", []store.QueueSample{at(3*time.Hour, 6), at(30*time.Minute, 6)}, api.BurstUsage{PeakVMs: 6, VMHours: 2, HoursCovered: 0.3}},
		{"up to now", []store.QueueSample{at(6*time.Minute, 5)}, api.BurstUsage{PeakVMs: 5, VMHours: 0.5, HoursCovered: 0.1}},
		{"the most jobs left waiting", []store.QueueSample{{T: now.Add(-12 * time.Minute), BurstWanted: new(int), BurstUnserved: 7}, at(6*time.Minute, 0)}, api.BurstUsage{PeakUnserved: 7, HoursCovered: 0.2}},
		{"off is not coverage", []store.QueueSample{{T: now.Add(-time.Hour)}}, api.BurstUsage{}},
		{"ended as the window began", []store.QueueSample{at(24*time.Hour+span, 9)}, api.BurstUsage{}},
		{"ended before the window", []store.QueueSample{at(25*time.Hour, 9)}, api.BurstUsage{}},
	} {
		if got := burstUsage(tc.samples, span, now); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// Two idle runners take two of three overdue jobs; the third still calls for
// a VM, on the Overview and in the recorded sample. A runner turning busy or
// idle moves the count by one.
func TestBurstIdleRunnersTakeOneJobEach(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux"]' WHERE status = 'queued'`); err != nil {
		t.Fatal(err)
	}
	set := burstDryRun()
	set.WaitS = 60
	f.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{Burst: &set})
	now := f.e.now()
	for i, busy := range []bool{false, true} {
		(&routingFixture{e: f.e}).beat(f.build1, "linux", "amd64",
			api.RunnerState{RootHash: "ccccccccccc1", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true},
			api.RunnerState{RootHash: "ccccccccccc2", Name: "build-1-b", Scope: "acme/web", Managed: true, Listener: true, Busy: busy})
		want := i + 1
		b := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Burst
		if b.Wanted != want || len(b.Groups) != 1 || b.Groups[0].Overdue != 3 || b.Groups[0].Reason != api.BurstReasonIdleRunner {
			t.Fatalf("%d idle: %+v", 2-i, b)
		}
		at := now.Add(time.Duration(i) * time.Second)
		if err := f.e.srv.recordQueueSample(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		samples, err := f.e.st.BurstSamples(t.Context(), at, at)
		if err != nil || len(samples) != 1 || samples[0].BurstWanted == nil || *samples[0].BurstWanted != want {
			t.Fatalf("%d idle: sample %+v, %v", 2-i, samples, err)
		}
	}
}
