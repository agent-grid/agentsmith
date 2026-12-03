package store

import (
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
			if tc.change == "canonical" {
				exec(`INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,first_seen_at,last_seen_at)
					VALUES ('build-2','b','windows-pr',?,30,?,?)`, repo, now.Unix(), now.Unix())
			}
			if tc.change == "prior" {
				exec(`INSERT INTO jobs(id,run_id,repo,name,status,created_at,runner_id,machine_id)
					VALUES (2,10,?,'Other build','completed',?,30,'build-2')`, repo, started.Unix())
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
				job := github.Job{ID: 1, Created: started, Started: &started, Completed: &completed,
					Status: "completed", Conclusion: "success", RunnerID: runnerID, RunnerName: "windows-pr"}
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
				if tc.change == "two reports" {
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
