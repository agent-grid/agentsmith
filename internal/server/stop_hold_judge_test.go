//go:build !windows

package server

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// judged is a machine with two runners, one of the organization and one of a
// repository, and a read that proves that both are held and nothing waits.
type judged struct {
	m       heldMachine
	r       *holdRead
	watched map[string]bool
}

var judgedAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func newJudged() *judged {
	return &judged{
		m: heldMachine{
			ScalerHold: store.ScalerHold{ID: 1, Phase: store.HoldWanted, Since: judgedAt, Roster: []scaler.Listener{
				{Scope: "Acme", ID: 101, Name: "build-1-a", Labels: []string{"Linux", "size-s"}},
				{Scope: "acme/web", ID: 21, Name: "build-1-b", Labels: []string{"docs"}},
			}},
			agent: []routeRunner{
				{rootHash: "a", name: "Build-1-a", githubID: 101, scope: "acme", group: "acme:7"},
				{rootHash: "b", name: "build-1-b", scope: "acme/web"}, // its agent does not know the id
			},
		},
		r: &holdRead{jobsBegan: judgedAt.Add(5 * time.Minute), failed: map[string]holdWhy{},
			runners: map[string][]runnerNow{
				"acme":     {{id: 101, name: "build-1-a", online: true, labels: []string{"Stop-Hold"}}, {id: 102, name: "build-2-a", online: true, busy: true, labels: []string{"size-s"}}},
				"acme/web": {{id: 21, name: "build-1-b", online: true, labels: []string{"stop-hold"}}},
			},
			access: map[string][]string{"acme:7": {"acme/api", "acme/web"}},
			runs:   map[string]map[int64]holdRun{"acme/api": {}, "acme/web": {}},
		},
		watched: map[string]bool{"acme/api": true, "acme/web": true},
	}
}

// job adds a run of repo with one job that is open.
func (j *judged) job(repo, status string, labels ...string) *github.Job {
	run := github.Run{ID: int64(len(j.r.runs[repo]) + 1), Status: "queued", Attempt: 1, Created: judgedAt.Add(-24 * time.Hour)}
	jobs := []github.Job{{ID: run.ID, Attempt: 1, Status: status, Labels: labels}}
	j.r.runs[repo][run.ID] = holdRun{run, jobs}
	return &jobs[0]
}

func (j *judged) verdict() [3]holdWhy {
	v := j.m.judge(j.r, j.watched)
	return [3]holdWhy{v.end, v.on, v.block}
}

// A runner that is only guessed to be registered somewhere is not looked for
// there: another one can have its name.
func TestHoldAsksForKnownRunners(t *testing.T) {
	j := newJudged()
	j.m.agent[1].hinted = true
	j.m.ID, j.m.Roster = 0, toHold(j.m.agent)
	if want := []scaler.Listener{{Scope: "acme", ID: 101, Name: "Build-1-a"}, {Name: "build-1-b"}}; !reflect.DeepEqual(j.m.Roster, want) {
		t.Fatalf("asks for %+v", j.m.Roster)
	}
	j.m.Roster, j.m.agent = j.m.Roster[1:], j.m.agent[1:]
	if got := j.verdict(); got != [3]holdWhy{{holdRunnerLost, "build-1-b"}} {
		t.Errorf("held for all that: %+v", got)
	}
}

func TestHoldJudgesRunners(t *testing.T) {
	end := func(why, detail string) [3]holdWhy { return [3]holdWhy{{why, detail}} }
	on := func(why, detail string) [3]holdWhy { return [3]holdWhy{{}, {why, detail}} }
	runner := func(j *judged) *runnerNow { return &j.r.runners["acme"][0] }
	fail := func(j *judged, key, code, detail string) { j.r.failed[key] = holdWhy{code, detail} }
	for name, c := range map[string]struct {
		with func(j *judged)
		want [3]holdWhy
	}{
		"held": {func(*judged) {}, [3]holdWhy{}},

		"a job label is left":        {func(j *judged) { runner(j).labels = []string{"size-s", "stop-hold"} }, on(holdLabelsOn, "build-1-a")},
		"another label is left":      {func(j *judged) { runner(j).labels = []string{"stop-hold", "resting"} }, on(holdLabelsOn, "build-1-a")},
		"only another label":         {func(j *judged) { runner(j).labels = []string{"resting"} }, on(holdLabelsOn, "build-1-a")},
		"the second runner has some": {func(j *judged) { j.r.runners["acme/web"][0].labels = []string{"docs"} }, on(holdLabelsOn, "build-1-b")},
		"a label of GitHub's own":    {func(j *judged) { runner(j).labels, runner(j).own = []string{"self-hosted", "stop-hold"}, true }, end(holdOwnLabels, "build-1-a")},
		"no label at all":            {func(j *judged) { runner(j).labels = []string{} }, on(holdNoLabel, "build-1-a")},
		"labels that nobody knows":   {func(j *judged) { runner(j).labels = nil }, on(scaler.LabelsUnknown, "build-1-a")},

		"busy at GitHub":            {func(j *judged) { runner(j).busy = true }, end(holdRunnerBusy, "build-1-a")},
		"not listed any more":       {func(j *judged) { j.r.runners["acme"] = j.r.runners["acme"][1:] }, end(holdRunnerNew, "build-1-a")},
		"registered again":          {func(j *judged) { runner(j).id = 103 }, end(holdRunnerNew, "build-1-a")},
		"its id is another's":       {func(j *judged) { runner(j).name = "other" }, end(holdRunnerNew, "build-1-a")},
		"the agent says another id": {func(j *judged) { j.m.agent[0].githubID = 103 }, end(holdRunnerNew, "build-1-a")},
		"one more runner": {func(j *judged) {
			j.m.agent = append(j.m.agent, routeRunner{rootHash: "c", name: "build-1-c", scope: "acme"})
		}, end(holdRunnerNew, "")},
		"one runner less": {func(j *judged) { j.m.agent = j.m.agent[:1] }, end(holdRunnerNew, "")},

		"the list was not read whole": {func(j *judged) { delete(j.r.runners, "acme"); fail(j, "acme", holdReadFailed, "acme") }, on(holdReadFailed, "acme")},
		"nor does anyone say why":     {func(j *judged) { delete(j.r.runners, "acme") }, on(holdReadFailed, "acme")},
		"too much to read":            {func(j *judged) { delete(j.r.runners, "acme"); fail(j, "acme", refusedTooMuch, "") }, on(refusedTooMuch, "")},

		"the group lets all in": {func(j *judged) { delete(j.r.access, "acme:7"); fail(j, "acme:7", holdGroupOpen, "ci") }, end(holdGroupOpen, "ci")},
		"the group is not read": {func(j *judged) { delete(j.r.access, "acme:7"); fail(j, "acme:7", holdReadFailed, "acme:7") }, on(holdReadFailed, "acme:7")},
		"its group is unknown":  {func(j *judged) { j.m.agent[0].group = "" }, end(holdGroupUnknown, "build-1-a")},
		"and the list is not read": {func(j *judged) {
			j.m.agent[0].group = ""
			delete(j.r.runners, "acme")
			fail(j, "acme", holdReadFailed, "acme")
		}, on(holdReadFailed, "acme")},
		"GitHub says another group": {func(j *judged) { runner(j).group = 8 }, on(holdReadFailed, "acme:8")},

		"a repository is not watched":  {func(j *judged) { delete(j.watched, "acme/api") }, end(holdNotWatched, "acme/api")},
		"one repository is not read":   {func(j *judged) { fail(j, "acme/api", holdReadFailed, "acme/api") }, on(holdReadFailed, "acme/api")},
		"and nobody noticed":           {func(j *judged) { delete(j.r.runs, "acme/api") }, on(holdReadFailed, "acme/api")},
		"what must end it comes first": {func(j *judged) { runner(j).busy = true; fail(j, "acme/api", holdReadFailed, "acme/api") }, [3]holdWhy{{holdRunnerBusy, "build-1-a"}, {holdReadFailed, "acme/api"}}},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJudged()
			c.with(j)
			if got := j.verdict(); got != c.want {
				t.Errorf("end, on, block: %+v, want %+v", got, c.want)
			}
		})
	}
}

// That GitHub shows a runner with other labels is known whatever else could not be
// read, and in whatever order.
func TestHoldSeesLabelsBesideAFailedRead(t *testing.T) {
	for name, c := range map[string]struct {
		with func(j *judged)
		want bool
	}{
		"held":             {func(*judged) {}, false},
		"nothing was read": {func(j *judged) { j.r.runners = nil }, false},
		"the first is not read, the second has its labels": {func(j *judged) { delete(j.r.runners, "acme"); j.r.runners["acme/web"][0].labels = []string{"docs"} }, true},
		"the first has none, the second is not read":       {func(j *judged) { delete(j.r.runners, "acme/web"); j.r.runners["acme"][0].labels = []string{} }, true},
	} {
		j := newJudged()
		c.with(j)
		if v := j.m.judge(j.r, j.watched); v.labels != c.want {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// What a machine to be held was there for must be known from the read right
// before, or its hold would hide the very job that needs it.
func TestHoldNotAskedFor(t *testing.T) {
	for name, c := range map[string]struct {
		with func(j *judged)
		want holdWhy
	}{
		"can be held":         {func(*judged) {}, holdWhy{}},
		"no labels":           {func(j *judged) { j.m.Roster[0].Labels = []string{} }, holdWhy{scaler.NoJobLabels, "build-1-a"}},
		"unknown labels":      {func(j *judged) { j.m.Roster[0].Labels = nil }, holdWhy{scaler.LabelsUnknown, "build-1-a"}},
		"held already":        {func(j *judged) { j.m.Roster[0].Labels = []string{"size-s", "Stop-Hold"} }, holdWhy{scaler.HeldAlready, "build-1-a"}},
		"GitHub's own labels": {func(j *judged) { j.r.runners["acme"][0].own = true }, holdWhy{holdOwnLabels, "build-1-a"}},
		"not listed":          {func(j *judged) { j.r.runners["acme"] = nil }, holdWhy{holdRunnerLost, "build-1-a"}},
		"registered nobody knows where": {func(j *judged) { j.m.Roster[0].Scope, j.m.agent[0].scope = "", "" },
			holdWhy{holdRunnerLost, "build-1-a"}},
		"no runners": {func(j *judged) { j.m.Roster, j.m.agent = nil, nil }, holdWhy{holdRunnerLost, ""}},
		"of a repository": {func(j *judged) {
			own := newJudged()
			j.m.Roster, j.m.agent = own.m.Roster[1:], own.m.agent[1:]
		}, holdWhy{holdRepoRunner, "build-1-b"}},
		"a job asks for stop-hold": {func(j *judged) { j.job("acme/api", "queued", "stop-hold") }, holdWhy{holdJobWaits, "acme/api"}},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJudged()
			j.m.ID = 0
			j.r.runners["acme"][0].labels, j.r.runners["acme/web"][0].labels = j.m.Roster[0].Labels, j.m.Roster[1].Labels
			j.m.Roster, j.m.agent = j.m.Roster[:1], j.m.agent[:1] // the other one is a repository's
			c.with(j)
			if got := j.verdict(); got != [3]holdWhy{c.want} {
				t.Errorf("%+v, want %+v", got, c.want)
			}
		})
	}
}

// A job counts by the labels from before the hold, by those that the runner has
// now, and by both together. Without labels it can go to any runner that its
// repository may use.
func TestHoldJudgesWaitingJobs(t *testing.T) {
	for _, status := range []string{"queued", "waiting", "pending", "requested"} {
		why := holdWhy{holdJobWaits, "acme/api"}
		if status == "waiting" {
			why.Why = holdApproval
		}
		for name, c := range map[string]struct {
			labels []string
			fits   bool
		}{
			"only from before":     {[]string{"size-s", "linux"}, true},
			"only now":             {[]string{"stop-hold"}, true},
			"both together":        {[]string{"STOP-HOLD", "size-s"}, true},
			"only a group":         {nil, true},
			"other labels":         {[]string{"release"}, false},
			"one that it has not":  {[]string{"size-s", "release"}, false},
			"of the other runner":  {[]string{"docs"}, false}, // which serves only acme/web
			"of both runners":      {[]string{"docs", "size-s"}, false},
			"hosted by GitHub":     {[]string{"ubuntu-latest"}, false},
			"none that it can say": {[]string{}, true},
		} {
			t.Run(status+"/"+name, func(t *testing.T) {
				j := newJudged()
				j.job("acme/api", status, c.labels...)
				want := [3]holdWhy{}
				if c.fits {
					want[0] = why
				}
				if got := j.verdict(); got != want {
					t.Errorf("%+v, want %+v", got, want)
				}
			})
		}
	}
	// So does a label that somebody puts on during the hold.
	for _, labels := range [][]string{{"gpu"}, {"gpu", "size-s"}, {"gpu", "stop-hold"}} {
		j := newJudged()
		j.r.runners["acme"][0].labels = []string{"stop-hold", "gpu"}
		j.job("acme/api", "queued", labels...)
		if got := j.verdict(); got != [3]holdWhy{{holdJobWaits, "acme/api"}, {holdLabelsOn, "build-1-a"}} {
			t.Errorf("a job for %q: %+v", labels, got)
		}
	}
	j := newJudged()
	j.job("acme/web", "queued", "docs")
	if got := j.verdict(); got != [3]holdWhy{{holdJobWaits, "acme/web"}} {
		t.Errorf("a job of the repository of the second runner: %+v", got)
	}
}

// Only a job that fits is a reason to keep the machine on while its run waits
// for an approval: releases ask for other labels, and can wait all night.
func TestHoldJudgesApprovals(t *testing.T) {
	for name, c := range map[string]struct {
		status string
		labels []string
		want   holdWhy
	}{
		"other labels":           {"waiting", []string{"release"}, holdWhy{}},
		"fits":                   {"waiting", []string{"size-s"}, holdWhy{holdApproval, "acme/api"}},
		"only a group":           {"waiting", nil, holdWhy{holdApproval, "acme/api"}},
		"after the approval":     {"pending", []string{"size-s"}, holdWhy{holdApproval, "acme/api"}},
		"beside the one that is": {"queued", []string{"size-s"}, holdWhy{holdJobWaits, "acme/api"}},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJudged()
			j.job("acme/api", c.status, c.labels...)
			run := j.r.runs["acme/api"][1]
			run.Status = "waiting"
			j.r.runs["acme/api"][1] = run
			if got := j.verdict(); got != [3]holdWhy{c.want} {
				t.Errorf("%+v, want %+v", got, c.want)
			}
		})
	}
}

// A runner is busy with any job, whatever labels the job names. Who has the job
// is said by the runner's id in its scope, or by its name.
func TestHoldJudgesGivenJobs(t *testing.T) {
	id := func(n int64) *int64 { return &n }
	for name, c := range map[string]struct {
		repo, status, runner string
		id                   *int64
		labels               []string
		want                 [3]holdWhy
	}{
		"runs on it, by id":          {"acme/api", "in_progress", "", id(101), []string{"release"}, [3]holdWhy{{holdRunnerBusy, "acme/api"}}},
		"runs on it, by name":        {"acme/api", "in_progress", "BUILD-1-A", nil, []string{"release"}, [3]holdWhy{{holdRunnerBusy, "BUILD-1-A"}}},
		"given to it":                {"acme/api", "queued", "build-1-a", id(101), []string{"release"}, [3]holdWhy{{holdRunnerBusy, "build-1-a"}}},
		"runs on another":            {"acme/api", "in_progress", "build-2-a", id(102), []string{"size-s"}, [3]holdWhy{}},
		"given to another":           {"acme/api", "queued", "build-2-a", id(102), []string{"size-s"}, [3]holdWhy{}},
		"the same id elsewhere":      {"acme/api", "in_progress", "other", id(21), []string{"docs"}, [3]holdWhy{}},
		"that id in its repository":  {"acme/web", "in_progress", "", id(21), []string{"docs"}, [3]holdWhy{{holdRunnerBusy, "acme/web"}}},
		"nobody says where it runs":  {"acme/api", "in_progress", "", id(0), []string{"release"}, [3]holdWhy{{}, {}, {holdJobUnclear, "acme/api"}}},
		"a state that nobody knows":  {"acme/api", "resting", "", nil, []string{"release"}, [3]holdWhy{{}, {}, {holdJobUnclear, "acme/api"}}},
		"ended on it since":          {"acme/api", "completed", "build-1-a", id(101), []string{"release"}, [3]holdWhy{{holdRunnerBusy, "build-1-a"}}},
		"ended on another meanwhile": {"acme/api", "completed", "build-2-a", id(102), []string{"size-s"}, [3]holdWhy{}},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJudged()
			job := j.job(c.repo, c.status, c.labels...)
			job.RunnerID, job.RunnerName = c.id, c.runner
			if got := j.verdict(); got != c.want {
				t.Errorf("%+v, want %+v", got, c.want)
			}
		})
	}
}

// GitHub gives a job up after a while. So one that fits and ended without ever
// having had a runner may be one that was offered to this machine.
func TestHoldJudgesLostJobs(t *testing.T) {
	at := func(d time.Duration) *time.Time { x := judgedAt.Add(d); return &x }
	for name, c := range map[string]struct {
		ended      *time.Time
		conclusion string
		labels     []string
		lost       bool
	}{
		"during the hold":            {at(3 * time.Minute), "cancelled", []string{"size-s"}, true},
		"failed":                     {at(3 * time.Minute), "failure", []string{"size-s"}, true},
		"only a group":               {at(3 * time.Minute), "cancelled", nil, true},
		"asks for stop-hold":         {at(3 * time.Minute), "cancelled", []string{"stop-hold"}, true},
		"nobody says when":           {nil, "", []string{"size-s"}, true},
		"clocks are not the same":    {at(-60 * time.Second), "cancelled", []string{"size-s"}, true},
		"before the hold":            {at(-61 * time.Second), "cancelled", []string{"size-s"}, false},
		"other labels":               {at(3 * time.Minute), "cancelled", []string{"release"}, false},
		"skipped: it needed no one":  {at(3 * time.Minute), "skipped", []string{"size-s"}, false},
		"skipped without any labels": {at(3 * time.Minute), "skipped", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJudged()
			job := j.job("acme/api", "completed", c.labels...)
			job.Completed, job.Conclusion = c.ended, c.conclusion
			want := [3]holdWhy{}
			if c.lost {
				want[0] = holdWhy{holdJobEnded, "acme/api"}
			}
			if got := j.verdict(); got != want {
				t.Errorf("%+v, want %+v", got, want)
			}
		})
	}
}

// GitHub lists a run before its jobs. For the first ten minutes of this attempt
// an empty list may still get a job that fits. After that it is a run that is
// stuck or held, and its jobs count as soon as they are there.
func TestHoldJudgesRunsWithoutJobs(t *testing.T) {
	j := newJudged()
	now := j.r.jobsBegan
	run := func(attempt int, created, started time.Time, jobs ...github.Job) [3]holdWhy {
		j.r.runs["acme/api"][1] = holdRun{github.Run{ID: 1, Status: "pending", Attempt: attempt, Created: created, Started: &started}, jobs}
		return j.verdict()
	}
	long := now.Add(-store.RunJobsWait)
	none := [3]holdWhy{{}, {}, {holdRunNoJobs, "acme/api"}}
	if got := run(1, now.Add(-time.Minute), now.Add(-time.Minute)); got != none {
		t.Errorf("a new run: %+v", got)
	}
	if got := run(1, long, long); got != [3]holdWhy{} {
		t.Errorf("a run without jobs for ten minutes: %+v", got)
	}
	if got := run(1, long, long, github.Job{ID: 1, Attempt: 1, Status: "queued", Labels: []string{"size-s"}}); got != [3]holdWhy{{holdJobWaits, "acme/api"}} {
		t.Errorf("then its job is there: %+v", got)
	}
	if got := run(2, long.Add(-time.Hour), now.Add(-time.Minute)); got != none {
		t.Errorf("an old run, just started again: %+v", got)
	}
}

// Nobody can say which jobs a deleted run had. It counts for the runners that its
// repository may use.
func TestHoldJudgesDeletedRuns(t *testing.T) {
	j := newJudged()
	j.r.runs["acme/api"][1] = holdRun{Run: github.Run{ID: 1, Status: "completed", Conclusion: runGone, Created: judgedAt}}
	if got := j.verdict(); got != [3]holdWhy{{holdRunDeleted, "acme/api"}} {
		t.Errorf("%+v", got)
	}
	j.m.Roster, j.m.agent = j.m.Roster[1:], j.m.agent[1:] // the runner of the other repository
	if got := j.verdict(); got != [3]holdWhy{} {
		t.Errorf("a run elsewhere: %+v", got)
	}
}

// Each runner is tied to the jobs that it could get, for the checks in the
// transaction that writes the stop.
func TestHoldNamesItsRunners(t *testing.T) {
	j := newJudged()
	j.m.agent[1].stopped = true
	v := j.m.judge(j.r, j.watched)
	if len(v.listeners) != 2 {
		t.Fatalf("%d runners", len(v.listeners))
	}
	a, b := v.listeners[0], v.listeners[1]
	if a.ID != 101 || a.Name != "build-1-a" || a.Root != "a" || a.Disabled || !slices.Equal(a.Repos, []string{"acme/api", "acme/web"}) ||
		!slices.Equal(a.Labels, []string{"Linux", "size-s", "Stop-Hold", "stop-hold"}) {
		t.Errorf("the organization's: %+v", a)
	}
	if b.ID != 21 || b.Root != "b" || !b.Disabled || !slices.Equal(b.Repos, []string{"acme/web"}) || !slices.Equal(b.Labels, []string{"docs", "stop-hold", "stop-hold"}) {
		t.Errorf("the repository's: %+v", b)
	}
}
