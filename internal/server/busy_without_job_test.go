package server

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// busyEnv is a queueEnv with one machine that reports one runner.
type busyEnv struct{ *queueEnv }

func busyTest(t *testing.T, more ...string) busyEnv {
	t.Helper()
	e := busyEnv{queueTest(t, append(more, "acme/web")...)}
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

// job stores a job of acme/web on runner that began at t0 and was read now; ended
// in seconds after t0, 0 while it is in progress.
func (e busyEnv) job(id, ended int, runner string) {
	e.Helper()
	status, completed := "in_progress", any(nil)
	if ended > 0 {
		status, completed = "completed", e.at(ended).Unix()
	}
	e.exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, started_at, completed_at, runner_name, synced_at) VALUES (?1, ?1, 'acme/web', 'build', ?2, ?3, ?3, ?4, ?5, ?6)`,
		id, status, e.t0.Unix(), completed, runner, e.now.Unix())
}

// open is the open_jobs of a reply with the jobs created up to until.
func (e busyEnv) open(until time.Time) mcp.OpenJobs {
	e.Helper()
	o := mcpOpenJobs(e.status(), e.now, until)
	if err := e.s.addBusyWithoutJob(e.Context(), &o); err != nil {
		e.Fatal(err)
	}
	return o
}

// want checks busy_without_job, and that complete_as_of is there whatever it is.
func (e busyEnv) want(when string, n int) {
	e.Helper()
	if o := e.open(e.now); o.BusyWithoutJob != n || o.CompleteAsOf == nil {
		e.Errorf("%s: busy_without_job %d, complete_as_of %v; want %d and a time", when, o.BusyWithoutJob, o.CompleteAsOf, n)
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

// A runner registered again under its old name has another GitHub id: the old
// one's job doesn't explain it. The name tells only where an id is missing.
func TestBusyWithoutJobByIDBeforeName(t *testing.T) {
	for _, c := range []struct {
		name           string
		runner         int64 // its GitHub id, 0 when not known
		jobRunner      any
		jobName        string
		ended, counted int
	}{
		{"the old runner's job in progress", 200, 100, "build-1-a", 0, 1},
		{"the old runner's job just ended", 200, 100, "build-1-a", 115, 1},
		{"its own job", 200, 200, "build-1-a", 0, 0},
		{"its own job under another name", 200, 200, "build-1-b", 0, 0},
		{"the runner's id missing", 0, 100, "build-1-a", 0, 0},
		{"the job's id missing", 200, nil, "build-1-a", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := busyTest(t)
			e.beats(10, 120, api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", GitHubRunnerID: c.runner, Listener: true, Busy: true})
			e.job(1, c.ended, c.jobName)
			e.exec(`UPDATE jobs SET runner_id = ?`, c.jobRunner)
			e.read(2 * time.Minute)
			e.want(c.name, c.counted)
		})
	}
}

// A row in progress explains a runner by its last read, or by the end of its run
// when that is later: here with T at 120 s.
func TestBusyWithoutJobByTheLastReadOfTheJob(t *testing.T) {
	const never = -1
	for _, c := range []struct {
		name           string
		read, runEnded int // in seconds after t0
		want           int
	}{
		{"read at T", 120, never, 0},
		{"read after T", 125, never, 0},
		{"read 59 s before T", 61, never, 0},
		{"read 60 s before T", 60, never, 1},
		{"never read", never, never, 1},
		{"its run ended 59 s before T", 10, 61, 0},
		{"its run ended 60 s before T", 10, 60, 1},
		{"never read, its run ended 59 s before T", never, 61, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := busyTest(t)
			e.beats(10, 120, api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true})
			e.job(1, 0, "build-1-a")
			if e.exec(`UPDATE jobs SET synced_at = NULL`); c.read != never {
				e.exec(`UPDATE jobs SET synced_at = ?`, e.at(c.read).Unix())
			}
			if c.runEnded != never {
				e.exec(`INSERT INTO runs (id, repo, status, created_at, updated_at) VALUES (1, 'acme/web', 'completed', ?, ?)`, e.t0.Unix(), e.at(c.runEnded).Unix())
			}
			e.read(2 * time.Minute)
			e.want(c.name, c.want)
		})
	}
}

// The same through real reads, at 120, 180 and 240 s: a job that GitHub goes on
// listing explains its runner at each, by an answer of 304 and after a full sync
// too. One that is no longer read does not hide what runs there since.
func TestBusyWithoutJobOverSeveralReads(t *testing.T) {
	for name, c := range map[string]struct {
		change     func(busyEnv, *hubRun) // after the first read
		want, last int                    // at the second and the third
	}{
		"still running": {func(busyEnv, *hubRun) {}, 0, 0},
		"left out of a later read of its run": {func(e busyEnv, run *hubRun) {
			e.hub.edit(func() { run.jobs = run.jobs[1:] })
		}, 1, 1},
		"its repository is no longer watched": {func(e busyEnv, _ *hubRun) {
			if err := e.s.Store.PutSetting(e.Context(), store.SettingWatchedRepos, []string{"acme/web"}); err != nil {
				e.Fatal(err)
			}
		}, 1, 1},
		"its run ended at 170 s, and its jobs can't be read": {func(e busyEnv, run *hubRun) {
			e.hub.edit(func() {
				run.run.Status, run.run.Conclusion, run.run.Updated = "completed", "success", e.at(170)
				e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") }
			})
		}, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := busyTest(t, "acme/other")
			e.appPace()
			run := e.hub.add("acme/other", 7, e.at(5), "in_progress", selfHosted, "in_progress", "in_progress")
			e.hub.edit(func() { run.jobs[0].RunnerName, run.jobs[1].RunnerName = "build-1-a", "build-1-b" })
			r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme", Listener: true, Busy: true}
			e.beats(10, 120, r)
			e.read(2 * time.Minute)
			e.want("first read", 0)
			c.change(e, run)
			e.beats(130, 180, r)
			ok, _, _ := e.hub.counts()
			e.hub.edit(func() { e.hub.paths = nil })
			e.read(3 * time.Minute)
			e.want("second read", c.want)
			next := 190
			if name == "still running" {
				if now, _, _ := e.hub.counts(); now != ok || e.hub.jobReads() != 1 {
					t.Errorf("%d answers that were no 304, %d job lists; want 0 and 1", now-ok, e.hub.jobReads())
				}
				e.beats(190, 210, r)
				e.full()
				e.want("a full sync", 0)
				next = 220
			}
			e.beats(next, 240, r)
			e.read(4 * time.Minute)
			e.want("third read", c.last)
		})
	}
}

// The runners of a revoked machine don't count, though their last report is new.
func TestBusyWithoutJobOfARevokedMachine(t *testing.T) {
	e := busyTest(t)
	e.beats(10, 120, api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true})
	e.read(2 * time.Minute)
	e.want("not revoked", 1)
	e.exec(`UPDATE machines SET revoked_at = ?`, e.now.Unix())
	e.want("revoked", 0)
}

// Each read moves T past the last report. While that report is current the
// runner still counts, or the number would drop after every read until the next
// heartbeat. Once the machine is offline its report says nothing.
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
// watched. Nothing tells, so it counts for as long as it is busy without a job,
// whatever full syncs succeed meanwhile, also when a job on it has ended.
func TestBusyWithoutJobOfAnOrganization(t *testing.T) {
	for _, scope := range []string{"acme", "acme-web", ""} {
		for _, backToBack := range []bool{false, true} {
			t.Run(scope+", back to back "+strconv.FormatBool(backToBack), func(t *testing.T) {
				e := busyTest(t)
				r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: scope, Listener: true, Busy: true}
				if backToBack {
					e.job(1, 30, "build-1-a")
				}
				e.beats(10, 80, r)
				for m := 2; m <= 4; m++ { // busy for over 60 s before the first of them
					e.now = e.at(60*m - 30)
					e.full()
					if at := e.status().LastSuccessAt; at == nil || !at.Equal(e.now) {
						t.Fatalf("no full sync at %s: %v", e.now, at)
					}
					e.beats(60*m-30, 60*m, r)
					e.read(time.Duration(m) * time.Minute)
					e.want("after full sync "+strconv.Itoa(m-1), 1)
				}
				e.job(2, 0, "build-1-a")
				e.want("its job was read", 0)
			})
		}
	}
}

// The number is as of the complete_as_of that the reply gives, also when that is
// the end of the reply's jobs, and is not there without one.
func TestBusyWithoutJobFitsTheTimeGiven(t *testing.T) {
	e := busyTest(t)
	e.beats(50, 120, api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true})
	e.read(2 * time.Minute)
	for until, want := range map[int]int{120: 1, 110: 1, 109: 0} { // busy since 50
		if o := e.open(e.at(until)); o.CompleteAsOf == nil || !time.Time(*o.CompleteAsOf).Equal(e.at(until)) || o.BusyWithoutJob != want {
			t.Errorf("jobs up to %d s: %d as of %v, want %d as of then", until, o.BusyWithoutJob, o.CompleteAsOf, want)
		}
	}
	e.exec(`UPDATE runners SET busy_since = ?`, e.t0.Add(-time.Hour).Unix())
	if o := e.open(e.at(29)); o.CompleteAsOf != nil || o.BusyWithoutJob != 0 { // over 90 s ago
		t.Errorf("no complete_as_of: %+v", o)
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

// Every reply has the number while GitHub does not list the job, and no longer
// once a read has it. complete_as_of is the same with and without it, and no stop
// is held.
func TestRepliesWithBusyWithoutJob(t *testing.T) {
	e := busyTest(t)
	r := api.RunnerState{RootHash: "000000000001", Name: "build-1-a", Scope: "acme/web", Listener: true, Busy: true}
	replies := func(when string, want any, at string) {
		t.Helper()
		if h := e.holds(); h != "" {
			t.Errorf("%s: stops held: %s", when, h)
		}
		for name, call := range map[string]func(context.Context, json.RawMessage) (any, int, error){
			"list_jobs": e.s.toolListJobs, "queue_times": e.s.toolQueueTimes, "fleet_summary": e.s.toolFleetSummary, "what_needs_attention": e.s.mcpAttentionTool().Call,
		} {
			out, _, err := call(t.Context(), json.RawMessage(`{}`))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			raw, _ := json.Marshal(out)
			var got struct {
				OpenJobs map[string]any `json:"open_jobs"`
			}
			if err := json.Unmarshal(raw, &got); err != nil || got.OpenJobs["busy_without_job"] != want || got.OpenJobs["complete_as_of"] != at {
				t.Errorf("%s, %s: %v (%v), want %v as of %s", when, name, got.OpenJobs, err, want, at)
			}
		}
	}
	e.beats(10, 120, r)
	e.read(2 * time.Minute)
	e.beats(130, 130, r)
	replies("GitHub does not list the job", 1.0, "2026-01-02T16:02:00Z")
	e.exec(`UPDATE runners SET busy = 0`)
	replies("not busy", nil, "2026-01-02T16:02:00Z")
	e.exec(`UPDATE runners SET busy = 1`)

	run := e.hub.add("acme/web", 7, e.at(5), "in_progress", selfHosted, "in_progress")
	e.hub.edit(func() { run.jobs[0].RunnerName = "build-1-a" })
	e.beats(140, 180, r)
	e.read(3 * time.Minute)
	e.beats(190, 190, r)
	replies("the job was read", nil, "2026-01-02T16:03:00Z")
}

// Only the MCP tools ask for the number: the status that the scaler, the alarms
// and the pages read does not fail with it.
func TestBusyWithoutJobFailsNoOther(t *testing.T) {
	e := busyTest(t)
	e.read(2 * time.Minute)
	e.exec(`ALTER TABLE runners DROP COLUMN busy_since`)
	if o := mcpOpenJobs(e.status(), e.now, e.now); o.CompleteAsOf == nil {
		t.Errorf("no complete_as_of: %+v", o)
	}
	if _, err := e.s.attentionAll(t.Context()); err != nil {
		t.Errorf("the alarms: %v", err)
	}
	if _, _, err := e.s.toolQueueTimes(t.Context(), json.RawMessage(`{}`)); err == nil {
		t.Error("the tool did not ask for the number")
	}
}
