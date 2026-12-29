package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// roomEvidence: what is known of r is complete and fresh enough to rule a
// route in or out.
func roomEvidence(now time.Time, m routeMachine, r routeRunner) bool {
	return r.githubID > 0 && r.scope != "" && !r.hinted && len(r.labels) > 0 && r.unknown == "" &&
		(!m.current || m.row.LastSeenAt != nil && r.snapshotAt == m.row.LastSeenAt.Unix()) &&
		(strings.Contains(r.scope, "/") || recent(now, r.accessAt))
}

// roomRoutes: a negative fit is conclusive for every waiting route. The
// organization list can refresh labels but cannot refresh access, and an
// omitted repo of the same owner is still possible under routing.Access. Only
// a label that the runner lacks rules such a job out: a job needs them all.
func roomRoutes(now time.Time, m routeMachine, demand []scaler.Demand, needs map[string]need, ambiguous map[string]bool) bool {
	for _, r := range m.runners {
		if !roomEvidence(now, m, r) {
			return false
		}
		for _, w := range demand {
			n := needs[w.Requires]
			if ambiguous[w.Requires] || n.repo == "" {
				return false
			}
			if _, possible := routing.Access(r.scope, r.repos, n.repo); possible {
				if fit, _ := routing.Fits(r.labels, false, n.labels); fit != routing.FitNo {
					return false
				}
			}
		}
	}
	return len(m.runners) > 0
}

// roomServes are the waiting routes that m surely serves once it is on. Only
// the route of the job that needs the room is asked about.
func roomServes(now time.Time, m routeMachine, demand []scaler.Demand, needs map[string]need, ambiguous map[string]bool) map[string]bool {
	out := map[string]bool{}
	for _, r := range m.runners {
		if r.stopped || !roomEvidence(now, m, r) {
			continue
		}
		for _, w := range demand {
			if n := needs[w.Requires]; n.repo != "" && !ambiguous[w.Requires] && n.meets(r.routing(m.row.ID)) {
				out[w.Requires] = true
			}
		}
	}
	return out
}

// ruledOutReads is the most that one stop asks GitHub about repositories whose
// waiting jobs only their labels ruled out: the listings of
// github.ListsBeforeStop each, and one read for every active run, more for a
// listing of several pages. With three lists 10 repositories fit. A stop that
// would need more is not sent.
const ruledOutReads = 30

var errRuledOutReads = errors.New("too much to read about jobs that only their labels rule out")

// possibleRepos are the repos with a waiting job that r might serve, as far as
// access goes. They are not among listenerRepos.
func possibleRepos(r routeRunner, queued []routing.Job) (out []string) {
	for _, j := range queued {
		if repo := strings.ToLower(j.Repo); !routing.Hosted(j.Labels) && !slices.Contains(out, repo) {
			if _, possible := routing.Access(r.scope, r.repos, repo); possible {
				out = append(out, repo)
			}
		}
	}
	return out
}

// readRuledOut adds the active jobs of the possible repos to jobs. A job there
// that fits must refuse the stop as one in a repo with proven access does.
func (s *Server) readRuledOut(ctx context.Context, client *github.Client, id string, jobs stopJobs) error {
	p, err := s.waitingPicture(ctx, s.Now())
	if err != nil {
		return err
	}
	var repos []string
	for _, m := range p.machines {
		if m.row.ID != id {
			continue
		}
		for _, r := range m.runners {
			for _, repo := range possibleRepos(r, p.queued) {
				if _, read := jobs[repo]; !read && !slices.Contains(repos, repo) {
					repos = append(repos, repo)
				}
			}
		}
	}
	if len(repos) == 0 {
		return nil
	}
	if len(github.ListsBeforeStop)*len(repos) > ruledOutReads {
		return errRuledOutReads
	}
	more, err := s.readStopJobs(ctx, limitedClient(client, ruledOutReads, errRuledOutReads), repos, ruledOutReads)
	maps.Copy(jobs, more)
	return err
}

// limitedClient is client for most requests, with all its copies together. After
// those every request fails with err.
func limitedClient(client *github.Client, most int64, err error) *github.Client {
	var asked atomic.Int64
	limited, before := *client, client.BeforeRequest
	limited.BeforeRequest = func(ctx context.Context, path string) error {
		if asked.Add(1) > most {
			return err
		}
		if before == nil {
			return nil
		}
		return before(ctx, path)
	}
	return &limited
}

// A cap stop has one waiting job, unlike a normal stop. Its ID is evidence
// to check, never an assignment or a promise that it will still be waiting.
func roomStop(row *api.ScalerAction) bool {
	return row.Action == "stop" && len(row.Demand) > 0
}

func (s *Server) roomJob(ctx context.Context, client *github.Client, row *api.ScalerAction, jobs stopJobs) error {
	repo, _, ok := strings.Cut(row.Requires, ": ")
	if !ok || len(row.Demand) != 1 || !slices.Contains([]string{scaler.MaxOn, scaler.MaxUSD}, row.Detail) {
		return errNewRun
	}
	id, err := strconv.ParseInt(row.Demand[0], 10, 64)
	if err != nil || id <= 0 {
		return errNewRun
	}
	// The trigger can belong to a repository this machine cannot serve.
	// If we did see it, even an assignment elsewhere breaks the deadlock.
	for _, j := range jobs[repo] {
		if j.ID == id && (j.Status != "queued" || j.RunnerID != nil && *j.RunnerID != 0 ||
			j.RunnerName != "" || newNeed(repo, j.Labels).String() != row.Requires) {
			return errNewRun
		}
	}
	state, _, err := s.jobWaits(ctx, client, repo, id, row.Requires)
	if err == nil && state != jobReady {
		return errNewRun
	}
	return err
}
