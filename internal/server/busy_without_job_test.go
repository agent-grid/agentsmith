package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

// busyEnv is a queueEnv with one machine that reports one runner.
type busyEnv struct{ *queueEnv }

func busyTest(t *testing.T) busyEnv {
	t.Helper()
	e := busyEnv{queueTest(t, "acme/web")}
	e.exec(`INSERT INTO machines (id, display_name, os, token_hash, created_at) VALUES ('m_a', 'build-1', 'linux', 'x', 1)`)
	return e
}

func (e busyEnv) exec(q string, args ...any) {
	e.Helper()
	if _, err := e.s.Store.DB.Exec(q, args...); err != nil {
		e.Fatal(err)
	}
}

func (e busyEnv) at(s int) time.Time { return e.t0.Add(time.Duration(s) * time.Second) }

// beats has the agent report r every 10 s, from and to included, in seconds after t0.
func (e busyEnv) beats(from, to int, r api.RunnerState) {
	e.Helper()
	for s := from; s <= to; s += 10 {
		e.now = e.at(s)
		if _, err := e.s.Store.ApplyHeartbeat(e.Context(), "m_a", e.now, api.Heartbeat{SentAt: e.now, Host: api.Host{OS: "linux"},
			RunnersOK: true, Runners: []api.RunnerState{r}}); err != nil {
			e.Fatal(err)
		}
	}
}

// job stores a job of acme/web on runner build-1-a that began at t0; ended in
// seconds after t0, 0 while it is in progress.
func (e busyEnv) job(id, ended int, runner string) {
	e.Helper()
	status, completed := "in_progress", any(nil)
	if ended > 0 {
		status, completed = "completed", e.at(ended).Unix()
	}
	e.exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, started_at, completed_at, runner_name) VALUES (?1, ?1, 'acme/web', 'build', ?2, ?3, ?3, ?4, ?5)`,
		id, status, e.t0.Unix(), completed, runner)
}

// want checks busy_without_job, and that complete_as_of is there only at 0.
// No stop is held either way: the scaler does not go by this mark.
func (e busyEnv) want(when string, n int) {
	e.Helper()
	o := mcpOpenJobs(e.status(), e.now, e.now)
	if o.BusyWithoutJob != n || (o.CompleteAsOf == nil) != (n > 0) || e.holds() != "" {
		e.Errorf("%s: busy_without_job %d, complete_as_of %v, stops held: %q; want %d", when, o.BusyWithoutJob, o.CompleteAsOf, e.holds(), n)
	}
}

// The states of the table in #967, with the queue read at t0+120 s (T) and the
// last report 10 s later. Every state that is not counted stands next to one
// that differs from it in one thing and is.
func TestBusyWithoutJob(t *testing.T) {
	busy := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true}
	with := func(change func(*api.RunnerState)) api.RunnerState {
		r := busy
		change(&r)
		return r
	}
	type job struct {
		ended  int
		runner string
	}
	type state struct {
		name   string
		runner api.RunnerState
		from   int // its first report
		jobs   []job
		want   int
	}
	const mine = "build-1-a"
	for row, states := range map[string][]state{
		"idle or no listener": {
			{"idle", with(func(r *api.RunnerState) { r.Busy = false }), 10, nil, 0},
			{"no listener", with(func(r *api.RunnerState) { r.Listener = false }), 10, nil, 0},
			{"busy", busy, 10, nil, 1},
		},
		"a job in progress": {
			{"on it", busy, 10, []job{{0, mine}}, 0},
			{"on another runner", busy, 10, []job{{0, "build-1-b"}}, 1},
		},
		"no job": {{"none", busy, 10, nil, 1}},
		"back to back": {
			{"the second one unknown", busy, 10, []job{{30, mine}}, 1},
			{"the second one known", busy, 10, []job{{30, mine}, {0, mine}}, 0},
		},
		"the worker is ending": {
			{"ended 59 s before T", busy, 10, []job{{61, mine}}, 0},
			{"ended 60 s before T", busy, 10, []job{{60, mine}}, 1},
			{"ended after T", busy, 10, []job{{125, mine}}, 0},
		},
		"just started": {
			{"busy since 59 s before T", busy, 61, nil, 0},
			{"busy since 60 s before T", busy, 60, nil, 1},
			{"busy since after T", busy, 130, nil, 0},
		},
		"a repository that is not watched": {
			{"not watched", with(func(r *api.RunnerState) { r.Scope = "acme/other" }), 10, nil, 0},
			{"watched, in other letters", with(func(r *api.RunnerState) { r.Scope = "Acme/Web" }), 10, nil, 1},
		},
		"neither name nor id": { // not in the table: no job could ever explain it
			{"neither", with(func(r *api.RunnerState) { r.Name, r.Scope = "", "" }), 10, nil, 0},
			{"an id", with(func(r *api.RunnerState) { r.Name, r.Scope, r.GitHubRunnerID = "", "", 7 }), 10, nil, 1},
		},
	} {
		for _, st := range states {
			t.Run(row+"/"+st.name, func(t *testing.T) {
				e := busyTest(t)
				if st.from <= 120 {
					e.beats(st.from, 120, st.runner)
				}
				for i, j := range st.jobs {
					e.job(i+1, j.ended, j.runner)
				}
				e.read(2 * time.Minute)
				e.beats(130, 130, st.runner)
				e.want(st.name, st.want)
			})
		}
	}
}

// Each read moves T past the last report. While that report is current the
// runner still counts, or complete_as_of would be back after every read until the
// next heartbeat. Once the machine is offline its report says nothing.
func TestBusyWithoutJobGoesByTheCurrentReport(t *testing.T) {
	e := busyTest(t)
	e.beats(10, 110, api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true})
	e.read(2 * time.Minute)
	e.want("last report 10 s before T", 1)
	e.now = e.at(140)
	e.want("last report 30 s ago", 1)
	e.now = e.at(141)
	e.want("offline", 0)
}

// The job of an organization's runner can be of a repository that is not
// watched: a full sync that began over 60 s after it became busy ends the hold.
func TestBusyWithoutJobOfAnOrganization(t *testing.T) {
	for _, scope := range []string{"acme", "acme-web", ""} {
		for synced, want := range map[int]int{0: 1, 70: 1, 71: 0} { // busy since 10
			e := busyTest(t)
			r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: scope, Listener: true, Busy: true}
			e.beats(10, 70, r)
			if synced > 0 {
				e.now = e.at(synced)
				e.full()
			}
			e.beats(80, 120, r)
			e.read(2 * time.Minute)
			e.beats(130, 130, r)
			e.want("scope "+scope+", full sync at "+e.at(synced).Format(time.TimeOnly), want)
		}
	}
}

// After an upgrade, or with the clock set back, nobody knows since when the
// runner is busy: it counts anew from the next heartbeat.
func TestBusyWithoutJobSinceUnknown(t *testing.T) {
	for name, since := range map[string]any{"unknown": nil, "in the future": jobTestNow.Add(time.Hour).Unix()} {
		t.Run(name, func(t *testing.T) {
			e := busyTest(t)
			r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true}
			e.beats(10, 120, r)
			e.read(2 * time.Minute)
			e.beats(130, 130, r)
			e.want("known", 1)
			e.exec(`UPDATE runners SET busy_since = ?`, since)
			e.want("not known", 0)
			e.beats(140, 190, r)
			e.read(199 * time.Second)
			e.want("59 s after the next heartbeat", 0)
			e.beats(200, 200, r)
			e.read(200 * time.Second)
			e.want("60 s after it", 1)
		})
	}
}

// Every reply says it, and complete_as_of is back once a read has the job.
func TestCompleteAsOfIsBackOnceTheJobIsRead(t *testing.T) {
	e := busyTest(t)
	r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true}
	e.beats(10, 120, r)
	e.read(2 * time.Minute)
	e.beats(130, 130, r)
	e.want("GitHub does not list it", 1)
	if o := mcpOpenJobs(e.status(), e.now, e.at(100)); o.CompleteAsOf != nil || o.BusyWithoutJob != 1 {
		t.Errorf("a reply with jobs up to an earlier time: %+v", o)
	}
	for name, call := range map[string]func() (any, int, error){
		"list_jobs":     func() (any, int, error) { return e.s.toolListJobs(t.Context(), json.RawMessage(`{}`)) },
		"queue_times":   func() (any, int, error) { return e.s.toolQueueTimes(t.Context(), json.RawMessage(`{}`)) },
		"fleet_summary": func() (any, int, error) { return e.s.toolFleetSummary(t.Context(), json.RawMessage(`{}`)) },
		"attention":     func() (any, int, error) { out, err := e.s.attention(t.Context()); return out, 0, err },
	} {
		out, _, err := call()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, _ := json.Marshal(out)
		var got struct {
			OpenJobs map[string]any `json:"open_jobs"`
		}
		if err := json.Unmarshal(raw, &got); err != nil || got.OpenJobs["busy_without_job"] != 1.0 || got.OpenJobs["complete_as_of"] != nil {
			t.Errorf("%s: %v (%v)", name, got.OpenJobs, err)
		}
	}

	run := e.hub.add("acme/web", 7, e.at(5), "in_progress", selfHosted, "in_progress")
	e.hub.edit(func() {
		run.jobs = []github.Job{{ID: 70, Attempt: 1, Name: "build", Status: "in_progress", Created: e.at(5), Started: &run.run.Created, RunnerName: "build-1-a", Labels: selfHosted}}
	})
	e.beats(140, 180, r)
	e.read(3 * time.Minute)
	e.beats(190, 190, r)
	e.want("the job was read", 0)
	if at := e.complete(); at != 3*time.Minute {
		t.Errorf("complete_as_of %s, want the read's time", at)
	}
}
