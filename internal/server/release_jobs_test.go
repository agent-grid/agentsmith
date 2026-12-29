//go:build !windows

package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// releaseEnv is a server that reads the queue of acme/web, and hears the alarms.
type releaseEnv struct {
	*soundEnv
	agent  string
	jobs   []github.Job
	runner api.RunnerState
}

var releaseLabels = []string{"self-hosted", "linux", "acme-release"}

func newReleaseEnv(t *testing.T) *releaseEnv {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	r := &releaseEnv{soundEnv: listen(e), agent: e.mustEnroll().AgentToken,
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

// read is a minute with a report of the agent and a read of the queue, and what
// arrives of the alarms about waiting jobs.
func (e *releaseEnv) read(minutes int) (got []string) {
	e.t.Helper()
	for range minutes {
		e.advance(time.Minute)
		if code, out := e.heartbeat(e.agent, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true, Runners: []api.RunnerState{e.runner}}); code != http.StatusOK {
			e.t.Fatalf("%d %s", code, out)
		}
		for _, j := range e.jobs {
			run := github.Run{ID: j.ID + 1000, Name: j.Workflow, Event: "push", Created: j.Created, Updated: e.now(), Status: "in_progress", Attempt: 1}
			if j.Status == "completed" {
				run.Status, run.Conclusion = j.Status, j.Conclusion
			}
			seedRun(e.t, e.srv, "acme/web", run, j)
		}
		e.sample()
		got = append(got, e.hear("release job", "Jobs")...)
	}
	return got
}

func (e *releaseEnv) sample() {
	e.t.Helper()
	q, err := e.st.QueueRead(e.t.Context())
	e.ok(err)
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
	e.srv.alarms.began = e.now().Add(-time.Hour) // as after a restart: all is stored
	e.want("no second alarm", e.read(5))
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
			at := e.now()
			waits := github.Job{ID: 1, Attempt: 1, Name: "release snapshot", Workflow: c.workflow, Event: c.event, Status: "queued", Created: at, Labels: c.labels}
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
	fail := func(id int64, labels []string, steps ...github.Step) github.Run {
		at := e.now()
		run := github.Run{ID: id, Name: "CI", Event: "push", Created: at.Add(-time.Hour), Updated: at, Status: "completed", Conclusion: "failure", Attempt: 1}
		seedRun(t, e.srv, "acme/web", run, github.Job{ID: id, Attempt: 1, Name: "build", Status: "completed", Conclusion: "failure", Created: at.Add(-time.Hour), Started: &at, Completed: &at,
			RunnerID: ptr(int64(9)), RunnerName: "vm-1", Labels: labels, Steps: steps})
		return run
	}
	ok, refused := github.Step{Name: "Set up job", Conclusion: "success"}, github.Step{Name: "Set up runner", Conclusion: "failure"}
	fail(1, releaseLabels, ok, github.Step{Name: "Set up runner", Conclusion: "success"}, github.Step{Name: "make", Conclusion: "failure"})
	fail(2, []string{"self-hosted", "ci"}, ok, refused)
	e.want("another step, another job", e.hear("release job"))
	fail(3, releaseLabels, ok, refused)
	e.want("refused", e.hear("release job"), "sound|ACT NOW · No. 1\nA release job failed before its first step. The machine may have refused it. Look at “Set up runner” in the job's log, fix the cause, and run the job again.")
	fail(3, releaseLabels, ok, refused)
	e.advance(2 * time.Hour)
	e.want("once", e.hear("release job"))
	fail(4, releaseLabels, ok, refused)
	fail(5, releaseLabels, ok, refused)
	e.want("two more", e.hear("release job"), "sound|ACT NOW · No. 2, 3\n2 release jobs failed before their first step. Their machines may have refused them. Look at “Set up runner” in the jobs' logs, fix the cause, and run the jobs again.")

	unread := func() (reads int, listed bool) {
		runs, err := e.st.PendingPollRuns(t.Context(), "acme/web")
		e.ok(err)
		att, err := e.srv.attention(t.Context())
		e.ok(err)
		return len(runs), slices.ContainsFunc(att.Items, func(it mcp.AttentionItem) bool {
			return it.ID == mcp.KindReleaseJobRefused+":6" && it.Severity == mcp.SeverityWarning
		})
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
}
