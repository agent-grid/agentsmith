package store

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

func TestWindowsServiceAttribution(t *testing.T) {
	const repo = "example-org/web"
	cases := []struct {
		name, order, change, want string
	}{
		{name: "inventory arrives last", order: "JHI", want: "build-1"},
		{name: "heartbeat arrives last", order: "IJH", want: "build-1"},
		{name: "job arrives last", order: "HIJ", want: "build-1"},
		{name: "legacy service report", order: "JHI", change: "legacy", want: "build-1"},
		{name: "explicit observe scope", order: "JHI", change: "observe"},
		{name: "watched organization collision", order: "JHI", change: "organization"},
		{name: "flattened repository collision", order: "JHI", change: "collision"},
		{name: "unwatched repository", order: "JHI", change: "unwatched"},
		{name: "duplicate inventory names", order: "JHI", change: "duplicate"},
		{name: "stale inventory", order: "IHJ", change: "old inventory"},
		{name: "stale heartbeat", order: "HIJ", change: "old heartbeat"},
		{name: "different OS", order: "JHI", change: "linux"},
		{name: "wrong GitHub OS", order: "JHI", change: "wrong inventory OS"},
		{name: "duplicate Windows reports", order: "JHI", change: "two reports"},
		{name: "runner ID missing on job", order: "JHI", change: "unknown job runner"},
		{name: "canonical report on temporary machine", order: "JHI", change: "canonical", want: "build-2"},
		{name: "prior job on temporary machine", order: "JHI", change: "prior"},
		{name: "prior job with colliding ID and another name", order: "JHI", change: "different prior", want: "build-1"},
		{name: "different name on job", order: "JHI", change: "different name"},
		{name: "missing name on job", order: "JHI", change: "no name"},
		{name: "ambiguous legacy competitor cannot veto", order: "JHI", change: "legacy competitor", want: "build-1"},
		{name: "duplicate reports despite prior ownership", order: "JHI", change: "two reports and prior"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, err := Open(Memory)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()

			now := time.Date(2026, 1, 5, 16, 0, 0, 0, time.UTC)
			started := now.Add(-96 * time.Hour) // older than the ordinary retry window
			completed := started.Add(363 * time.Second)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := st.DB.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			os := "windows"
			if tc.change == "linux" {
				os = "linux"
			}
			exec(`INSERT INTO machines(id,display_name,os,created_at,last_seen_at)
				VALUES ('build-1','Build 1',?, ?,?),('build-2','Build 2','windows',?,?)`, os, now.Unix(), now.Unix(), now.Unix(), now.Unix())
			watched := []string{repo, "example-org/docs"}
			switch tc.change {
			case "unwatched":
				watched = watched[1:]
			case "collision":
				watched = append(watched, "example/org-web")
			case "organization":
				watched = append(watched, "example-org-web/docs")
			}
			if err := st.PutSetting(ctx, SettingWatchedRepos, watched); err != nil {
				t.Fatal(err)
			}
			if tc.change == "legacy competitor" {
				exec(`INSERT INTO runners(machine_id,root_hash,name,scope,first_seen_at,last_seen_at)
					VALUES ('build-2','b','windows-pr','example-org',?,?)`, now.Unix(), now.Unix())
			}
			if tc.change == "canonical" {
				exec(`INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,first_seen_at,last_seen_at)
					VALUES ('build-2','b','windows-pr',?,30,?,?)`, repo, now.Unix(), now.Unix())
			}
			if tc.change == "prior" || tc.change == "different prior" || tc.change == "two reports and prior" {
				owner, name := "build-2", "windows-pr"
				if tc.change == "different prior" {
					name = "org-runner"
				}
				if tc.change == "two reports and prior" {
					owner = "build-1"
				}
				exec(`INSERT INTO jobs(id,run_id,repo,name,status,created_at,runner_id,runner_name,machine_id)
					VALUES (2,10,?,'Other build','completed',?,30,?,?)`, repo, started.Unix(), name, owner)
			}

			verify := func(want string) {
				t.Helper()
				got, err := st.QueryJobs(ctx, JobQuery{Repo: repo, ID: 1})
				if err != nil || len(got) != 1 {
					t.Fatalf("job query: %v %v", got, err)
				}
				if got[0].MachineID != want || (want != "") != (got[0].RanOn == api.RanOnFleet) ||
					got[0].DurationS == nil || *got[0].DurationS != 363 {
					t.Fatalf("job assigned to %q, want %q; full row: %+v", got[0].MachineID, want, got[0])
				}
			}
			addJob := func() {
				run := github.Run{ID: 10, Attempt: 1, Created: started, Updated: now, Status: "completed"}
				if err := st.UpsertPollRun(ctx, repo, run); err != nil {
					t.Fatal(err)
				}
				runnerID := new(int64)
				*runnerID = 30
				if tc.change == "unknown job runner" {
					runnerID = nil
				}
				name := "windows-pr"
				switch tc.change {
				case "different name":
					name = "org-runner"
				case "no name":
					name = ""
				}
				job := github.Job{ID: 1, Created: started, Started: &started, Completed: &completed,
					Status: "completed", Conclusion: "success", RunnerID: runnerID, RunnerName: name}
				if err := st.SavePollJobs(ctx, repo, run, []github.Job{job}, now); err != nil {
					t.Fatal(err)
				}
			}
			addHeartbeat := func() {
				source, scope, hint := "service", "", "example-org-web"
				switch tc.change {
				case "legacy", "organization":
					source, scope, hint = "", hint, ""
				case "observe":
					source, scope, hint = "observe", hint, ""
				}
				seen := now
				if tc.change == "old heartbeat" {
					seen = now.Add(-6 * time.Minute)
				}
				exec(`INSERT INTO runners(machine_id,root_hash,name,scope,identity_source,service_scope_hint,first_seen_at,last_seen_at)
					VALUES ('build-1','a','windows-pr',?,?,?,?,?)`, scope, source, hint, seen.Unix(), seen.Unix())
				if tc.change == "two reports" || tc.change == "two reports and prior" {
					exec(`INSERT INTO runners(machine_id,root_hash,name,identity_source,service_scope_hint,first_seen_at,last_seen_at)
						VALUES ('build-2','b','windows-pr','service','example-org-web',?,?)`, now.Unix(), now.Unix())
				}
				if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
					t.Fatal(err)
				}
			}
			addInventory := func() {
				runner := github.Runner{ID: 30, Name: "windows-pr", OS: "unknown"}
				runner.Labels = []struct {
					Name string `json:"name"`
				}{{Name: "Windows"}}
				if tc.change == "wrong inventory OS" {
					runner.OS = "linux"
				}
				runners := []github.Runner{runner}
				if tc.change == "duplicate" {
					runner.ID++
					runners = append(runners, runner)
				}
				at := now
				if tc.change == "old inventory" {
					at = now.Add(-31 * time.Minute)
				}
				if err := st.SaveGitHubRunners(ctx, repo, runners, at); err != nil {
					t.Fatal(err)
				}
			}
			for i, trigger := range tc.order {
				switch trigger {
				case 'J':
					addJob()
				case 'H':
					addHeartbeat()
				case 'I':
					addInventory()
				default:
					t.Fatalf("unknown trigger %q", trigger)
				}
				if i != len(tc.order)-1 && tc.change == "" && (tc.order[:i+1] == "J" || tc.order[:i+1] == "JH" || tc.order[:i+1] == "IJ") {
					verify("")
				}
			}
			verify(tc.want)
			if tc.change == "organization" {
				// A flattened SCM identity is ambiguous with this org's name.
				const orgRepo = "example-org-web/docs"
				run := github.Run{ID: 12, Created: now, Updated: now, Status: "completed"}
				if err := st.UpsertPollRun(ctx, orgRepo, run); err != nil {
					t.Fatal(err)
				}
				job := github.Job{ID: 4, Created: now, RunnerName: "windows-pr", Status: "completed"}
				if err := st.SavePollJobs(ctx, orgRepo, run, []github.Job{job}, now); err != nil {
					t.Fatal(err)
				}
				if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
					t.Fatal(err)
				}
				ambiguous, err := st.QueryJobs(ctx, JobQuery{Repo: orgRepo, ID: 4})
				if err != nil || len(ambiguous) != 1 || ambiguous[0].MachineID != "" {
					t.Fatalf("legacy scope was treated as canonical: %+v / %v", ambiguous, err)
				}
				if err := st.PutSetting(ctx, SettingWatchedRepos, []string{orgRepo}); err != nil {
					t.Fatal(err)
				}
				job.ID = 5
				if err := st.SavePollJobs(ctx, orgRepo, run, []github.Job{job}, now); err != nil {
					t.Fatal(err)
				}
				if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
					t.Fatal(err)
				}
				ambiguous, err = st.QueryJobs(ctx, JobQuery{Repo: orgRepo, ID: 5})
				if err != nil || len(ambiguous) != 1 || ambiguous[0].MachineID != "" {
					t.Fatalf("unwatching a repo made a legacy hint canonical: %+v / %v", ambiguous, err)
				}
				exec("UPDATE runners SET identity_source='observe' WHERE machine_id='build-1'")
				if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
					t.Fatal(err)
				}
				canonical, err := st.QueryJobs(ctx, JobQuery{Repo: orgRepo, ID: 4})
				if err != nil || len(canonical) != 1 || canonical[0].MachineID != "build-1" {
					t.Fatalf("canonical observe scope was lost: %+v / %v", canonical, err)
				}
			}
			if tc.change == "" {
				st.Clock = func() time.Time { return now }
				serving, err := st.MachinesServing(ctx, []string{repo}, now.Add(-24*time.Hour))
				if err != nil || !serving["build-1"] || serving["build-2"] {
					t.Fatalf("project filter ignored the verified registration: %+v / %v", serving, err)
				}
			}

			// The same name and ID can exist in another repo. That job belongs
			// to its canonical machine, with no effect on our matching job.
			exec(`INSERT INTO jobs(id,run_id,repo,name,status,created_at,runner_id,machine_id)
				VALUES (3,11,'example-org/docs','Other build','completed',?,30,'build-2')`, started.Unix())
			if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
				t.Fatal(err)
			}
			verify(tc.want)
		})
	}
}

func TestWindowsServiceAttributionQueryPlan(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	for _, tc := range []struct {
		name, scope string
		arg         any
	}{
		{"run", windowsRunScope, int64(1)},
		{"repo", windowsRepoScope, "acme/web"},
		{"snapshot", windowsSnapshotScope, `[{"hint":"acme-web","name":"build-1-pr"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+windowsServiceRunners(tc.scope)+windowsServiceJobUpdate,
				windowsEvidenceArgs(now, tc.arg)...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plan []string
			for rows.Next() {
				var id, parent, aux int
				var detail string
				if err := rows.Scan(&id, &parent, &aux, &detail); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			report := strings.Join(plan, "\n")
			if !strings.Contains(report, "SEARCH j USING") ||
				!strings.Contains(report, "jobs_by_repo_runner (repo=? AND runner_id=? AND runner_name=? AND machine_id=?)") ||
				!strings.Contains(report, "SEARCH g USING INDEX sqlite_autoindex_gh_runners_1 (repo=? AND id=?)") ||
				!strings.Contains(report, "SEARCH other USING COVERING INDEX gh_runners_by_repo_name") {
				t.Fatalf("expected targeted job and runner lookups:\n%s", report)
			}
		})
	}
}
