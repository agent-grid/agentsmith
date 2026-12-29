package server

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Why the wait of a hold has not begun or began again, and why there is no stop
// just now. Detail is the runner or the repository, unless said otherwise.
const (
	holdLabelsOn     = "labels_on"        // it has other labels than stop-hold
	holdNoLabel      = "no_label"         // it has none, and GitHub refuses such a runner
	holdReadFailed   = "read_failed"      // what could not be read whole
	holdTooSlow      = "read_too_slow"    // detail: lookSize; the time was over before GitHub had answered it all
	holdReadGap      = "read_gap"         // GitHub was not read for too long
	holdClockBack    = "clock_back"       // the server's clock was set back
	holdRestarted    = "server_restarted" // the wait is kept in memory only
	holdReposChanged = "repos_changed"    // its group admits others than before
	holdJobUnclear   = "job_unclear"      // GitHub does not say what became of a job there
	holdRunNoJobs    = "run_without_jobs" // a run there just began and has no jobs yet
	holdAgentUnclear = "agent_unclear"    // the agent does not show every runner idle
)

// Why a machine is not held, or no longer, besides those of
// scaler.Listener.CantHold.
const (
	holdJobWaits     = "job_waits"        // for a runner that could be this machine's
	holdApproval     = "approval_waits"   // and once it is given such a job waits
	holdJobEnded     = "job_ended"        // since, without ever having had a runner
	holdRunDeleted   = "run_deleted"      // since the read before, and nobody can say which jobs it had
	holdRunnerBusy   = "runner_busy"      // it has a job, or had one since
	holdRunnerNew    = "runner_changed"   // it is new, gone or registered again
	holdRepoRunner   = "repo_runner"      // it belongs to a repository, and the keeper changes only those of an organization
	holdEnough       = "held_enough"      // max_held others are held
	holdRunnerLost   = "runner_unknown"   // GitHub does not list it where its agent says it is
	holdOwnLabels    = "own_labels"       // GitHub gave it some itself
	holdGroupOpen    = "group_open"       // detail: the group, which is not limited to selected repositories
	holdGroupUnknown = "group_unknown"    // nobody says in which group it is
	holdNotWatched   = "repo_not_watched" // its group admits it
	holdQueueSlow    = "queue_interval"   // the jobs are read too seldom
	holdTooBig       = "check_too_big"    // detail: lookSize; its last look can never get that many requests
	holdTooLong      = "too_long"         // detail: what it waited for last, or why its time began again
	holdSwitchedOff  = "switched_off"     // stops, or the machine, were taken out of the settings
	holdNotWanted    = "not_wanted"       // detail: why the scaler does not stop the machine now
	holdStopped      = "stopped"          // the stop is over
)

// holdVerdict is what one read says of one machine.
type holdVerdict struct {
	end holdWhy // it must not be stopped under this hold
	on  holdWhy // the read does not show whole that the labels are off: the wait begins again
	// labels: GitHub shows a runner that isn't held, whatever else could not be read.
	labels bool
	block  holdWhy // the wait goes on, but there is no stop now
	// listeners are its runners with the jobs that each could get: by the labels
	// from before, by those it has now, and by both together.
	listeners []store.StopListener
}

func (w *holdWhy) set(why, detail string) {
	if w.Why == "" && why != "" { // the first one is said
		*w = holdWhy{why, detail}
	}
}

// unread is why key was not read whole.
func (r *holdRead) unread(key string) (string, string) {
	if why := r.failed[key]; why.Why != "" {
		return why.Why, why.Detail
	}
	return holdReadFailed, key
}

// judge is what r says of m. What is unknown is never "off", and never "no job".
// watched are the repositories whose jobs AgentSmith reads.
func (m heldMachine) judge(r *holdRead, watched map[string]bool) (v holdVerdict) {
	switch {
	case len(m.Roster) == 0:
		v.end.set(holdRunnerLost, "")
	case len(m.agent) != len(m.Roster):
		v.end.set(holdRunnerNew, "")
	}
	repos := map[string]bool{}
	for _, l := range m.Roster {
		scope := strings.ToLower(l.Scope)
		_, read := r.runners[scope]
		n, listed := r.runner(l)
		i := slices.IndexFunc(m.agent, func(a routeRunner) bool { return isRunner(l, a) })
		switch {
		case scope == "":
			v.end.set(holdRunnerLost, l.Name)
			continue
		case i < 0:
			v.end.set(holdRunnerNew, l.Name)
			continue
		case !read:
			v.on.set(r.unread(scope))
		case !listed && m.ID == 0:
			v.end.set(holdRunnerLost, l.Name)
		case !listed, !sameName(n.name, l.Name):
			v.end.set(holdRunnerNew, l.Name)
		case n.busy:
			v.end.set(holdRunnerBusy, l.Name)
		case m.ID == 0 && strings.Contains(scope, "/"):
			v.end.set(holdRepoRunner, l.Name)
		case n.own:
			v.end.set(holdOwnLabels, l.Name)
		case m.ID == 0:
			v.end.set(l.CantHold(), l.Name)
		case n.labels == nil:
			v.on.set(scaler.LabelsUnknown, l.Name)
		case len(n.labels) == 0:
			v.on.set(holdNoLabel, l.Name)
			v.labels = true
		case !onlyStopHold(n.labels):
			v.on.set(holdLabelsOn, l.Name)
			v.labels = true
		}
		if group := m.group(r, l); !strings.Contains(scope, "/") {
			_, known := r.access[group]
			switch {
			case group == "" && read:
				v.end.set(holdGroupUnknown, l.Name)
			case r.failed[group].Why == holdGroupOpen:
				v.end.set(r.unread(group))
			case !known:
				v.on.set(r.unread(group))
			}
		}
		access := m.access(r, l)
		for _, repo := range access {
			repos[repo] = true
			if _, failed := r.failed[repo]; !watched[repo] {
				v.end.set(holdNotWatched, repo)
			} else if _, read := r.runs[repo]; failed || !read {
				v.on.set(r.unread(repo))
			}
		}
		v.listeners = append(v.listeners, store.StopListener{Disabled: m.agent[i].stopped, ID: l.ID, Name: l.Name, Root: m.agent[i].rootHash,
			Repos: access, Labels: slices.Concat(l.Labels, n.labels, []string{scaler.StopHoldLabel})})
	}
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		for _, id := range slices.Sorted(maps.Keys(r.runs[repo])) {
			run := r.runs[repo][id]
			if run.Conclusion == runGone {
				v.end.set(holdRunDeleted, repo)
			}
			if store.RunWithoutJobs(run.Run, run.jobs, r.jobsBegan) {
				v.block.set(holdRunNoJobs, repo)
			}
			for _, j := range run.jobs {
				m.judgeJob(&v, repo, run.Run, j)
			}
		}
	}
	if v.on.Why == holdTooSlow { // no single repository is to blame
		v.on.Detail = r.lookSize(m).String()
	}
	return v
}

// judgeJob: a job counts for a runner that it names, whatever labels it asks
// for, and without a runner for every one whose labels don't rule it out.
func (m heldMachine) judgeJob(v *holdVerdict, repo string, run github.Run, j github.Job) {
	var runner int64
	if j.RunnerID != nil {
		runner = *j.RunnerID
	}
	given := runner != 0 || j.RunnerName != ""
	ours := store.ScalerCheck{Listeners: v.listeners}.HoldsStop(repo, runner, j.RunnerName, j.Labels)
	switch j.Status {
	case "completed":
		if !ours || j.Conclusion == "skipped" || j.Completed != nil && j.Completed.Before(m.Since.Add(-holdSlack)) {
			return
		}
		if given {
			v.end.set(holdRunnerBusy, cmp.Or(j.RunnerName, repo))
		} else {
			v.end.set(holdJobEnded, repo) // given up by GitHub, or cancelled just before
		}
	case "queued", "waiting", "pending", "requested":
		switch {
		case !ours:
		case given:
			v.end.set(holdRunnerBusy, cmp.Or(j.RunnerName, repo))
		case j.Status == "waiting" || run.Status == "waiting" && j.Status != "queued":
			v.end.set(holdApproval, repo)
		default:
			v.end.set(holdJobWaits, repo)
		}
	case "in_progress":
		if given && ours {
			v.end.set(holdRunnerBusy, cmp.Or(j.RunnerName, repo))
		} else if !given {
			v.block.set(holdJobUnclear, repo)
		}
	default:
		v.block.set(holdJobUnclear, repo)
	}
}
