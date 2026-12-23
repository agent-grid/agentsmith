package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// A job cancelled while it waited counts when it could have counted once
// started (SPEC.md §6 "Which waits count"): a third party's label keeps it out
// only without self-hosted and without a fleet runner that carries it.
func TestCancelledWaitLabels(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := st.now().UTC().Truncate(time.Second)
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,os,created_at,last_seen_at) VALUES ('build-1','build-1','linux',?,?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,listener,labels_json,first_seen_at,last_seen_at)
		VALUES ('build-1','1','runner-1','acme/web',100,1,'["linux","depot-big","ubuntu-latest"]',?,?),
		('build-1','2','runner-2','acme',101,1,'["depot-org"]',?,?)`, now.Unix(), now.Unix(), now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	created, runner := now.Add(-time.Hour), int64(100)
	at := func(s int) *time.Time { v := created.Add(time.Duration(s) * time.Second); return &v }
	for i, c := range []struct {
		name, repo, group string
		labels            []string
		started, want     bool
	}{
		{name: "a third party's label on a fleet runner, started", labels: []string{"depot-big"}, started: true, want: true},
		{name: "the same, cancelled", labels: []string{"Depot-big"}, want: true},
		{name: "with another label of that runner", labels: []string{"depot-big", "linux"}, want: true},
		{name: "with a label it lacks", labels: []string{"depot-big", "arm64"}},
		{name: "in a repo it does not serve", repo: "other/api", labels: []string{"depot-big"}},
		{name: "a third party's label no runner has", labels: []string{"blacksmith-4vcpu"}},
		{name: "and self-hosted", labels: []string{"self-hosted", "blacksmith-4vcpu"}, want: true},
		{name: "a GitHub image, though a runner carries it", labels: []string{"ubuntu-latest"}},
		{name: "only on an organisation's runner", labels: []string{"depot-org"}}, // not looked at (SPEC.md §6)
		{name: "a third party's group, no labels", group: "Depot Runners"},
		{name: "no group, no labels", want: true},
		{name: "GitHub's group, no labels", group: "GitHub Actions"},
		{name: "GitHub's group, a label of its own", group: "GitHub Actions", labels: []string{"linux"}},
		{name: "another group, no labels", group: "external", want: true},
	} {
		repo, id := c.repo, int64(i+1)
		if repo == "" {
			repo = "acme/web"
		}
		run := github.Run{ID: 100 + id, Name: "CI", Event: "push", Created: created, Updated: *at(600), Status: "completed", Attempt: 1}
		if err := st.UpsertPollRun(ctx, repo, run); err != nil {
			t.Fatal(err)
		}
		job := github.Job{ID: id, Attempt: 1, Name: "test", Status: "completed", Conclusion: "cancelled", Created: created, Started: at(0), Completed: at(600), RunnerGroup: c.group, Labels: c.labels}
		if c.started {
			job.Started, job.RunnerID, job.RunnerName = at(60), &runner, "runner-1"
		}
		if err := st.SavePollJobs(ctx, repo, run, []github.Job{job}, now); err != nil {
			t.Fatal(err)
		}
		jobs, err := st.QueryJobs(ctx, JobQuery{ID: id})
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%s: %+v %v", c.name, jobs, err)
		}
		q := JobQuery{Repo: repo}
		waits, err := st.Waits(ctx, jobs, created, now, q)
		if err != nil {
			t.Fatal(err)
		}
		if (len(waits) == 1) != c.want {
			t.Errorf("%s: %d waits, want it in: %v", c.name, len(waits), c.want)
		}
	}
}
