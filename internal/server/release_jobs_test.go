//go:build !windows

package server

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// releaseEnv is a server that reads the queue of acme/web, and hears the alarms.
type releaseEnv struct {
	*soundEnv
	agent  string
	jobs   []github.Job
	runner api.RunnerState
	event  string // of the runs
	every  time.Duration
}

var releaseLabels = []string{"self-hosted", "linux", "acme-release"}

func newReleaseEnv(t *testing.T) *releaseEnv {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	r := &releaseEnv{soundEnv: listen(e), event: "push", every: time.Minute, agent: e.mustEnroll().AgentToken,
		runner: api.RunnerState{RootHash: "aaaaaaaaaaa1", Name: "build-1-a", Scope: "acme/web", Managed: true, Labels: releaseLabels}}
	return r
}

// job begins to wait now, in a run of its own.
func (e *releaseEnv) job(id int64, status string, labels ...string) *github.Job {
	e.jobs = append(e.jobs, github.Job{ID: id, Attempt: 1, Name: "build", Workflow: "Publish", Status: status, Created: e.now(), Labels: labels})
	return &e.jobs[len(e.jobs)-1]
}

// becomes changes a job at GitHub.
func (e *releaseEnv) becomes(id int64, status string) {
	j := &e.jobs[slices.IndexFunc(e.jobs, func(j github.Job) bool { return j.ID == id })]
	j.Status, j.Started, j.RunnerID, j.RunnerName = status, ptr(e.now()), ptr(int64(9)), "vm-1"
	if status == "completed" {
		j.Conclusion, j.Completed = "success", ptr(e.now())
	}
}

// restart is a new server on the same database.
func (e *releaseEnv) restart() {
	e.t.Helper()
	srv, err := New(e.srv.Cfg, e.st, e.srv.Log)
	e.ok(err)
	srv.Now = e.now
	srv.alarms.rt, srv.alarms.pause, srv.alarms.began = e.soundEnv, func(context.Context) {}, e.now()
	e.srv = srv
}

// listed is the severity of an item of what_needs_attention, "" without one.
func (e *releaseEnv) listed(id string) string {
	e.t.Helper()
	att, err := e.srv.attention(e.t.Context())
	e.ok(err)
	for _, it := range att.Items {
		if it.ID == id {
			return it.Severity
		}
	}
	return ""
}

// read is a minute (every) with a report of the agent and a read of the queue, and what
// arrives of the alarms about waiting jobs.
func (e *releaseEnv) read(times int) (got []string) {
	e.t.Helper()
	for range times {
		e.advance(e.every)
		if code, out := e.heartbeat(e.agent, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true, Runners: []api.RunnerState{e.runner}}); code != http.StatusOK {
			e.t.Fatalf("%d %s", code, out)
		}
		for _, j := range e.jobs {
			run := github.Run{ID: j.ID + 1000, Name: j.Workflow, Event: e.event, Created: j.Created, Updated: e.now(), Status: "in_progress", Attempt: 1}
			if j.Status == "completed" {
				run.Status, run.Conclusion = j.Status, j.Conclusion
			}
			seedRun(e.t, e.srv, "acme/web", run, j)
		}
		e.sample()
		if e.now().Sub(e.srv.alarms.began) < alarmQuietStart {
			continue // no look yet
		}
		got = append(got, e.hear("release job", "Jobs")...)
	}
	return got
}

func (e *releaseEnv) sample() {
	e.t.Helper()
	q, err := e.st.QueueRead(e.t.Context())
	e.ok(err)
	q.IntervalS = int(e.every / time.Second)
	at := e.now().UTC().Truncate(time.Second)
	if !e.srv.queueWasRead(e.t.Context(), at, &q) {
		e.t.Fatal("the read was not stored")
	}
	e.ok(e.srv.recordQueueSample(e.t.Context(), at))
}

const releaseWaitsAlarm = "sound|ACT NOW · No. 1\nA release job has waited over 5 minutes, and no runner has taken it. Check that the release machine is on and its runner is connected."

// The release machine is off: one alarm for each job, once, until it is taken.
func TestReleaseJobWaits(t *testing.T) {
	e := newReleaseEnv(t)
	e.job(1, "queued", releaseLabels...)
	e.want("under 5 minutes", e.read(5))
	e.want("5 minutes", e.read(1), releaseWaitsAlarm)
	e.want("not again, nor after 30 minutes", e.read(50))
	e.job(2, "queued", releaseLabels...)
	e.want("another job", e.read(6), "sound|ACT NOW · No. 1\n2 release jobs have waited over 5 minutes")
	e.runner.Listener, e.runner.Busy = true, true
	e.want("told jobs stay told while others run", e.read(20))
	e.becomes(1, "in_progress")
	e.want("one still waits", e.read(1))
	e.becomes(2, "in_progress")
	e.want("both taken", e.read(1), "sound|ALARM ENDED")
}

// Two release builds in a row: the second waits its turn, and the runner looks
// offline for a moment between them. The time before that doesn't count.
func TestReleaseJobWaitsItsTurn(t *testing.T) {
	for name, set := range map[string]func(e *releaseEnv, busy bool){
		"by its agent": func(e *releaseEnv, busy bool) { e.runner.Listener, e.runner.Busy = busy, busy },
		"without an agent": func(e *releaseEnv, busy bool) {
			if e.becomes(1, "completed"); busy {
				e.becomes(1, "in_progress")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReleaseEnv(t)
			e.job(1, "completed", releaseLabels...)
			set(e, true)
			e.job(2, "queued", releaseLabels...)
			e.want("its turn", e.read(8))
			set(e, false)
			e.want("offline for a moment", e.read(4))
			set(e, true)
			e.want("busy again", e.read(4))
			set(e, false)
			e.want("counted anew", e.read(5))
			e.want("off", e.read(1), "sound|ACT NOW")
		})
	}
}

// A runner that hangs while it is busy: the 30-minute rule tells of the job behind
// it, and then the 5-minute one doesn't, also when the machine goes off.
func TestReleaseJobBehindHungRunner(t *testing.T) {
	e := newReleaseEnv(t)
	e.runner.Listener, e.runner.Busy = true, true
	e.job(1, "queued", releaseLabels...)
	e.want("30 minutes", e.read(30))
	e.want("over 30 minutes", e.read(1), "sound|ACT NOW · No. 1\nJobs have waited over 30 minutes")
	e.runner.Listener, e.runner.Busy = false, false
	e.want("off, and told already", e.read(20))
	e.job(2, "queued", releaseLabels...)
	e.want("another job has its own", e.read(6), "sound|ACT NOW · No. 2\nA release job has waited over 5 minutes")
	e.becomes(1, "in_progress")
	e.want("the first is taken", e.read(1), "sound|ALARM ENDED")
	e.want("the second passes 30 minutes", e.read(30))
	e.becomes(2, "in_progress")
	e.want("taken", e.read(1), "sound|ALARM ENDED")
}

func TestReleaseJobNotJudged(t *testing.T) {
	e := newReleaseEnv(t)
	e.job(1, "waiting", releaseLabels...)
	e.job(2, "pending", releaseLabels...)
	e.job(3, "queued", "self-hosted", "acme-release", "quarantine-trial")
	e.want("held, or a trial", e.read(20))

	e = newReleaseEnv(t)
	e.job(1, "queued", releaseLabels...)
	e.want("4 minutes seen", e.read(5))
	e.advance(15 * time.Minute)
	e.want("nothing was read meanwhile", e.read(5))
	e.want("5 minutes seen", e.read(1), "sound|ACT NOW")
	e.advance(61 * time.Minute)
	e.want("not read any more", e.hear("release job"), "sound|STILL OPEN")
	if !strings.Contains(e.got[0], unseen) {
		t.Errorf("%q", e.got)
	}
	e.watch() // nobody is meant to read GitHub any more
	if got := e.listed(mcp.KindReleaseJobWaiting + ":1"); got != "" {
		t.Errorf("listed as %s from old data", got)
	}
	e.want("ended on purpose", e.hear("release job"), "sound|ALARM ENDED")
}

func TestReleaseJobRestart(t *testing.T) {
	e := newReleaseEnv(t)
	e.job(1, "queued", releaseLabels...)
	e.want("3 minutes", e.read(4))
	e.restart()
	e.want("goes on, once the machines had time to report", e.read(3), "sound|ACT NOW · No. 1")
	e.restart()
	e.want("no second alarm", e.read(12))
	e.becomes(1, "in_progress")
	e.want("taken", e.read(1), "sound|ALARM ENDED")
}

// The interval in effect decides what a gap is: a login reads every 2 minutes and
// a bit, and a setting can make it longer. Two reads alone never make up the wait.
func TestReleaseJobReadInterval(t *testing.T) {
	for every, reads := range map[time.Duration]int{121 * time.Second: 3, 145 * time.Second: 3, 10 * time.Minute: 2} {
		t.Run(every.String(), func(t *testing.T) {
			e := newReleaseEnv(t)
			e.every = every
			e.job(1, "queued", releaseLabels...)
			e.want("too short", e.read(reads))
			e.want("5 minutes", e.read(1), "sound|ACT NOW · No. 1\nA release job has waited")
		})
	}
	t.Run("the poll interval is none", func(t *testing.T) {
		e := newReleaseEnv(t)
		e.ok(e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 360))
		e.job(1, "queued", releaseLabels...)
		e.want("4 minutes", e.read(5))
		e.advance(6 * time.Minute)
		e.want("a gap of 7 minutes", e.read(5))
		e.want("5 minutes", e.read(1), "sound|ACT NOW")
	})
	t.Run("the clock was set back", func(t *testing.T) {
		e := newReleaseEnv(t)
		e.job(1, "queued", releaseLabels...)
		e.read(6)
		e.advance(-20 * time.Minute)
		if got := e.listed(mcp.KindReleaseJobWaiting + ":1"); got != "" {
			t.Errorf("listed as %s by a read from the future", got)
		}
	})
}

// The machine goes off in the middle of a job, which GitHub shows as running for
// long: its runner is not busy, because its agent says so.
func TestReleaseJobBehindDeadMachine(t *testing.T) {
	e := newReleaseEnv(t)
	e.job(1, "queued", releaseLabels...)
	e.becomes(1, "in_progress")
	e.jobs[0].RunnerID, e.jobs[0].RunnerName = nil, e.runner.Name
	e.runner.Listener, e.runner.Busy = true, true
	e.job(2, "queued", releaseLabels...)
	e.want("its turn", e.read(8))
	e.runner.Listener, e.runner.Busy = false, false
	e.want("off", e.read(6), "sound|ACT NOW · No. 1\nA release job has waited")
}

// The rule for other jobs is as before.
func TestOtherJobsWait(t *testing.T) {
	e := newReleaseEnv(t)
	e.job(1, "queued", "self-hosted", "linux", "ci")
	e.want("30 minutes", e.read(30))
	e.want("over 30 minutes", e.read(1), "sound|ACT NOW · No. 1\nJobs have waited over 30 minutes")
}

func TestReleaseJobRule(t *testing.T) {
	s := &Server{Cfg: Config{ReleaseWorkflows: []string{"Relay Deploy"}}}
	ci := []string{"general-ci", "linux"}
	for _, c := range []struct {
		labels          []string
		workflow, event string
		want            bool
	}{
		{releaseLabels, "CI", "push", true},
		{ci, "Desktop Release", "workflow_dispatch", true},
		{ci, "relay deploy", "push", true}, // from server.json
		{ci, "Site Deploy", "push", false},
		{ci, "CI", "push", false},
		{[]string{"prerelease"}, "Released notes", "push", false},
		{[]string{"release", "Quarantine-7"}, "Release", "push", false},
		{releaseLabels, "Desktop Release", "pull_request", false},
		{releaseLabels, "Relay Deploy", "pull_request_target", false},
		{releaseLabels, "Release", "pull_request_review", false},
	} {
		if got := s.releaseJob(c.labels, c.workflow, c.event); got != c.want {
			t.Errorf("%v in %q on %s: %v", c.labels, c.workflow, c.event, got)
		}
	}
}

// Neither a pull request nor an ordinary CI job with "release" in its own name
// sounds one of these alarms.
func TestNoReleaseAlarm(t *testing.T) {
	for name, c := range map[string]struct {
		workflow, event string
		labels          []string
	}{
		"pull request":     {"Desktop Release", "pull_request", releaseLabels},
		"release snapshot": {"CI", "push", []string{"self-hosted", "linux", "ci"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReleaseEnv(t)
			e.event = c.event
			at := e.now()
			waits := github.Job{ID: 1, Attempt: 1, Name: "release snapshot", Workflow: c.workflow, Status: "queued", Created: at, Labels: c.labels}
			failed := waits
			failed.ID, failed.Status, failed.Conclusion, failed.RunnerName, failed.Started, failed.Completed = 2, "completed", "failure", "vm-1", &at, &at
			failed.Steps = []github.Step{{Name: "Set up runner", Conclusion: "failure"}}
			e.jobs = []github.Job{waits, failed}
			e.want("20 minutes", e.read(20))
		})
	}
}

// A job that failed before its first step sounds once. Any other failure is not one, and
// where GitHub gives no steps that is said, and asked a few times.
func TestReleaseJobRefused(t *testing.T) {
	e := newReleaseEnv(t)
	workflow := "CI"
	fail := func(id int64, labels []string, steps ...github.Step) github.Run {
		at := e.now()
		run := github.Run{ID: id, Name: workflow, Event: "push", Created: at.Add(-time.Hour), Updated: at, Status: "completed", Conclusion: "failure", Attempt: 1}
		seedRun(t, e.srv, "acme/web", run, github.Job{ID: id, Attempt: 1, Name: "build", Status: "completed", Conclusion: "failure", Created: at.Add(-time.Hour), Started: &at, Completed: &at,
			RunnerID: ptr(int64(9)), RunnerName: "vm-1", Labels: labels, Steps: steps})
		return run
	}
	ok, refused := github.Step{Name: "Set up job", Conclusion: "success"}, github.Step{Name: "Set up runner", Conclusion: "failure"}
	fail(1, releaseLabels, ok, github.Step{Name: "Set up runner", Conclusion: "success"}, github.Step{Name: "make", Conclusion: "failure"})
	fail(2, []string{"self-hosted", "ci"}, ok, refused)
	workflow = "Desktop Release"
	fail(7, []string{"ubuntu-latest"}, ok, refused)
	fail(8, []string{"ubuntu-latest"})
	runs, err := e.st.PendingPollRuns(t.Context(), "acme/web")
	if e.ok(err); len(runs) > 0 {
		t.Errorf("a hosted job is read again: %+v", runs)
	}
	workflow = "CI"
	e.want("another step, another job, a hosted one", e.hear("release job"))
	fail(3, releaseLabels, ok, refused)
	e.want("refused", e.hear("release job"), "sound|ACT NOW · No. 1\nA release job failed before its first step. The machine may have refused it. Look at “Set up runner” in the job's log, fix the cause, and run the job again.")
	fail(3, releaseLabels, ok, refused)
	fail(3, releaseLabels) // the steps are gone: it is known already
	if got := e.listed(mcp.KindReleaseJobRefused + ":3"); got != mcp.SeverityCritical {
		t.Errorf("listed as %q", got)
	}
	e.restart()
	e.advance(2 * time.Hour)
	e.want("once, also after a restart", e.hear("release job"))
	fail(4, releaseLabels, ok, refused)
	fail(5, releaseLabels, ok, refused)
	e.want("two more", e.hear("release job"), "sound|ACT NOW · No. 2, 3\n2 release jobs failed before their first step. Their machines may have refused them. Look at “Set up runner” in the jobs' logs, fix the cause, and run the jobs again.")

	unread := func() (reads int, listed bool) {
		runs, err := e.st.PendingPollRuns(t.Context(), "acme/web")
		e.ok(err)
		return len(runs), e.listed(mcp.KindReleaseJobRefused+":6") == mcp.SeverityWarning
	}
	for i := 1; i <= 5; i++ {
		fail(6, releaseLabels)
		if again, listed := unread(); again != map[bool]int{true: 1}[i < 5] || !listed {
			t.Errorf("read %d without steps: %d runs to read again, listed %v", i, again, listed)
		}
	}
	e.want("not known, so not said", e.hear("release job"))
	fail(6, releaseLabels, ok, refused)
	e.want("the steps came", e.hear("release job"), "sound|ACT NOW · No. 4")

	// A later read of the same job shows another outcome, before anybody was told.
	for id, now := range map[int64][2]string{9: {"completed", "success"}, 10: {"completed", "cancelled"}, 11: {"in_progress", ""}} {
		run := fail(id, releaseLabels, ok, refused)
		item := mcp.KindReleaseJobRefused + ":" + strconv.FormatInt(id, 10)
		if got := e.listed(item); got != mcp.SeverityCritical {
			t.Errorf("failed: %d listed as %q", id, got)
		}
		at := e.now()
		run.Attempt, run.Status, run.Conclusion = 2, now[0], now[1]
		job := github.Job{ID: id, Attempt: 2, Name: "build", Status: now[0], Conclusion: now[1], Created: at.Add(-time.Hour), Started: &at, RunnerName: "vm-1", Labels: releaseLabels}
		if now[0] == "completed" {
			job.Completed = &at
		}
		seedRun(t, e.srv, "acme/web", run, job)
		if got := e.listed(item); got != "" {
			t.Errorf("%v: %d still listed as %s", now, id, got)
		}
	}
	e.want("not failed any more", e.hear("release job"))
}
