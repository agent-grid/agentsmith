package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A group can grant selected repositories only. Never fan out to the
// entire organization when one machine is due for a stop.
func listenerRepos(r routeRunner) []string {
	if strings.Contains(r.scope, "/") {
		return []string{strings.ToLower(r.scope)}
	}
	return r.repos
}

type stopJobs map[string][]github.Job

func slowStopTimes(last, next scalerLast, set api.ScalerSettings) map[string]time.Time {
	var out map[string]time.Time
	for _, r := range next.Refusals {
		if r.Action != "stop" || r.Reason != refusedGitHub || r.Detail != "slow" {
			continue
		}
		if !slices.ContainsFunc(set.Machines, func(m api.ScalerMachine) bool {
			return m.MachineID == r.MachineID && m.LinuxWakeLabels != nil
		}) {
			continue
		}
		if out == nil {
			out = map[string]time.Time{}
		}
		since := last.SlowStops[r.MachineID]
		if since.IsZero() || since.After(next.At) {
			since = next.At
		}
		out[r.MachineID] = since
	}
	return out
}

// All restricted stops share a pause. After the deadline only one may
// probe, even if several machines are due on the same tick.
type stopPause struct {
	until   time.Time
	probing bool
}

func (s *Server) beginStopCheck() bool {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	p := &s.scaler.stopPause
	if p.probing || s.Now().Before(p.until) {
		return false
	}
	p.probing = !p.until.IsZero()
	return true
}

func (s *Server) finishStopCheck(slow bool) {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	p := &s.scaler.stopPause
	if slow && p.until.IsZero() {
		p.until = s.Now().Add(5 * time.Minute)
	} else if p.probing {
		*p = stopPause{}
		if slow {
			p.until = s.Now().Add(10 * time.Minute)
		}
	}
}

// Limit all simultaneous stop checks together, by slots. Each worker owns a
// client (Remaining changes after each response) but uses the same request
// budget. Wait for every worker even on error. Runner reads must come strictly
// last.
func stopBatch(ctx context.Context, slots chan struct{}, client *github.Client, count int, read func(context.Context, *github.Client, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for i := range count {
		select {
		case <-ctx.Done():
			wg.Wait()
			return context.Cause(ctx)
		case slots <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-slots }()
			own := *client
			if ctx.Err() == nil {
				if err := read(ctx, &own, i); err != nil {
					cancel(err)
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

var errNewRun = errors.New("new run without jobs")

func (s *Server) jobsBeforeStop(ctx context.Context, client *github.Client, id string) (stopJobs, error) {
	machines, _, err := s.loadFleet(ctx, nil)
	if err != nil {
		return nil, err
	}
	var repos []string
	for _, m := range machines {
		if m.row.ID != id {
			continue
		}
		for _, r := range m.runners {
			for _, repo := range listenerRepos(r) {
				if !slices.Contains(repos, repo) {
					repos = append(repos, repo)
				}
			}
		}
	}
	return s.readStopJobs(ctx, client, repos, 0)
}

// readStopJobs reads the active jobs of repos. With most set, it gives up
// before the first job when the runs alone show that this many requests are
// not enough.
func (s *Server) readStopJobs(ctx context.Context, client *github.Client, repos []string, most int) (stopJobs, error) {
	listed := make([][]github.Run, len(repos))
	err := stopBatch(ctx, s.scaler.jobReads, client, len(repos), func(ctx context.Context, c *github.Client, i int) error {
		runs, err := c.RunsBeforeStop(ctx, repos[i])
		listed[i] = runs
		return err
	})
	if err != nil {
		return nil, err
	}
	type runJobs struct {
		repo string
		run  github.Run
		jobs []github.Job
	}
	out := stopJobs{}
	var work []runJobs
	for i, runs := range listed {
		out[repos[i]] = nil
		for _, r := range runs {
			work = append(work, runJobs{repo: repos[i], run: r})
		}
	}
	if most > 0 && len(github.ListsBeforeStop)*len(repos)+len(work) > most {
		return nil, errRuledOutReads
	}
	at := s.Now()
	err = stopBatch(ctx, s.scaler.jobReads, client, len(work), func(ctx context.Context, c *github.Client, i int) error {
		w := &work[i]
		jobs, err := c.JobsBeforeStop(ctx, w.repo, w.run.ID)
		if err == nil && store.RunWithoutJobs(w.run, jobs, at) {
			return errNewRun
		}
		w.jobs = jobs
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, w := range work {
		out[w.repo] = append(out[w.repo], w.jobs...)
	}
	return out, nil
}

// Match assignments against the final runner list, including IDs known
// only by name to the agent. No request is made while the send lock is held.
// A stop that makes room holds the repos of possibleRepos to the same rules.
func (jobs stopJobs) check(id string, p waitPicture, fresh map[string][]runnerNow, check *store.ScalerCheck, room bool) string {
	for _, m := range p.machines {
		if m.row.ID != id {
			continue
		}
		for _, r := range m.runners {
			repos := listenerRepos(r)
			if len(repos) == 0 || slices.ContainsFunc(repos, func(repo string) bool { _, ok := jobs[repo]; return !ok }) {
				return scaler.OffersUnknown
			}
			if room {
				for _, repo := range possibleRepos(r, p.queued) {
					if _, read := jobs[repo]; !read {
						return scaler.WorkWaits // its job came after the reads
					}
				}
				// Every repo that was read counts, also when the job that led
				// there has left the queue since: another one may fit.
				repos = slices.Clone(repos)
				for repo := range jobs {
					if _, possible := routing.Access(r.scope, r.repos, repo); possible {
						repos = append(repos, repo)
					}
				}
			}
			var matched runnerNow
			for _, n := range fresh[strings.ToLower(r.scope)] {
				if strings.EqualFold(n.name, r.name) {
					if matched.id != 0 || n.id <= 0 || r.githubID != 0 && r.githubID != n.id || n.online == r.stopped || n.busy {
						return scaler.BusyUnknown
					}
					matched = n
				}
			}
			if matched.id == 0 {
				return scaler.BusyUnknown
			}
			// r has the labels from before its hold. Those of now count as well.
			check.Listeners = append(check.Listeners, store.StopListener{ID: matched.id, Disabled: r.stopped, Root: r.rootHash, Name: r.name, Repos: repos, Labels: slices.Concat(r.labels, matched.labels)})
		}
	}
	if len(check.Listeners) == 0 {
		return scaler.OffersUnknown
	}
	for repo, active := range jobs {
		for _, j := range active {
			var runner int64
			if j.RunnerID != nil {
				runner = *j.RunnerID
			}
			switch j.Status {
			case "completed":
				continue
			case "waiting", "pending", "requested":
				if runner == 0 && j.RunnerName == "" {
					continue
				}
			case "queued":
			case "in_progress":
				if runner == 0 && j.RunnerName == "" {
					return scaler.BusyUnknown
				}
			default:
				return refusedGitHub
			}
			if check.HoldsStop(repo, runner, j.RunnerName, j.Labels) {
				return scaler.WorkWaits
			}
		}
	}
	return ""
}
