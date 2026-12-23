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
	e.freeze()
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
		IdentitySource: "observe", Labels: []string{"local-ci"},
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

	checkCounts := func(path string, want api.RunnerLabelCounts) {
		t.Helper()
		got := decode[api.RunnerLabels](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels="+path, nil))
		if got.Matching != want {
			t.Fatalf("%s: matches %+v, want %+v", path, got.Matching, want)
		}
	}
	checkCounts("windows", api.RunnerLabelCounts{LabelsUnknown: 1}) // registered nobody knows where
	checkCounts("local-ci", api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1})
	checkCounts("local-ci&repos=acme/web", api.RunnerLabelCounts{})

	e.advance(500 * time.Millisecond)
	hb.SentAt = e.now()
	hb.Runners[0].IdentitySource = "service"
	hb.Runners[0].ServiceScopeHint = "acme-web"
	hb.Runners[0].Labels = []string{"local-ci"}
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

	checkCounts("windows", api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1})
	checkCounts("WiNdOwS&repos=acme/web", api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1})
	checkCounts("local-ci", api.RunnerLabelCounts{})

	e.advance(100 * time.Millisecond)
	// An older scan in this same second cannot replace the service evidence
	// or labels, even though its heartbeat was received later.
	stale := hb
	stale.SentAt = hb.SentAt.Add(-100 * time.Millisecond)
	stale.Runners = []api.RunnerState{runner}
	stale.Runners[0].Labels = []string{"old-ci"}
	if code, body := e.heartbeat(er.AgentToken, stale); code != http.StatusOK {
		t.Fatalf("stale heartbeat: %d %s", code, body)
	}
	getJobMachine(er.MachineID)
	checkCounts("windows&repos=acme/web", api.RunnerLabelCounts{Total: 1, Unknown: 1})
	checkCounts("old-ci", api.RunnerLabelCounts{})
	stored, err := e.st.ListRunners(ctx, er.MachineID)
	if err != nil || len(stored) != 1 || stored[0].IdentitySource != "service" || stored[0].ServiceScopeHint != "acme-web" {
		t.Fatalf("stored service evidence: %+v, %v", stored, err)
	}

	e.advance(100 * time.Millisecond)
	hb.SentAt = e.now()
	if code, body := e.heartbeat(er.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("fresh heartbeat: %d %s", code, body)
	}
	getJobMachine(er.MachineID)

	checkCounts("windows&repos=acme/web", api.RunnerLabelCounts{Total: 1, Online: 1, Busy: 1})

	other := e.mustEnroll()
	hb.Host.Hostname = "build-2"
	if code, body := e.heartbeat(other.AgentToken, hb); code != http.StatusOK {
		t.Fatalf("competing heartbeat: %d %s", code, body)
	}
	getJobMachine(er.MachineID)
	checkCounts("windows", api.RunnerLabelCounts{LabelsUnknown: 2})
	checkCounts("local-ci", api.RunnerLabelCounts{Total: 2, Online: 2, Busy: 2})
	checkCounts("local-ci&repos=acme/web", api.RunnerLabelCounts{})
}

func TestWindowsServiceSnapshotRetries(t *testing.T) {
	for _, mode := range []string{"stale snapshot becomes fresh", "competing snapshot is deleted", "canonical competitor is deleted", "canonical competitor is replaced", "failed transaction is retried"} {
		t.Run(mode, func(t *testing.T) {
			e := newTestEnv(t)
			ctx := t.Context()
			const repo = "acme/web"
			if err := e.st.PutSetting(ctx, store.SettingWatchedRepos, []string{repo}); err != nil {
				t.Fatal(err)
			}
			machine := e.mustEnroll()
			host := testHost("build-1")
			host.OS = "windows"
			runner := api.RunnerState{RootHash: "0123456789ab", Name: "build-1-pr", Listener: true,
				IdentitySource: "service", ServiceScopeHint: "acme-web"}
			send := func(token string, host api.Host, status int, runners ...api.RunnerState) {
				t.Helper()
				hb := api.Heartbeat{SentAt: e.now(), Host: host, RunnersOK: true, Runners: runners}
				if code, body := e.heartbeat(token, hb); code != status {
					t.Fatalf("heartbeat: %d %s, want %d", code, body, status)
				}
			}
			send(machine.AgentToken, host, http.StatusOK, runner)
			var other api.EnrollResponse
			otherHost := testHost("build-2")
			switch mode {
			case "competing snapshot is deleted":
				other = e.mustEnroll()
				otherHost.OS = "windows"
				send(other.AgentToken, otherHost, http.StatusOK, runner)
			case "canonical competitor is deleted", "canonical competitor is replaced":
				other = e.mustEnroll()
				otherHost.OS = "linux"
				send(other.AgentToken, otherHost, http.StatusOK, api.RunnerState{
					RootHash: runner.RootHash, Scope: "acme", Name: runner.Name, GitHubRunnerID: 31,
				})
			default:
				e.advance(6 * time.Minute)
			}
			now := e.now()
			start := now.Add(-4 * 24 * time.Hour)
			end := start.Add(363 * time.Second)
			id := int64(30)
			run := github.Run{ID: 10, Created: start, Updated: now, Status: "completed"}
			if err := e.st.UpsertPollRun(ctx, repo, run); err != nil {
				t.Fatal(err)
			}
			if err := e.st.SavePollJobs(ctx, repo, run, []github.Job{{
				ID: 100, Name: "Windows build", Created: start, Started: &start, Completed: &end,
				Status: "completed", Conclusion: "success", RunnerID: &id, RunnerName: runner.Name,
			}}, now); err != nil {
				t.Fatal(err)
			}
			if err := e.st.SaveGitHubRunners(ctx, repo, []github.Runner{{ID: id, Name: runner.Name, OS: "Windows"}}, now); err != nil {
				t.Fatal(err)
			}
			verify := func(want string) {
				t.Helper()
				got, err := e.st.QueryJobs(ctx, store.JobQuery{ID: 100})
				if err != nil || len(got) != 1 || got[0].MachineID != want {
					t.Fatalf("want machine %q: %+v / %v", want, got, err)
				}
			}
			verify("")
			e.advance(time.Second)
			switch mode {
			case "competing snapshot is deleted", "canonical competitor is deleted":
				send(other.AgentToken, otherHost, http.StatusOK)
			case "canonical competitor is replaced":
				send(other.AgentToken, otherHost, http.StatusOK, api.RunnerState{
					RootHash: runner.RootHash, Scope: "acme", Name: "replacement", GitHubRunnerID: 31,
				})
			case "failed transaction is retried":
				if _, err := e.st.DB.ExecContext(ctx, `CREATE TRIGGER reject_attribution BEFORE UPDATE OF machine_id ON jobs
					WHEN NEW.machine_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'test attribution failure'); END`); err != nil {
					t.Fatal(err)
				}
				send(machine.AgentToken, host, http.StatusInternalServerError, runner)
				verify("")
				list, err := e.st.ListRunners(ctx, machine.MachineID)
				if err != nil || len(list) != 1 || !list[0].LastSeenAt.Before(now) {
					t.Fatalf("failed attribution refreshed the stored snapshot: %+v / %v", list, err)
				}
				if _, err := e.st.DB.ExecContext(ctx, "DROP TRIGGER reject_attribution"); err != nil {
					t.Fatal(err)
				}
				send(machine.AgentToken, host, http.StatusOK, runner)
			default:
				send(machine.AgentToken, host, http.StatusOK, runner)
			}
			verify(machine.MachineID)
		})
	}
}
