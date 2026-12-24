package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// waitingFixture (SPEC.md §7 "Waiting jobs"): three acme/web jobs wait for
// [self-hosted, macos, mac-ci]. mac-1's two runners carry mac-ci and are
// busy. Idle: release-1's release-only runner, build-1's two Linux runners
// (acme/web) and build-2's runner registered to acme/api.
type waitingFixture struct {
	e                        *testEnv
	mac, rel, build1, build2 api.EnrollResponse
}

func newWaitingFixture(t *testing.T) *waitingFixture {
	t.Helper()
	return newWaitingFixtureWithRole(t, "mac-ci")
}

func newWaitingFixtureWithRole(t *testing.T, role string) *waitingFixture {
	t.Helper()
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web", "acme/api")
	f := &waitingFixture{e: e, mac: e.mustEnroll(), rel: e.mustEnroll(), build1: e.mustEnroll(), build2: e.mustEnroll()}
	e.login()
	rf := &routingFixture{e: e}
	rf.beat(f.mac, "darwin", "arm64",
		api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "mac-1-a", Scope: "acme/web", Managed: true, Listener: true, Busy: true, Labels: []string{role}},
		api.RunnerState{RootHash: "aaaaaaaaaaa2", Name: "mac-1-b", Scope: "acme/web", Managed: true, Listener: true, Busy: true, Labels: []string{role}})
	rf.beat(f.rel, "darwin", "arm64",
		api.RunnerState{RootHash: "bbbbbbbbbbb1", Name: "release-1-a", Scope: "acme/web", Managed: true, Listener: true, Labels: []string{"acme-release"}})
	rf.beat(f.build1, "linux", "amd64",
		api.RunnerState{RootHash: "ccccccccccc1", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true},
		api.RunnerState{RootHash: "ccccccccccc2", Name: "build-1-b", Scope: "acme/web", Managed: true, Listener: true})
	rf.beat(f.build2, "linux", "amd64",
		api.RunnerState{RootHash: "ddddddddddd1", Name: "build-2-a", Scope: "acme/api", Managed: true, Listener: true})
	now := e.now()
	// Confirmed by the last sync (SPEC.md §3.1), except job 205.
	for _, j := range []struct {
		id      int
		status  string
		ageMin  int
		labels  string
		syncedN bool
	}{
		{201, "queued", 12, `["self-hosted","macos","mac-ci"]`, true},
		{202, "queued", 5, `["self-hosted","macOS","mac-ci"]`, true},
		{203, "queued", 2, `["self-hosted","macos","mac-ci"]`, true},
		{204, "in_progress", 30, `["self-hosted","macos","mac-ci"]`, true},
		{205, "queued", 1, `["self-hosted","macos","mac-ci"]`, false},
	} {
		var synced any
		if j.syncedN {
			synced = now.Unix()
		}
		if _, err := e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
			VALUES (?, 1, 'acme/web', 'CI', 'test', ?, ?, ?, ?)`, j.id, j.status, now.Add(-time.Duration(j.ageMin)*time.Minute).Unix(), strings.ReplaceAll(j.labels, "mac-ci", role), synced); err != nil {
			t.Fatal(err)
		}
	}
	connectGitHub(t, e.st)
	status, err := e.st.JobGitHubStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	status.Configured, status.LastSuccessAt = true, &now
	if err := e.st.PutState(t.Context(), "github_status", status); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestOverviewWaitingBesideIdleRunners(t *testing.T) {
	f := newWaitingFixture(t)
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	w := ov.Waiting
	if w.Jobs != 3 || len(w.Groups) != 1 {
		t.Fatalf("waiting: %+v", w)
	}
	// Labels differ only in case: one group, matched like Routing does.
	if g := w.Groups[0]; g.Repo != "acme/web" || g.Jobs != 3 || g.Eligible != 2 || g.EligibleBusy != 2 || g.Hosted ||
		!g.OldestCreatedAt.Equal(f.e.now().Add(-12*time.Minute).Truncate(time.Second)) {
		t.Fatalf("group: %+v", g)
	}
	if w.IdleRunners != 4 || w.IdleCanTake != 0 || w.IdleCantTake != 4 || w.IdleCantTakeReserved != 1 || w.IdleCantTakeLabels != 2 || w.IdleCantTakeScope != 1 {
		t.Fatalf("idle: %+v", w)
	}
	if len(w.ReservedLabels) != 1 || w.ReservedLabels[0] != "acme-release" {
		t.Fatalf("reserved labels: %v", w.ReservedLabels)
	}
	if ov.Runners.Online != 6 || ov.Runners.Busy != 2 || ov.Runners.Reserved != 1 {
		t.Fatalf("runners: %+v", ov.Runners)
	}

	// Machine rows: reserved and idle-can't-take per machine.
	ms := decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil))
	got := map[string][2]int{}
	for _, m := range ms.Items {
		got[m.ID] = [2]int{m.Runners.Reserved, m.IdleCantTake}
		if m.ID == f.rel.MachineID && (len(m.ReservedLabels) != 1 || m.ReservedLabels[0] != "acme-release") {
			t.Errorf("release-1 reserved labels: %v", m.ReservedLabels)
		}
	}
	want := map[string][2]int{f.mac.MachineID: {0, 0}, f.rel.MachineID: {1, 0}, f.build1.MachineID: {0, 2}, f.build2.MachineID: {0, 1}}
	for id, v := range want {
		if got[id] != v {
			t.Errorf("machine %s: reserved, idle can't take = %v, want %v", id, got[id], v)
		}
	}

	// A draining machine's runners leave the picture.
	f.e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+f.build1.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	ov = decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if ov.Waiting.IdleCantTakeLabels != 0 || ov.Waiting.IdleRunners != 2 {
		t.Fatalf("draining: %+v", ov.Waiting)
	}
}

// Nothing self-hosted waits: idle runners are plain idle, never "can't
// take"; reserved runners still count as reserved.
func TestOverviewWaitingNothingSelfHosted(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["ubuntu-latest"]'`); err != nil {
		t.Fatal(err)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if w := ov.Waiting; w.Jobs != 3 || w.IdleCantTake != 0 || !w.Groups[0].Hosted || ov.Runners.Reserved != 1 {
		t.Fatalf("hosted only: %+v reserved %d", w, ov.Runners.Reserved)
	}
}

// Queue samples feed the chart: recorded, bucketed by the most at once,
// null where no sample covers a bucket (before recording began), and
// deleted after SampleRetention.
func TestQueueSamplesSeries(t *testing.T) {
	f := newWaitingFixture(t)
	s, ctx := f.e.srv, t.Context()
	now := f.e.now()
	if err := s.recordQueueSample(ctx, now.Add(-2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := f.e.st.QueueSamples(ctx, now.Add(-time.Hour), now)
	if err != nil || len(got) != 1 || got[0].Waiting != 3 || got[0].IdleCantTake != 4 || got[0].OldestWaitS == nil || *got[0].OldestWaitS != 600 {
		t.Fatalf("recorded: %+v %v", got, err)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	ts := ov.Timeseries
	if ts[0].WaitingJobs != nil || ts[len(ts)-5].WaitingJobs != nil {
		t.Fatalf("before the first sample: %+v", ts[0])
	}
	if p := ts[len(ts)-1]; p.WaitingJobs == nil || *p.WaitingJobs != 3 || p.IdleCantTake == nil || *p.IdleCantTake != 4 {
		t.Fatalf("last bucket: %+v", p)
	}

	// Retention: like machine samples (the fleet row and acme/web's row).
	f.e.advance(store.SampleRetention + time.Hour)
	res, err := f.e.st.Janitor(ctx, f.e.now())
	if err != nil || res.QueueSamples != 2 {
		t.Fatalf("janitor: %+v %v", res, err)
	}
}

func TestQueueSeriesBuckets(t *testing.T) {
	from := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	pts := make([]api.OverviewPt, 6)
	for i := range pts {
		pts[i].T = from.Add(time.Duration(i) * 5 * time.Minute)
	}
	sec := func(v int64) *int64 { return &v }
	samples := []store.QueueSample{
		{T: from.Add(6 * time.Minute), Waiting: 2, OldestWaitS: sec(30), IdleCantTake: 1},
		{T: from.Add(7 * time.Minute), Waiting: 5, OldestWaitS: sec(90), IdleCantTake: 3},
		{T: from.Add(9 * time.Minute), Waiting: 0, IdleCantTake: 0},
		// After a gap: it stands for 2 min (the cap), into the last bucket.
		{T: from.Add(24 * time.Minute), Waiting: 1, OldestWaitS: sec(10), IdleCantTake: 0},
	}
	queueSeries(pts, samples, 5*time.Minute, 2*time.Minute, from.Add(30*time.Minute))
	val := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	got := []any{}
	for _, p := range pts {
		got = append(got, val(p.WaitingJobs))
	}
	want := []any{nil, 5, 0, nil, 1, 1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("waiting by bucket = %v, want %v", got, want)
		}
	}
	if *pts[1].WaitingOldestS != 90 || *pts[1].IdleCantTake != 3 || *pts[2].WaitingOldestS != 0 {
		t.Fatalf("bucket 1: %+v %+v", pts[1], pts[2])
	}
}

func TestFleetSummaryWaiting(t *testing.T) {
	f := newWaitingFixture(t)
	out, _, err := f.e.srv.toolFleetSummary(t.Context(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	fs := out.(*mcp.FleetSummary)
	w := fs.Waiting
	if w.Jobs != 3 || w.IdleCantTake != 4 || w.IdleCantTakeReserved != 1 || len(w.Groups) != 1 || w.Groups[0].Eligible != 2 ||
		w.Groups[0].OldestWaitS == nil || *w.Groups[0].OldestWaitS != 720 || fs.Runners.Reserved != 1 {
		t.Fatalf("fleet_summary.waiting: %+v runners %+v", w, fs.Runners)
	}
}

// Security review of #170: anyone who can push a workflow can queue jobs
// with long label lists. fleet_summary must still fit MaxResult: a group
// keeps 8 labels with "and N more", and groups are dropped from the end
// to fit, marked truncated, while the counts cover every waiting job.
func TestFleetSummaryWaitingFitsCap(t *testing.T) {
	for _, c := range []struct {
		name string
		ch   string
		cut  bool // groups must be dropped to fit
	}{
		{"plain", "a", false},
		// "<" is escaped as < in JSON, again in the text copy: groups go.
		{"escaped", "<", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWaitingFixture(t)
			for g := range mcp.MaxWaitingGroups {
				labels := make([]string, mcpMaxLabels)
				for i := range labels {
					p := fmt.Sprintf("g%02d-l%02d-", g, i)
					labels[i] = p + strings.Repeat(c.ch, mcp.MaxText-len(p))
				}
				raw, _ := json.Marshal(labels)
				if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
					VALUES (?, 1, 'acme/web', 'CI', 'test', 'queued', ?, ?, ?)`, 300+g, f.e.now().Add(-time.Minute).Unix(), string(raw), f.e.now().Unix()); err != nil {
					t.Fatal(err)
				}
			}
			res := callTool(t, f.e.srv, "fleet_summary", map[string]any{})
			sc := structured(t, res)
			raw, _ := json.Marshal(res) // the whole tool result, text copy included
			if len(raw) > mcp.MaxResult {
				t.Fatalf("%d bytes", len(raw))
			}
			w := sc["waiting"].(map[string]any)
			groups := w["groups"].([]any)
			if w["truncated"] != true || w["jobs"].(float64) != 23 {
				t.Fatalf("truncated %v, jobs %v", w["truncated"], w["jobs"])
			}
			if cut := len(groups) < mcp.MaxWaitingGroups; cut != c.cut || len(groups) == 0 {
				t.Fatalf("%d groups; cut expected %v", len(groups), c.cut)
			}
			for _, g := range groups {
				g := g.(map[string]any)
				if g["repo"] != "acme/web" {
					continue
				}
				if n := len(g["labels"].([]any)); n > mcp.MaxWaitingLabels {
					t.Fatalf("%d labels", n)
				}
				if len(g["labels"].([]any)) == mcp.MaxWaitingLabels && g["more_labels"].(float64) != mcpMaxLabels-mcp.MaxWaitingLabels {
					t.Fatalf("more_labels %v", g["more_labels"])
				}
			}
		})
	}
}

// With a project filter (SPEC §7.1) waiting jobs and "can't take them"
// follow it, like the Live jobs list; runners, reserved runners and the
// chart's can't-take band stay fleet-wide and are listed in fleet_wide.
// Queue samples sum the filter's repos.
func TestWaitingUnderProjectFilter(t *testing.T) {
	f := newWaitingFixture(t)
	now := f.e.now()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (301, 2, 'acme/api', 'Tests', 'go test', 'queued', ?, '["self-hosted","linux"]', ?)`, now.Add(-4*time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	s, ctx := f.e.srv, t.Context()
	if err := s.recordQueueSample(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	last := func(ov api.Overview) api.OverviewPt { return ov.Timeseries[len(ov.Timeseries)-1] }

	all := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if all.Waiting.Jobs != 4 || *last(all).WaitingJobs != 4 || all.FleetWide != nil {
		t.Fatalf("all: jobs %d, lane %v", all.Waiting.Jobs, *last(all).WaitingJobs)
	}

	// acme/api: one job, which build-2's runner can take. build-1's acme/web
	// runners are out of scope for it now; reserved stays fleet-wide.
	api1 := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&repos=acme/api", nil))
	w := api1.Waiting
	if w.Jobs != 1 || len(w.Groups) != 1 || w.Groups[0].Repo != "acme/api" || w.IdleCanTake != 1 || w.IdleCantTakeScope != 2 ||
		w.IdleCantTakeReserved != 1 || w.IdleRunners != 4 {
		t.Fatalf("acme/api waiting: %+v", w)
	}
	if w.IdleRunners != all.Waiting.IdleRunners {
		t.Fatalf("waiting.idle_runners is fleet-wide: %d with repos, %d without", w.IdleRunners, all.Waiting.IdleRunners)
	}
	if api1.Runners.Reserved != 1 || len(w.ReservedLabels) != 1 {
		t.Fatalf("reserved must stay fleet-wide: %d %v", api1.Runners.Reserved, w.ReservedLabels)
	}
	// Fleet-wide, build-2 can take the acme/api job: 3 idle can't take any.
	p := last(api1)
	if p.WaitingJobs == nil || *p.WaitingJobs != 1 || *p.WaitingOldestS != 180 || *p.IdleCantTake != 3 {
		t.Fatalf("acme/api lane: waiting %v oldest %v can't take %v", *p.WaitingJobs, *p.WaitingOldestS, *p.IdleCantTake)
	}
	for _, want := range []string{"runners", "waiting.idle_runners", "waiting.reserved_labels", "timeseries.idle_cant_take"} {
		if !slices.Contains(api1.FleetWide, want) {
			t.Errorf("fleet_wide lacks %s: %v", want, api1.FleetWide)
		}
	}

	// A filter whose repo has nothing waiting: the lane reads 0, not no data.
	if _, err := f.e.st.DB.Exec(`DELETE FROM jobs WHERE id = 301`); err != nil {
		t.Fatal(err)
	}
	if err := s.recordQueueSample(ctx, now); err != nil {
		t.Fatal(err)
	}
	api2 := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&repos=acme/api", nil))
	if p := last(api2); p.WaitingJobs == nil || *p.WaitingJobs != 1 {
		// The last bucket holds both samples: the most waiting at once.
		t.Fatalf("acme/api lane after: %+v", p)
	}
	if api2.Waiting.Jobs != 0 || api2.Waiting.IdleCantTake != 0 {
		t.Fatalf("nothing waits for acme/api: %+v", api2.Waiting)
	}

	// Machines: can't-take follows the filter.
	ms := decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines?repos=acme/web", nil))
	for _, m := range ms.Items {
		if m.ID == f.build1.MachineID && (m.IdleCantTake != 2 || m.ServesFilter == nil || !*m.ServesFilter) {
			t.Fatalf("build-1 under acme/web: %+v", m)
		}
	}

	// fleet_summary: the same, with waiting.idle_runners in fleet_wide.
	out, _, err := s.toolFleetSummary(ctx, json.RawMessage(`{"repos":["acme/web"]}`))
	if err != nil {
		t.Fatal(err)
	}
	fs := out.(*mcp.FleetSummary)
	whole, _, err := s.toolFleetSummary(ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fs.Waiting.IdleRunners, whole.(*mcp.FleetSummary).Waiting.IdleRunners; got != want {
		t.Fatalf("fleet_summary waiting.idle_runners is fleet-wide: %d with repos, %d without", got, want)
	}
	if fs.Waiting.Jobs != 3 || !slices.Contains(fs.FleetWide, "waiting.idle_runners") || !slices.Contains(fs.FleetWide, "runners") {
		t.Fatalf("fleet_summary under filter: %+v %v", fs.Waiting, fs.FleetWide)
	}
}

// #170 review (Codex): the first successful poll must not store a false 0.
// A new database, one queued job on GitHub: the sample after the poll
// counts it, like the live Waiting card.
func TestFirstPollQueueSampleCountsQueuedJob(t *testing.T) {
	s := jobTestServer(t, false)
	ctx := t.Context()
	now := s.Now()
	created := now.Add(-5 * time.Minute)
	run := github.Run{ID: 11, Name: "CI", Event: "push", Branch: "main", Created: created, Updated: created, Status: "queued", Attempt: 1}
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4200")
		switch r.URL.Path {
		case "/repos/acme/web":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/repos/acme/web/actions/runs":
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{run}})
		case "/repos/acme/web/actions/runs/11":
			testJSON(t, w, run)
		case "/repos/acme/web/actions/runs/11/jobs":
			testJSON(t, w, map[string]any{"jobs": []github.Job{{ID: 21, Attempt: 1, Name: "test", Status: "queued", Created: created,
				Labels: []string{"self-hosted", "macos"}}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fake.Close()
	s.jobs.githubBase = fake.URL
	if err := s.Store.PutSetting(ctx, store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.PutSecret(ctx, store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pollCycle(ctx); err != nil {
		t.Fatal(err)
	}
	live, err := s.waitingPicture(ctx, now)
	if err != nil || live.now.Jobs != 1 {
		t.Fatalf("live waiting after the poll: %d %v", live.now.Jobs, err)
	}
	got, err := s.Store.QueueSamples(ctx, now.Add(-time.Hour), now.Add(time.Minute))
	if err != nil || len(got) != 1 {
		t.Fatalf("samples: %+v %v", got, err)
	}
	if got[0].Waiting != 1 || got[0].OldestWaitS == nil || *got[0].OldestWaitS != 300 {
		t.Fatalf("first sample: waiting %d oldest %v, want 1 and 300 s", got[0].Waiting, got[0].OldestWaitS)
	}
}

// #170 security review: a repo no longer watched gets no per-repo row; the
// fleet row still counts its jobs.
func TestQueueSampleRowsOnlyForWatchedRepos(t *testing.T) {
	f := newWaitingFixture(t)
	now := f.e.now()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, created_at, labels_json, synced_at)
		VALUES (401, 3, 'acme/old', 'CI', 'test', 'queued', ?, '["self-hosted"]', ?)`, now.Add(-time.Minute).Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.e.srv.recordQueueSample(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var repos []string
	rows, err := f.e.st.DB.Query(`SELECT repo FROM queue_samples ORDER BY repo`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		repos = append(repos, r)
	}
	rows.Close()
	if strings.Join(repos, ",") != ",acme/web" {
		t.Fatalf("rows: %q, want the fleet row and acme/web", repos)
	}
	all, err := f.e.st.QueueSamples(t.Context(), now.Add(-time.Minute), now)
	if err != nil || len(all) != 1 || all[0].Waiting != 4 {
		t.Fatalf("fleet row must count acme/old: %+v %v", all, err)
	}
}
