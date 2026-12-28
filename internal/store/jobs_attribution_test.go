package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

func TestJobAttribution(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []struct {
		name string
		seen time.Time
	}{
		{"build-1", now}, {"build-2", now}, {"build-3", now.Add(-73 * time.Hour)}, {"build-4", now.Add(-73 * time.Hour)},
	} {
		exec("INSERT INTO machines(id,display_name,created_at,last_seen_at) VALUES (?,?,?,?)", m.name, m.name, m.seen.Unix(), m.seen.Unix())
	}
	runner := func(machine, root, name, scope string, id any) {
		exec(`INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,first_seen_at,last_seen_at) VALUES (?,?,?,?,?,?,?)`,
			machine, root, name, scope, id, now.Unix(), now.Unix())
	}
	runner("build-1", "1", "exact", "ACME", 21)
	runner("build-2", "2", "exact", "acme/api", 21)
	runner("build-1", "3", "unique", "acme/web", nil)
	runner("build-1", "4", "unique", "acme/web", nil)
	runner("build-1", "5", "ambiguous", "acme", nil)
	runner("build-2", "6", "ambiguous", "acme/web", nil)
	runner("build-3", "7", "stale", "acme/web", nil)
	runner("build-4", "8", "wrong-scope", "acme/api", 22)
	runner("build-1", "9", "conflict", "acme/web", 33)
	runner("build-2", "a", "conflict", "acme", 33)
	runner("build-1", "b", "exact-stale", "acme/web", 44)
	runner("build-4", "c", "exact-stale", "acme/web", 45)
	cases := []struct {
		name, group, machine, ranOn string
		runnerID                    int64
	}{
		{"exact", "GitHub Actions", "build-1", "fleet", 21},
		{"unique", "", "build-1", "fleet", 61},
		{"ambiguous", "", "", "other", 0},
		{"stale", "", "", "other", 0},
		{"wrong-scope", "", "", "other", 22},
		{"conflict", "", "", "other", 33},
		{"exact-stale", "", "build-4", "fleet", 45},
		{"hosted", "GitHub Actions", "", "hosted", 53},
		{"external", "", "", "other", 54},
		{"", "", "", "", 0},
		{"new", "", "", "other", 0},
	}
	run := github.Run{ID: 555, Attempt: 1, Created: now, Updated: now, Status: "completed"}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	var jobs []github.Job
	for i, tc := range cases {
		var id *int64
		if tc.runnerID != 0 {
			id = &tc.runnerID
		}
		jobs = append(jobs, github.Job{ID: int64(i + 1), RunnerName: tc.name, RunnerGroup: tc.group, RunnerID: id, Created: now})
	}
	if err := st.SavePollJobs(ctx, "acme/web", run, jobs, now); err != nil {
		t.Fatal(err)
	}
	verify := func(i int, machine, ranOn string) {
		t.Helper()
		var actualMachine sql.NullString
		var actualRanOn string
		if err := st.DB.QueryRowContext(ctx, "SELECT machine_id,ran_on FROM jobs WHERE id=?", i+1).Scan(&actualMachine, &actualRanOn); err != nil {
			t.Fatal(err)
		}
		if actualMachine.String != machine || actualMachine.Valid != (machine != "") || actualRanOn != ranOn {
			t.Errorf("%q attributed to %v / %q, want %q / %q", cases[i].name, actualMachine, actualRanOn, machine, ranOn)
		}
	}
	for i, tc := range cases {
		verify(i, tc.machine, tc.ranOn)
	}
	runner("build-2", "d", "new", "acme/web", nil)
	if err := st.RetryAttribution(ctx, "build-2", now); err != nil {
		t.Fatal(err)
	}
	verify(len(cases)-1, "build-2", "fleet")
	// A runner reported late also gets a job that was created long ago and let go
	// in the last 72 h (#781), and no other old one.
	if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET machine_id=NULL,ran_on='other',created_at=created_at-10*86400 WHERE id=?`, len(cases)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		released       any
		machine, ranOn string
	}{{nil, "", "other"}, {now.Add(-73 * time.Hour).Unix(), "", "other"}, {now.Add(-71 * time.Hour).Unix(), "build-2", "fleet"}} {
		if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET released_at=? WHERE id=?`, want.released, len(cases)); err != nil {
			t.Fatal(err)
		}
		if err := st.RetryAttribution(ctx, "build-2", now); err != nil {
			t.Fatal(err)
		}
		verify(len(cases)-1, want.machine, want.ranOn)
	}
}

func TestHeartbeatAttributionLeavesUnchangedHostedJobsAlone(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO machines(id,display_name,created_at,last_seen_at) VALUES ('build-1','Build',?,?)", now.Unix(), now.Unix())
	// Include a matching name with an incompatible scope, to cover both the
	// narrowed target set and the final no-op check.
	exec(`INSERT INTO runners(machine_id,root_hash,name,scope,first_seen_at,last_seen_at)
		VALUES ('build-1','a','hosted-1','acme/api',?,?)`, now.Unix(), now.Unix())
	exec(`WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id<4000)
		INSERT INTO jobs(id,run_id,repo,name,status,created_at,runner_name,runner_group_name,ran_on)
		SELECT id,1,'acme/web','test','completed',?,'hosted-1','GitHub Actions','hosted' FROM seq`, now.Unix())
	exec(`CREATE TRIGGER fail_job_update BEFORE UPDATE ON jobs BEGIN SELECT RAISE(ABORT,'unexpected job update'); END`)
	if err := st.RetryAttribution(ctx, "build-1", now); err != nil {
		t.Fatal(err)
	}
}

// Capability names repeat across repos (#191): linux-x64-1 is registered to
// acme/web on build-1 and to acme/api on build-2. A job is attributed by
// name only to the machine whose runner is in the job's repo (#194's rule),
// never to the same-named runner of another repo; a repo with neither stays
// unattributed.
func TestAttributionSameNameTwoRepos(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"build-1", "build-2"} {
		exec("INSERT INTO machines(id,display_name,created_at,last_seen_at) VALUES (?,?,?,?)", m, m, now.Unix(), now.Unix())
	}
	for _, r := range [][3]string{{"build-1", "1", "acme/web"}, {"build-2", "2", "acme/api"}} {
		exec(`INSERT INTO runners(machine_id,root_hash,name,scope,managed,first_seen_at,last_seen_at) VALUES (?,?,'linux-x64-1',?,1,?,?)`,
			r[0], r[1], r[2], now.Unix(), now.Unix())
	}
	want := map[string]string{"acme/web": "build-1", "acme/api": "build-2", "acme/docs": ""}
	i := int64(0)
	for repo := range want {
		i++
		run := github.Run{ID: 700 + i, Attempt: 1, Created: now, Updated: now, Status: "completed"}
		if err := st.UpsertPollRun(ctx, repo, run); err != nil {
			t.Fatal(err)
		}
		if err := st.SavePollJobs(ctx, repo, run, []github.Job{{ID: 800 + i, RunnerName: "linux-x64-1", Created: now}}, now); err != nil {
			t.Fatal(err)
		}
	}
	for repo, machine := range want {
		var got sql.NullString
		if err := st.DB.QueryRowContext(ctx, "SELECT machine_id FROM jobs WHERE repo=?", repo).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got.String != machine {
			t.Errorf("%s: attributed to %q, want %q", repo, got.String, machine)
		}
	}
}

// An observed organization runner has an owner-only scope; the job's GitHub
// runner id still attributes the job to its machine. Without a scope the same
// id is never attributed (#272, SPEC.md §3.2).
func TestAttributionObservedOwnerScope(t *testing.T) {
	for _, tc := range []struct{ scope, machine, ranOn string }{
		{"acme", "build-1", "fleet"},
		{"", "", "other"},
	} {
		t.Run("scope="+tc.scope, func(t *testing.T) { testObservedScopeAttribution(t, tc.scope, tc.machine, tc.ranOn) })
	}
}

func testObservedScopeAttribution(t *testing.T, scope, wantMachine, wantRanOn string) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	if _, err := st.DB.ExecContext(ctx, "INSERT INTO machines(id,display_name,created_at,last_seen_at) VALUES ('build-1','build-1',?,?)", now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,managed,github_runner_id,first_seen_at,last_seen_at)
		VALUES ('build-1','1','org-runner',?,0,77,?,?)`, scope, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	run := github.Run{ID: 900, Attempt: 1, Created: now, Updated: now, Status: "completed"}
	if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
		t.Fatal(err)
	}
	id := int64(77)
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{{ID: 901, RunnerName: "renamed-on-github", RunnerID: &id, Created: now}}, now); err != nil {
		t.Fatal(err)
	}
	var machine sql.NullString
	var ranOn string
	if err := st.DB.QueryRowContext(ctx, "SELECT machine_id,ran_on FROM jobs WHERE id=901").Scan(&machine, &ranOn); err != nil {
		t.Fatal(err)
	}
	if machine.String != wantMachine || machine.Valid != (wantMachine != "") || ranOn != wantRanOn {
		t.Fatalf("scope %q: attributed to %v / %q, want %q / %q", scope, machine, ranOn, wantMachine, wantRanOn)
	}
}
