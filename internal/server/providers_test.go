package server

import (
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestProviderUsage(t *testing.T) {
	d := func(s float64) *float64 { return &s }
	rec := func(p string, s *float64) store.JobRecord {
		return store.JobRecord{Job: api.Job{Provider: p, DurationS: s}}
	}
	got, split := providerUsage([]store.JobRecord{
		rec(api.ProviderOther, d(60)), rec(api.ProviderFleet, d(600)), rec("", nil),
		rec(api.ProviderBlacksmith, d(120)), rec(api.ProviderBlacksmith, d(180)), rec(api.ProviderGitHub, nil),
	})
	want := []api.ProviderUsage{
		{Provider: api.ProviderGitHub, Name: "GitHub-hosted", Jobs: 1},
		{Provider: api.ProviderBlacksmith, Name: "Blacksmith", Jobs: 2, Minutes: 5},
		{Provider: api.ProviderOther, Name: "Other", Jobs: 1, Minutes: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("providerUsage = %+v, want %+v", got, want)
	}
	if split != (api.RunnerMinutes{Fleet: 10, Outside: 6, Total: 16}) {
		t.Errorf("runner minutes = %+v", split)
	}
	if got, split := providerUsage(nil); got == nil || len(got) != 0 || split != (api.RunnerMinutes{}) {
		t.Errorf("empty window = %#v %+v, want [] and zero", got, split)
	}
}

// Fleet + outside is the total, the outside part is the sum of the provider
// rows, and the fleet part is the fleet jobs' minutes, on the demo's mix of
// providers, in every Overview window.
func TestRunnerMinutesAddUp(t *testing.T) {
	s := sparseDemoTestServer(t)
	relaxMCPDeadline(s)
	for _, w := range []string{"1h", "24h", "7d"} {
		ov, err := s.computeOverview(t.Context(), w, windows[w])
		if err != nil {
			t.Fatal(err)
		}
		m := ov.RunnerMinutes
		if m.Total != m.Fleet+m.Outside {
			t.Errorf("%s: total %v != fleet %v + outside %v", w, m.Total, m.Fleet, m.Outside)
		}
		var providers float64
		for _, p := range ov.Providers {
			providers += p.Minutes
		}
		if !near(m.Outside, providers) || !near(m.Fleet, ov.Jobs.Minutes) || !near(m.Outside, ov.HostedMinutes+ov.OtherMinutes) {
			t.Errorf("%s: %+v; providers %v, jobs.minutes %v, hosted+other %v", w, m, providers, ov.Jobs.Minutes, ov.HostedMinutes+ov.OtherMinutes)
		}
		if w == "7d" && (m.Fleet <= 0 || m.Outside <= 0) {
			t.Errorf("demo 7d has no fleet or outside minutes: %+v", m)
		}
		// fleet_summary: the same split for the same window, in whole minutes
		// that still add up.
		sum := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": w}))
		rm := sum["runner_minutes"].(map[string]any)
		f, o, tot := rm["fleet"].(float64), rm["outside"].(float64), rm["total"].(float64)
		if f+o != tot || f != math.Round(m.Fleet) || o != math.Round(m.Outside) {
			t.Errorf("%s: fleet_summary runner_minutes %v, overview %+v", w, rm, m)
		}
		if m.Total > 0 {
			if pct, _ := rm["outside_pct"].(float64); math.Abs(pct-m.Outside/m.Total*100) > 0.05 {
				t.Errorf("%s: outside_pct %v, exact %v", w, rm["outside_pct"], m.Outside/m.Total*100)
			}
		}
	}
}

// relaxMCPDeadline gives tool calls on a week of demo data a test-sized
// deadline. These tests check what fleet_summary returns, not how fast:
// under -race on a loaded CI runner it can pass the 10 s production
// deadline (mcp.CallTimeout, unchanged), which internal/mcp tests on its
// own (TestToolErrors). See #184.
func relaxMCPDeadline(s *Server) { s.mcp.srv.Timeout = 2 * time.Minute }

// near compares sums of the same terms added in a different order.
func near(a, b float64) bool { return math.Abs(a-b) <= 1e-6*math.Max(1, math.Abs(a)) }

func TestOutsideBusy(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	at := func(m int) *time.Time { v := t0.Add(time.Duration(m) * time.Minute); return &v }
	points := []api.OverviewPt{{T: t0}, {T: t0.Add(5 * time.Minute)}}
	outsideBusy(points, []store.JobRecord{
		{Job: api.Job{Provider: api.ProviderBlacksmith, StartedAt: at(0), CompletedAt: at(5)}},
		{Job: api.Job{Provider: api.ProviderOther, StartedAt: at(5)}}, // still running at now
		{Job: api.Job{Provider: api.ProviderFleet, StartedAt: at(0), CompletedAt: at(10)}},
	}, 5*time.Minute, t0.Add(10*time.Minute))
	if *points[0].OutsideBusyRunners != 1 || *points[1].OutsideBusyRunners != 1 {
		t.Fatalf("busy = %v, %v", *points[0].OutsideBusyRunners, *points[1].OutsideBusyRunners)
	}
}

func TestOutsideBusyCountsJobsCreatedEarlier(t *testing.T) {
	from := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	at := func(m int) *time.Time { v := from.Add(time.Duration(m) * time.Minute); return &v }
	kept := runningAfter([]store.JobRecord{
		{Job: api.Job{ID: 1, Provider: api.ProviderBlacksmith, StartedAt: at(-30), CompletedAt: at(5)}}, // overlaps
		{Job: api.Job{ID: 2, Provider: api.ProviderOther, StartedAt: at(-30)}},                          // still running
		{Job: api.Job{ID: 3, Provider: api.ProviderGitHub, StartedAt: at(-30), CompletedAt: at(-1)}},    // done before
		{Job: api.Job{ID: 4, Provider: api.ProviderFleet, StartedAt: at(-30)}},                          // fleet
	}, from)
	if len(kept) != 2 || kept[0].ID != 1 || kept[1].ID != 2 {
		t.Fatalf("kept = %+v", kept)
	}
	points := []api.OverviewPt{{T: from}}
	outsideBusy(points, kept, 10*time.Minute, from.Add(10*time.Minute))
	if *points[0].OutsideBusyRunners != 1.5 {
		t.Fatalf("busy = %v, want 1.5", *points[0].OutsideBusyRunners)
	}
}

func TestCleanProviderRules(t *testing.T) {
	got, err := cleanProviderRules([]api.ProviderRule{{Prefix: " acme-ci- ", Name: " Acme CI "}})
	if err != nil || len(got) != 1 || got[0] != (api.ProviderRule{Prefix: "acme-ci-", Name: "Acme CI"}) {
		t.Fatalf("clean = %+v, %v", got, err)
	}
	for _, bad := range [][]api.ProviderRule{
		{{Prefix: "", Name: "x"}},
		{{Prefix: "a b", Name: "x"}},
		{{Prefix: "a", Name: ""}},
		{{Prefix: "a", Name: "Fleet"}},
		{{Prefix: "a", Name: "x\u0007y"}},
		{{Prefix: "a-", Name: "x"}, {Prefix: "A-", Name: "y"}},
		{{Prefix: strings.Repeat("a", maxRulePrefixLen+1), Name: "x"}},
	} {
		if _, err := cleanProviderRules(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if _, err := cleanProviderRules(make([]api.ProviderRule, maxProviderRules+1)); err == nil {
		t.Error("too many rules accepted")
	}
}

func TestProviderRulesPatchReclassifies(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	now := time.Now().UTC()
	if _, err := e.st.DB.ExecContext(t.Context(), `INSERT INTO jobs(id,run_id,repo,workflow_name,name,status,conclusion,created_at,
		runner_id,runner_name,runner_group_name,ran_on,labels_json,html_url) VALUES (1,1,'acme/web','Checks','Test','completed','success',?,
		7,'acme-ci-1','Default','other','["acme-ci-large"]','')`, now.Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	jobs := func() []api.Job {
		return decode[api.List[api.Job]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs", nil)).Items
	}
	if got := jobs(); len(got) != 1 || got[0].Provider != api.ProviderOwnNoAgent || got[0].RanOn != api.RanOnOwnNoAgent {
		t.Fatalf("before = %+v", got)
	}
	rules := []api.ProviderRule{{Prefix: "acme-ci-", Name: "Acme CI"}}
	st := decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{ProviderRules: &rules}))
	if len(st.ProviderRules) != 1 || st.ProviderRules[0].Name != "Acme CI" {
		t.Fatalf("settings = %+v", st.ProviderRules)
	}
	if got := jobs(); got[0].Provider != "custom:Acme CI" {
		t.Fatalf("after = %q", got[0].Provider)
	}
	filtered := decode[api.List[api.Job]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?provider="+url.QueryEscape("custom:Acme CI"), nil)).Items
	if len(filtered) != 1 {
		t.Fatalf("filtered = %d", len(filtered))
	}
	bad := []api.ProviderRule{{Prefix: "x y", Name: "z"}}
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/settings", api.SettingsPatch{ProviderRules: &bad})
	empty := []api.ProviderRule{}
	st = decode[api.Settings](t, e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{ProviderRules: &empty}))
	if st.ProviderRules == nil || len(st.ProviderRules) != 0 || jobs()[0].Provider != api.ProviderOwnNoAgent {
		t.Fatalf("cleared = %+v", st.ProviderRules)
	}
}

// A rule named "Your runners without an agent" moves a runner whose label
// looks like a GitHub image out of Other, and its minutes count as own; one
// named "GitHub larger runners" takes a larger runner out of them.
func TestProviderRulesCorrectOwnRunners(t *testing.T) {
	e := newTestEnv(t)
	e.login()
	start := time.Now().UTC().Add(-time.Hour)
	for i, j := range []struct {
		runner, labels string
		minutes        int
	}{{"studio-1", `["macos-m2"]`, 10}, {"linux-16core_ab12cd34", `["linux-16core"]`, 20}} {
		if _, err := e.st.DB.ExecContext(t.Context(), `INSERT INTO jobs(id,run_id,repo,workflow_name,name,status,conclusion,created_at,started_at,completed_at,
			runner_id,runner_name,runner_group_name,ran_on,labels_json,html_url) VALUES (?,1,'acme/web','Checks','Test','completed','success',?,?,?,?,?,'Big builds','other',?,'')`,
			i+1, start.Unix(), start.Unix(), start.Add(time.Duration(j.minutes)*time.Minute).Unix(), i+1, j.runner, j.labels); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, own float64, ownID, otherID int64, other string) {
		t.Helper()
		ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=24h", nil))
		if ov.RunnerMinutes != (api.RunnerMinutes{Outside: 30, OwnNoAgent: own, Total: 30}) {
			t.Errorf("%s: runner_minutes = %+v", when, ov.RunnerMinutes)
		}
		for q, id := range map[string]int64{"ran_on=own-no-agent": ownID, "provider=" + other: otherID} {
			if got := decode[api.List[api.Job]](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?"+q, nil)).Items; len(got) != 1 || got[0].ID != id {
				t.Errorf("%s: %s = %+v", when, q, got)
			}
		}
	}
	check("no rules", 20, 2, 1, api.ProviderOther)
	rules := []api.ProviderRule{{Prefix: "macos-m2", Name: "Your runners without an agent"}, {Prefix: "linux-16core", Name: "GitHub larger runners"}}
	e.mustStatus(http.StatusOK, "PATCH", "/api/ui/settings", api.SettingsPatch{ProviderRules: &rules})
	check("with rules", 10, 1, 2, api.ProviderGitHubLarger)
}

// Under a project filter, runner_minutes counts only the filtered repos'
// jobs, as providers and jobs do: it still adds up, matches them, is not in
// fleet_wide, and fleet_summary with the same repos agrees (SPEC §7.1).
func TestRunnerMinutesFollowTheFilter(t *testing.T) {
	s := sparseDemoTestServer(t)
	relaxMCPDeadline(s)
	all, err := s.computeOverview(t.Context(), "7d", windows["7d"])
	if err != nil {
		t.Fatal(err)
	}
	ov, err := s.computeOverview(t.Context(), "7d", windows["7d"], "acme/web")
	if err != nil {
		t.Fatal(err)
	}
	m := ov.RunnerMinutes
	var providers float64
	for _, p := range ov.Providers {
		providers += p.Minutes
	}
	if m.Total != m.Fleet+m.Outside || !near(m.Outside, providers) || !near(m.Fleet, ov.Jobs.Minutes) {
		t.Errorf("filtered: %+v; providers %v, jobs.minutes %v", m, providers, ov.Jobs.Minutes)
	}
	if m.Total <= 0 || m.Total >= all.RunnerMinutes.Total {
		t.Errorf("filter did not narrow runner_minutes: %v of %v", m.Total, all.RunnerMinutes.Total)
	}
	for _, f := range ov.FleetWide {
		if strings.HasPrefix(f, "runner_minutes") || f == "providers" {
			t.Errorf("%s listed as fleet-wide", f)
		}
	}
	sum := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "7d", "repos": []any{"acme/web"}}))
	rm := sum["runner_minutes"].(map[string]any)
	if rm["fleet"].(float64) != math.Round(m.Fleet) || rm["outside"].(float64) != math.Round(m.Outside) {
		t.Errorf("fleet_summary with repos: %v, overview %+v", rm, m)
	}
}

// fleet_summary's share follows the card's rule: from the unrounded minutes.
// Codex's repro on #169: 84 s on the fleet, 62 s outside, is 42.5%; the
// rounded whole minutes (1 and 1) would say 50%.
func TestRunnerMinsShareUnrounded(t *testing.T) {
	got := runnerMins(api.RunnerMinutes{Fleet: 84.0 / 60, Outside: 62.0 / 60, Total: 146.0 / 60})
	if got.Fleet != 1 || got.Outside != 1 || got.Total != 2 || got.OutsidePct == nil || math.Abs(float64(*got.OutsidePct)-42.47) > 0.01 {
		t.Fatalf("runnerMins = %+v (pct %v), want 1+1=2 and 42.5%%", got, got.OutsidePct)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"outside_pct":42.5`) {
		t.Fatalf("json %s", b)
	}
	if z := runnerMins(api.RunnerMinutes{}); z.OutsidePct != nil {
		t.Fatalf("no minutes: %+v", z)
	}
}

// The same rule as the card (#169, slot 1 at 2c1a185): outside is the
// rounded exact total (87 s → 1 min, not 0 from per-provider rounding), and
// outside_pct keeps a sub-minute outside share visible (20 s → 0 min, 1.1%).
func TestRunnerMinsSmallOutside(t *testing.T) {
	got := runnerMins(api.RunnerMinutes{Fleet: 30, Outside: 87.0 / 60, Total: 30 + 87.0/60})
	if got.Outside != 1 || got.OutsidePct == nil || *got.OutsidePct <= 0 {
		t.Fatalf("87 s: %+v", got)
	}
	got = runnerMins(api.RunnerMinutes{Fleet: 30, Outside: 20.0 / 60, Total: 30 + 20.0/60})
	if got.Outside != 0 || got.OutsidePct == nil || math.Abs(float64(*got.OutsidePct)-1.1) > 0.05 {
		t.Fatalf("20 s: %+v (pct %v)", got, got.OutsidePct)
	}
}

// Codex (slot 1) on #169 at a7237ef: the boundaries, exact, the same rule as
// the card. 30 s outside is 1 min (six 5 s jobs, which summed as minutes are
// 0.49999999999999994); 29 s is 0; exactly half is not mostly outside.
func TestRunnerMinsBoundaries(t *testing.T) {
	d := func(s float64) *float64 { return &s }
	var recs []store.JobRecord
	for range 6 {
		recs = append(recs, store.JobRecord{Job: api.Job{Provider: api.ProviderOther, DurationS: d(5)}})
	}
	recs = append(recs, store.JobRecord{Job: api.Job{Provider: api.ProviderFleet, DurationS: d(600)}})
	_, split := providerUsage(recs)
	if got := runnerMins(split); got.Outside != 1 || got.Fleet != 10 || got.MostlyOutside {
		t.Fatalf("six 5 s jobs: %+v", got)
	}
	sumOf := func(n int, s float64) (m float64) {
		for range n {
			m += s / 60
		}
		return m
	}
	for _, tc := range []struct {
		outside, fleet float64
		want           int64
		mostly         bool
	}{
		{sumOf(6, 5), 10, 1, false},         // 30 s as a float sum
		{29.0 / 60, 10, 0, false},           // under 30 s
		{89.0 / 60, 0, 1, true},             // 89 s rounds down
		{90.0 / 60, 0, 2, true},             // 90 s rounds up
		{sumOf(3, 23), 69.0 / 60, 1, false}, // 50/50: not a majority
		{70.0 / 60, 69.0 / 60, 1, true},
	} {
		got := runnerMins(api.RunnerMinutes{Fleet: tc.fleet, Outside: tc.outside, Total: tc.fleet + tc.outside})
		if got.Outside != tc.want || got.MostlyOutside != tc.mostly {
			t.Errorf("outside %v min, fleet %v: %+v, want outside %d, mostly %v", tc.outside, tc.fleet, got, tc.want, tc.mostly)
		}
	}
}

// The operator's runners without an agent count as their own (#546): in
// own_no_agent and own_pct, never in the majority warning. The fields older
// clients read keep their meaning.
func TestRunnerMinutesOwnShareCountsRunnersWithoutAgent(t *testing.T) {
	d := func(s float64) *float64 { return &s }
	rec := func(p, runner string, s float64) store.JobRecord {
		return store.JobRecord{Job: api.Job{Provider: p, RunnerName: runner, DurationS: d(s)}}
	}
	records := []store.JobRecord{rec(api.ProviderFleet, "build-1-a", 600), rec(api.ProviderBlacksmith, "blacksmith-x", 300), rec(api.ProviderOther, "pool-a-1", 300)}
	for i := range 7 {
		for range 7 - i {
			records = append(records, rec(api.ProviderOwnNoAgent, "own-"+string(rune('a'+i)), 0))
		}
	}
	records = append(records, rec(api.ProviderOwnNoAgent, "own-a", 1800))
	rows, split := providerUsage(records)
	if split != (api.RunnerMinutes{Fleet: 10, Outside: 40, OwnNoAgent: 30, Total: 50}) {
		t.Fatalf("split = %+v", split)
	}
	if len(rows) != 3 || rows[0].Provider != api.ProviderOwnNoAgent || rows[0].Name != "Your runners without an agent" ||
		strings.Join(rows[0].Runners, ",") != "own-a,own-b,own-c,own-d,own-e" || rows[0].RunnersMore != 2 ||
		rows[1].Runners != nil || rows[2].Provider != api.ProviderOther || rows[2].Runners != nil {
		t.Fatalf("rows = %+v", rows)
	}
	got := runnerMins(split)
	if got.Fleet != 10 || got.Outside != 40 || got.Total != 50 || got.OwnNoAgent != 30 || !got.MostlyOutside || got.MostlyNotOwn ||
		got.OutsidePct == nil || float64(*got.OutsidePct) != 80 || got.OwnPct == nil || float64(*got.OwnPct) != 80 {
		t.Fatalf("runner_minutes = %+v", got)
	}
	if got := runnerMins(api.RunnerMinutes{Fleet: 10, Outside: 40, OwnNoAgent: 10, Total: 50}); !got.MostlyNotOwn {
		t.Fatalf("30 of 50 min on other runners is not flagged: %+v", got)
	}
}
