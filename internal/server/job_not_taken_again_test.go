package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
)

// The run shows its newer attempt before that attempt's jobs are read, and a job
// list can show it before the run does. Either is enough.
func TestJobNotTakenAgainKnownFromEither(t *testing.T) {
	for name, c := range map[string]struct {
		run, job int // the newest attempt that each shows
		want     bool
	}{
		"neither": {1, 1, false}, "the run": {2, 1, true}, "a job": {1, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, time.Minute, "")
			e.jobs = append(e.jobs, github.Job{ID: 2, Attempt: c.job, Name: "lint", Status: "queued", Created: e.now(), Labels: []string{"linux"}})
			run := github.Run{ID: 7, Name: "CI", Event: "push", Branch: "main", Created: e.now().Add(-time.Hour), Updated: e.now(), Status: "queued", Attempt: 1}
			seedRun(t, e.srv, "acme/web", run, e.jobs...)
			run.Attempt = c.run
			if err := e.st.UpsertPollRun(t.Context(), "acme/web", run); err != nil {
				t.Fatal(err)
			}
			jobs, err := e.st.CancelledWaiting(t.Context(), e.now().Add(-time.Hour))
			if err != nil || len(jobs) != 1 || jobs[0].Again != c.want {
				t.Errorf("%+v, %v, want again %v", jobs, err, c.want)
			}
		})
	}
}
