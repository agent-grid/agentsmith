package server

import (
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
	got := providerUsage([]store.JobRecord{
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
	if got := providerUsage(nil); got == nil || len(got) != 0 {
		t.Errorf("empty window = %#v, want []", got)
	}
}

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
	if got := jobs(); len(got) != 1 || got[0].Provider != api.ProviderOther {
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
	if st.ProviderRules == nil || len(st.ProviderRules) != 0 || jobs()[0].Provider != api.ProviderOther {
		t.Fatalf("cleared = %+v", st.ProviderRules)
	}
}
