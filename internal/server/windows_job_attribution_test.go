package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestWindowsServiceHeartbeatAttributesRetainedJob(t *testing.T) {
	e := newTestEnv(t)
	ctx := t.Context()
	now := e.now()
	const repo = "acme/web"
	if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{repo}); err != nil {
		t.Fatal(err)
	}
	start := now.Add(-2 * time.Hour)
	complete := start.Add(363 * time.Second)
	runnerID := int64(30)
	run := github.Run{ID: 10, Created: start, Updated: now, Status: "completed", Attempt: 1}
	if err := e.st.UpsertPollRun(ctx, repo, run); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SavePollJobs(ctx, repo, run, []github.Job{{
		ID: 100, Name: "Windows build", Created: start, Started: &start, Completed: &complete, RunnerID: &runnerID,
		RunnerName: "build-1-pr", Status: "completed", Conclusion: "success",
	}}, now); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SaveGitHubRunners(ctx, repo, []github.Runner{{
		ID: runnerID, Name: "build-1-pr", OS: "unknown", Status: "online", Busy: false,
		Labels: []struct {
			Name string `json:"name"`
		}{{Name: "Windows"}},
	}}, now); err != nil {
		t.Fatal(err)
	}

	er := e.mustEnroll()
	host := testHost("build-1")
	host.OS = "windows"
	runner := api.RunnerState{
		RootHash: "0123456789ab", Name: "build-1-pr", Listener: true, Busy: true,
		IdentitySource: "observe",
	}
	hb := api.Heartbeat{SentAt: now, Host: host, RunnersOK: true, Runners: []api.RunnerState{runner}}
	if code, body := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("observe heartbeat: %d %s", code, body)
	}
	getJobMachine := func(want string) {
		t.Helper()
		got, err := e.st.QueryJobs(ctx, store.JobQuery{ID: 100})
		if err != nil || len(got) != 1 {
			t.Fatalf("job lookup: %+v, %v", got, err)
		}
		if got[0].MachineID != want || got[0].DurationS == nil || *got[0].DurationS != 363 {
			t.Fatalf("job attribution or duration: %+v, want machine %q", got[0], want)
		}
	}
	getJobMachine("")

	e.advance(time.Second)
	hb.SentAt = e.now()
	hb.Runners[0].IdentitySource = "service"
	hb.Runners[0].ServiceScopeHint = "acme-web"
	if code, body := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("service heartbeat: %d %s", code, body)
	}
	getJobMachine(er.MachineID)
	detail := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+er.MachineID, nil))
	if len(detail.RunnerList) != 1 {
		t.Fatalf("runner list: %+v", detail.RunnerList)
	}
	actual := detail.RunnerList[0]
	if actual.Scope != "" || actual.GitHubRunnerID != 0 || actual.RootHash != runner.RootHash || !actual.Busy ||
		actual.IdentitySource != "service" || actual.ServiceScopeHint != "acme-web" || actual.GitHubStatus != "online" ||
		len(actual.GitHubLabels) != 1 || actual.GitHubLabels[0] != "Windows" {
		t.Fatalf("runner provenance and independent inventory: %+v", actual)
	}
}
