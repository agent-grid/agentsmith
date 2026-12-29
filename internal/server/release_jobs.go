package server

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/provider"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Release jobs that nobody takes, or that fail before their first step, as when a
// machine refuses them (SPEC.md §3.11).

const (
	// attnReleaseWait is for how long a release job may wait while no runner for it
	// is busy. Not measured for Windows yet.
	attnReleaseWait  = 5 * time.Minute
	releaseWaitsKey  = "release_waits" // in the state table
	quarantinePrefix = "quarantine-"   // label of a supervised trial
)

// releaseJob is the one rule for what a release job is: "release" is a word in one
// of its labels or in its workflow's name, or server.json lists the workflow. A
// supervised trial is none, nor is a job of a pull request, whatever its event. The
// job's own name says nothing: ordinary CI has jobs like "release snapshot".
func (s *Server) releaseJob(labels []string, workflow, event string) bool {
	if strings.HasPrefix(event, "pull_request") || slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(strings.ToLower(l), quarantinePrefix) }) {
		return false
	}
	return routing.Reserved(labels) || routing.Reserved(strings.Fields(workflow)) ||
		workflow != "" && slices.ContainsFunc(s.Cfg.ReleaseWorkflows, func(name string) bool { return strings.EqualFold(name, workflow) })
}

// releaseWaits is what the reads of the queue saw of the waiting release jobs.
type releaseWaits struct {
	At   time.Time             `json:"at"` // the last read
	Jobs map[int64]releaseWait `json:"jobs"`
}

type releaseWait struct {
	Repo   string    `json:"repo"`
	Labels []string  `json:"labels"`
	Since  time.Time `json:"since"` // from here on every read saw it wait, and no busy runner for it
	// Waited is how much of that time the reads vouch for.
	Waited time.Duration `json:"waited"`
	// Raised: it waited for too long. It stays so until the job no longer waits,
	// so no job is told twice.
	Raised bool `json:"raised,omitempty"`
	Unseen bool `json:"unseen,omitempty"` // the last read couldn't say whether it still waits
}

// releaseReadSpan is how long after a read of the queue the next one still goes on
// from it, and what it saw is current: past it nobody knows what happened. It
// follows the interval in effect, which a login or a setting makes longer.
func releaseReadSpan(q *api.QueueRead) time.Duration {
	if q == nil {
		return store.QueueDisplayStaleAfter
	}
	return max(store.QueueDisplayStaleAfter, time.Duration(q.IntervalS)*time.Second+time.Minute)
}

// watchReleaseWaits brings them up to the read of the queue that p is from.
func (s *Server) watchReleaseWaits(ctx context.Context, p waitPicture) error {
	var old releaseWaits
	if _, err := s.Store.GetState(ctx, releaseWaitsKey, &old); err != nil {
		return err
	}
	at := p.queue.ReadAt
	if at.IsZero() || at.Equal(old.At) {
		return nil
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return err
	}
	next := releaseWaits{At: at, Jobs: map[int64]releaseWait{}}
	gap := at.Sub(old.At)
	unbroken := gap > 0 && gap <= releaseReadSpan(p.read)
	for id, w := range old.Jobs {
		if w.Since.After(at) { // the clock was set back
			w.Since = at
			old.Jobs[id] = w
		}
	}
	busy, err := s.releaseBusy(ctx, p)
	if err != nil {
		return err
	}
	for _, j := range p.queued {
		if j.Unseen || !s.releaseJob(j.Labels, p.queue.workflow[j.ID], p.queue.event[j.ID]) || !provider.AsksSelfHosted(j.Labels, settings.ProviderRules) {
			continue
		}
		w, known := old.Jobs[j.ID]
		switch {
		case w.Raised:
			w.Unseen = false
		case at.Sub(j.CreatedAt) > attnQueueWaitCrit:
			continue // queue_rising tells of it from here on, and nothing tells of a job twice
		case busy(j):
			continue
		case !known || !unbroken:
			w = releaseWait{Repo: j.Repo, Labels: j.Labels, Since: at}
		default: // two reads far apart alone never make up the wait
			w.Waited += min(gap, store.QueueDisplayStaleAfter)
		}
		w.Raised = w.Raised || w.Waited >= attnReleaseWait
		next.Jobs[j.ID] = w
	}
	for id, w := range old.Jobs {
		if _, seen := next.Jobs[id]; seen || !w.Raised || at.Sub(w.Since) > waitingHorizon || !store.JobWatched(settings.WatchedRepos, w.Repo) {
			continue
		}
		// It ended or started, or this read didn't get to it.
		jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{ID: id, IncludeSkipped: true})
		if err != nil {
			s.Log.Warn("could not read a release job that waited", "err", err)
		}
		if w.Unseen = true; err != nil || len(jobs) > 0 && jobs[0].Status == "queued" {
			next.Jobs[id] = w
		}
	}
	return s.Store.PutState(ctx, releaseWaitsKey, next)
}

// releaseBusy says whether an online runner with all labels of a job is busy, so
// that the job waits its turn. The agents say it of their runners, also when a
// machine is off and GitHub still shows its job as running. A runner without an
// agent is known by the job it runs, because GitHub's list of runners can be an
// hour old.
func (s *Server) releaseBusy(ctx context.Context, p waitPicture) (func(routing.Job) bool, error) {
	busy := map[string]bool{}
	for _, g := range p.now.Groups {
		busy[routing.GroupKey(g.Repo, g.Labels)] = g.EligibleBusy+g.PossibleBusy-g.PossibleLabelsUnknownBusy > 0
	}
	running, err := s.Store.QueryJobs(ctx, store.JobQuery{From: p.queueAt.Add(-waitingHorizon), To: s.Now(), Status: "in_progress"})
	if err != nil {
		return nil, err
	}
	running = slices.DeleteFunc(running, func(r store.JobRecord) bool {
		return r.Unconfirmed || r.RanOn != api.RanOnOwnNoAgent
	})
	owner := func(repo string) string { o, _, _ := strings.Cut(strings.ToLower(repo), "/"); return o }
	return func(j routing.Job) bool {
		return busy[jobGroup(j)] || slices.ContainsFunc(running, func(r store.JobRecord) bool {
			fits, _ := routing.Match(r.Labels, j.Labels)
			return fits && owner(r.Repo) == owner(j.Repo)
		})
	}, nil
}

// attentionRelease adds an item for each release job that waited for too long and
// for each that failed before its first step. read: somebody is meant to read GitHub.
func (s *Server) attentionRelease(ctx context.Context, now time.Time, q *api.QueueRead, rules []api.ProviderRule, read bool, fresh func(string, *time.Time), add func(mcp.AttentionItem)) error {
	item := func(kind, severity string, id int64, repo string, labels []string, since time.Time, summary string) mcp.AttentionItem {
		job := strconv.FormatInt(id, 10)
		return mcp.AttentionItem{ID: kind + ":" + job, Kind: kind, Severity: severity, Subject: mcp.Subject{Repo: mcp.Clean(repo), Labels: cleanLabels(labels)},
			Since: mcp.TimePtr(&since), Summary: summary, Evidence: mcp.Evidence{Jobs: ptr(1), RunnersAffected: 1},
			Next: mcp.Next{Tool: "get_job", Args: map[string]string{"job_id": job}}}
	}
	var waits releaseWaits
	if _, err := s.Store.GetState(ctx, releaseWaitsKey, &waits); err != nil {
		return err
	}
	if !waits.At.IsZero() {
		fresh(mcp.KindReleaseJobWaiting, &waits.At)
	}
	stale := store.ReadTooOld(waits.At, now, releaseReadSpan(q))
	if stale && read {
		unjudged(ctx, mcp.KindReleaseJobWaiting, "")
	}
	for id, w := range waits.Jobs {
		if !w.Raised || stale || !read { // unread for good: it ends, and isn't listed from old data
			continue
		}
		it := item(mcp.KindReleaseJobWaiting, mcp.SeverityCritical, id, w.Repo, w.Labels, w.Since,
			fmt.Sprintf("A release job has waited %s in the queue since no runner for it was seen busy.", humanDur(waits.At.Sub(w.Since))))
		if w.Unseen {
			unjudged(ctx, mcp.KindReleaseJobWaiting, it.ID)
			continue
		}
		it.Evidence.WaitS = secondsSince(waits.At, w.Since)
		add(it)
	}

	failed, err := s.Store.SetupFailures(ctx, now.Add(-store.JobSetupKept))
	if err != nil {
		return err
	}
	fresh(mcp.KindReleaseJobRefused, status0(ctx, s))
	for _, f := range failed {
		if !s.releaseJob(f.Labels, f.Workflow, f.Event) || !provider.AsksSelfHosted(f.Labels, rules) {
			continue
		}
		it := item(mcp.KindReleaseJobRefused, mcp.SeverityCritical, f.ID, f.Repo, f.Labels, f.Ended, "A release job failed before its first step, in the one that sets up the runner. The machine may have refused it.")
		if f.Unread {
			it.Severity, it.Summary = mcp.SeverityWarning, "A release job failed and GitHub doesn't give its steps, so it isn't known whether it failed before its first step."
		}
		it.Occurrence = strconv.FormatInt(f.ID, 10)
		add(it)
	}
	return nil
}
