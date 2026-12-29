package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// A job GitHub still shows in progress is probably finished once its runner's
// agent reported the runner idle after the job started (SPEC.md §3.1
// "Probably finished"). Seconds are from the start of the job.
func TestProbablyFinished(t *testing.T) {
	type step struct {
		at   int
		do   string // idle, busy, offline (no listener), failed (scan failed), gone; read, confirm, done (GitHub); "" only looks
		want int    // probably_finished_at, 0 for no mark
	}
	const none = 0
	// What an agent sends for a Windows runner whose service it may not query
	// (internal/runner, TestWindowsDeniedServiceOnTheWire): the service by
	// name, its host, and the real listener and worker without name or id.
	unknown := []string{api.ExposedUnknown}
	service := api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", IdentitySource: api.RunnerIdentityService, ServiceScopeHint: "acme-web", Exposed: unknown, Listener: true}
	host := api.RunnerState{RootHash: "aaaaaaaaaaa2", Exposed: unknown, Listener: true}
	seenService := service
	seenService.Exposed = nil
	windows := func(service api.RunnerState, exposed []string) func(bool) []api.RunnerState {
		return func(busy bool) []api.RunnerState {
			return []api.RunnerState{service, host, {RootHash: "aaaaaaaaaaa3", Exposed: exposed, Listener: true, Busy: busy}}
		}
	}
	running := []step{{at: 5, do: "busy"}, {at: 40, do: "busy"}, {at: 50, do: "busy"}, {at: 60, do: "read"}, {at: 70, do: "busy"}, {at: 110, do: "busy"},
		{at: 120, do: "read"}, {at: 130, do: "busy"}, {at: 3600, do: "busy"}, {at: 3610, do: "idle"}, {at: 3620, do: "done"}, {at: 3630, do: "idle"}}
	for _, tc := range []struct {
		name  string
		job   github.Job                        // over the defaults
		noID  bool                              // the agent could not read the runner's id
		twin  bool                              // a second runner with the same id
		win   func(busy bool) []api.RunnerState // a Windows machine's whole snapshot
		steps []step
	}{
		{name: "runner idle, no sync needed", steps: []step{{at: 5, do: "busy"}, {at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 80, do: "idle", want: 70}, {at: 90, do: "idle", want: 70}}},
		{name: "busy proves nothing", steps: []step{{at: 5, do: "busy"}, {at: 3600, do: "busy"}}},
		{name: "a second job on the runner keeps the first one's mark", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 80, do: "busy", want: 70}, {at: 90, do: "busy", want: 70}}},
		{name: "idle report from before the start, received after it", steps: []step{{at: -10, do: "idle"}, {at: 3, do: "idle"}, {at: 30, do: "idle"}, {at: 40, do: "busy"}}},
		{name: "a job too short to be seen busy", steps: []step{{at: -5, do: "idle"}, {at: 5, do: "idle"}, {at: 15, do: "idle"}, {at: 25, do: "idle"}, {at: 35, do: "idle", want: 30}}},
		{name: "a runner that restarts", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "offline"}, {at: 80, do: "gone"}, {at: 90, do: "busy"}}},
		{name: "a failed scan", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "failed"}}},
		{name: "the agent went silent", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 100, want: 70}, {at: 101}, {at: 200, do: "failed"}, {at: 210, do: "idle", want: 210}}},
		{name: "sync confirms", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 75, do: "done"}, {at: 80, do: "idle"}}},
		{name: "sync contradicts, runner busy", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 75, do: "read"}, {at: 80, do: "busy"}}},
		{name: "sync contradicts, runner still idle", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 75, do: "read"}, {at: 80, do: "idle", want: 70}}},
		{name: "an unchanged run is not GitHub's word on the job", steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 75, do: "confirm", want: 70}, {at: 80, do: "busy", want: 70}}},
		{name: "matched by name without an id", noID: true, steps: []step{{at: 70, do: "idle", want: 70}}},
		{name: "another runner of that machine", job: github.Job{RunnerID: id64(8), RunnerName: "build-1-b"}, steps: []step{{at: 70, do: "idle"}}},
		{name: "the same name registered anew", job: github.Job{RunnerID: id64(8)}, steps: []step{{at: 70, do: "idle"}}},
		{name: "two runners could be it and one is busy", twin: true, steps: []step{{at: 70, do: "idle"}}},
		{name: "Windows service denied", win: windows(service, nil), steps: running},
		{name: "Windows service and image path denied", win: windows(service, unknown), steps: running},
		{name: "Windows service denied, no other runner busy", win: func(bool) []api.RunnerState { return []api.RunnerState{service, host} }, steps: running},
		{name: "a busy runner that could be any, idle again after it", win: windows(seenService, nil),
			steps: []step{{at: -5, do: "idle"}, {at: 5, do: "busy"}, {at: 40, do: "busy"}, {at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}, {at: 80, do: "idle", want: 70}, {at: 90, do: "busy", want: 70}}},
		{name: "Windows service seen, its files exposed", win: func(busy bool) []api.RunnerState {
			r := seenService
			r.Busy, r.Exposed = busy, []string{api.ExposedWrite}
			return []api.RunnerState{r}
		}, steps: []step{{at: 60, do: "busy"}, {at: 70, do: "idle", want: 70}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, err := Open(Memory)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			start := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
			now := start.Add(-10 * time.Second)
			st.Clock = func() time.Time { return now }
			if _, err := st.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,token_hash,created_at) VALUES ('m_1','build-1','h',0)`); err != nil {
				t.Fatal(err)
			}
			beat := func(do string) {
				t.Helper()
				r := api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", GitHubRunnerID: 7, Listener: do != "offline", Busy: do == "busy"}
				if tc.noID {
					r.GitHubRunnerID = 0
				}
				rs := []api.RunnerState{r}
				if tc.twin {
					rs = append(rs, api.RunnerState{RootHash: "aaaaaaaaaaa2", Name: "build-1-c", GitHubRunnerID: 7, Listener: true, Busy: true})
				}
				if do == "gone" {
					rs = nil
				}
				var machine api.Host
				if tc.win != nil {
					machine.OS, rs = "windows", tc.win(do == "busy")
				}
				// The agent's clock is an hour off: it is not used.
				if _, err := st.ApplyHeartbeat(ctx, "m_1", now, api.Heartbeat{SentAt: now.Add(-time.Hour), Host: machine, RunnersOK: do != "failed", Runners: rs}); err != nil {
					t.Fatal(err)
				}
			}
			run := github.Run{ID: 1, Name: "CI", Event: "push", Created: start, Updated: start, Status: "in_progress", Attempt: 1}
			read := func(status string) {
				t.Helper()
				job := github.Job{ID: 11, Name: "test", Created: start.Add(-time.Minute), Started: &start, Status: status, RunnerID: id64(7), RunnerName: "build-1-a", RunnerGroup: "Default"}
				if tc.job.RunnerID != nil {
					job.RunnerID = tc.job.RunnerID
				}
				if tc.job.RunnerName != "" {
					job.RunnerName = tc.job.RunnerName
				}
				if status == "completed" {
					end := now
					job.Completed, job.Conclusion = &end, "success"
				}
				if err := st.UpsertPollRun(ctx, "acme/web", run); err != nil {
					t.Fatal(err)
				}
				if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{job}, now); err != nil {
					t.Fatal(err)
				}
			}
			beat("busy") // known before the job
			now = start
			read("in_progress")
			if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET machine_id='m_1',ran_on='fleet'`); err != nil {
				t.Fatal(err)
			}
			if err := st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &start}); err != nil {
				t.Fatal(err)
			}
			for _, s := range tc.steps {
				now = start.Add(time.Duration(s.at) * time.Second)
				switch s.do {
				case "":
				case "read":
					read("in_progress")
				case "done":
					read("completed")
				case "confirm":
					if ok, err := st.ConfirmUnchangedRunJobs(ctx, "acme/web", run, start, now); err != nil || !ok {
						t.Fatalf("confirm: %v %v", ok, err)
					}
				default:
					beat(s.do)
				}
				jobs, err := st.QueryJobs(ctx, JobQuery{})
				if err != nil || len(jobs) != 1 {
					t.Fatalf("jobs: %d %v", len(jobs), err)
				}
				got := none
				if at := jobs[0].ProbablyFinishedAt; at != nil {
					got = int(at.Sub(start) / time.Second)
				}
				if got != s.want {
					t.Errorf("at %d s (%s): probably finished at %d, want %d", s.at, s.do, got, s.want)
				}
				live, err := st.OpenJobTotals(ctx, start.Add(-time.Hour), now.Add(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				want := api.OpenTotals{Total: 1, Running: 1, RunningFleet: 1}
				if s.want != none {
					want = api.OpenTotals{Total: 1, ProbablyFinished: 1}
				} else if jobs[0].Status == "completed" {
					want = api.OpenTotals{}
				}
				// Whether its machine is online is not this test's matter.
				if live.RunningServing > live.RunningFleet {
					t.Errorf("at %d s (%s): %d of %d on serving machines", s.at, s.do, live.RunningServing, live.RunningFleet)
				}
				live.RunningServing = 0
				if live != want {
					t.Errorf("at %d s (%s): live %+v, want %+v", s.at, s.do, live, want)
				}
			}
		})
	}
}

// Linux runners found through their systemd unit have a name and an owner but
// no GitHub id. Their jobs are attributed by name alone and marked one by one;
// a job that never got a runner is never marked.
func TestProbablyFinishedByNameAlone(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	now := start.Add(-10 * time.Second)
	st.Clock = func() time.Time { return now }
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO machines(id,display_name,token_hash,created_at) VALUES ('m_1','build-1','h',0)`); err != nil {
		t.Fatal(err)
	}
	beat := func(at int, busyA, busyB bool) {
		t.Helper()
		now = start.Add(time.Duration(at) * time.Second)
		if _, err := st.ApplyHeartbeat(ctx, "m_1", now, api.Heartbeat{SentAt: now, Host: api.Host{OS: "linux"}, RunnersOK: true, Runners: []api.RunnerState{
			{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme", Listener: true, Busy: busyA},
			{RootHash: "aaaaaaaaaaa2", Name: "build-1-b", Scope: "acme", Listener: true, Busy: busyB},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	beat(-10, false, false)
	now = start
	run := github.Run{ID: 1, Name: "CI", Event: "push", Branch: "main", Created: start.Add(-time.Minute), Updated: start, Status: "in_progress", Attempt: 1}
	newer := run
	newer.ID, newer.Created = 2, start
	for _, r := range []github.Run{run, newer} {
		if err := st.UpsertPollRun(ctx, "acme/web", r); err != nil {
			t.Fatal(err)
		}
	}
	job := func(id, runner int64, name string) github.Job {
		return github.Job{ID: id, Name: "test", Created: run.Created, Started: &start, Status: "in_progress", RunnerID: &runner, RunnerName: name, RunnerGroup: "Default"}
	}
	never := github.Job{ID: 13, Name: "test", Created: run.Created, Started: &run.Created, Completed: &start, Status: "completed", Conclusion: "cancelled"}
	if err := st.SavePollJobs(ctx, "acme/web", run, []github.Job{job(11, 7, "build-1-a"), job(12, 8, "build-1-b"), never}, now); err != nil {
		t.Fatal(err)
	}
	// Even a row that wrongly names a machine.
	if _, err := st.DB.ExecContext(ctx, `UPDATE jobs SET machine_id='m_1',ran_on='fleet' WHERE id=13`); err != nil {
		t.Fatal(err)
	}
	if err := st.PutState(ctx, "github_status", api.GitHubStatus{Configured: true, LastSuccessAt: &start}); err != nil {
		t.Fatal(err)
	}
	check := func(when string, want map[int64]int) {
		t.Helper()
		jobs, err := st.QueryJobs(ctx, JobQuery{})
		if err != nil || len(jobs) != 3 {
			t.Fatalf("%s: %d jobs, %v", when, len(jobs), err)
		}
		for _, j := range jobs {
			if j.MachineID != "m_1" || j.RanOn != api.RanOnFleet {
				t.Errorf("%s: job %d is on %q (%q), want the machine", when, j.ID, j.MachineID, j.RanOn)
			}
			got := 0
			if j.ProbablyFinishedAt != nil {
				got = int(j.ProbablyFinishedAt.Sub(start) / time.Second)
			}
			if got != want[j.ID] {
				t.Errorf("%s: job %d probably finished at %d, want %d", when, j.ID, got, want[j.ID])
			}
			if waited := j.ID == 13; j.NeverStarted() != waited || j.Superseded != waited {
				t.Errorf("%s: job %d never started %v, superseded %v", when, j.ID, j.NeverStarted(), j.Superseded)
			}
		}
	}
	beat(60, true, true)
	check("both busy", nil)
	beat(70, false, true)
	check("one idle", map[int64]int{11: 70})
	beat(80, true, false)
	check("the other idle", map[int64]int{11: 70, 12: 80})
}

func id64(n int64) *int64 { return &n }
