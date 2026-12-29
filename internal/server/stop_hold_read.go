package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// What a hold before a stop is judged by (SPEC.md §3.10 "The hold before a
// stop"): GitHub's runner lists, the repositories that may use the runners, and
// every job there that could still reach one, or ended without a runner since.

const (
	// holdReads is the most requests of one read, whatever they cost: an answer
	// that did not change counts for nothing in the hour (fastSpare), so that alone
	// would not end the read of a long queue.
	holdReads = 300
	// holdSlack is how far GitHub's clock may be from ours: what happened so long
	// before a hold was asked for counts as since.
	holdSlack = time.Minute
)

// holdWhy is why a machine is not held yet, or no longer. As an error it is why
// a read is not whole.
type holdWhy struct{ Why, Detail string }

func (w holdWhy) Error() string { return strings.TrimSpace(w.Why + " " + w.Detail) }

// heldMachine is a machine with a hold that is not over, or one that is to be
// held now: then ID is 0, and the read has yet to say its runners' labels.
type heldMachine struct {
	store.ScalerHold
	agent []routeRunner // what its agent reports
}

// holdRun is a run with every job of it, as one read saw them.
type holdRun struct {
	github.Run
	jobs []github.Job
}

// done: the run is over, and so is every job that it will have, so nothing of it
// is read again unless it is started once more. GitHub can show a run as over
// before it lists its jobs.
func (r holdRun) done(now time.Time) bool {
	open := r.Run
	open.Status = "in_progress" // what is over counts as read there
	return r.Conclusion == runGone || r.Status == "completed" && !store.RunWithoutJobs(open, r.jobs, now) &&
		!slices.ContainsFunc(r.jobs, func(j github.Job) bool { return j.Status != "completed" })
}

// holdRead is one read, for all held machines together. What GitHub did not give
// whole is in failed, by scope, group or repository, and proves nothing.
type holdRead struct {
	began, jobsBegan, ended time.Time

	runners map[string][]runnerNow       // by scope
	access  map[string][]string          // by group: the repositories that may use it
	runs    map[string]map[int64]holdRun // by repository
	open    map[string]int               // by repository: the runs that are not over
	failed  map[string]holdWhy
	most    int  // the requests that a last look could ever get (mostOfLook)
	cut     bool // it ended before everything was asked: too many requests, or no time
	waits   bool // it was for a hold that waits for its proof too
}

// lookSize is what the last look before the stop of a machine takes: need requests or
// more, while it could never get more than most, for so many repositories and open
// runs. It leaves out what could not be read, and the runner lists: another read can
// share those.
type lookSize struct{ need, most, repos, runs int }

// tooBig: that look can't be made, not even with the whole hour to itself.
func (z lookSize) tooBig() bool { return z.need > z.most }

// String is the detail of holdTooBig and holdTooSlow.
func (z lookSize) String() string {
	return fmt.Sprintf("%d/%d/%d/%d", z.need, z.most, z.repos, z.runs)
}

// readLookSize is the detail as numbers, ok false for anything else.
func readLookSize(detail string) (z lookSize, ok bool) {
	n, err := fmt.Sscanf(detail, "%d/%d/%d/%d", &z.need, &z.most, &z.repos, &z.runs)
	return z, err == nil && n == 4
}

// lookSize is that of m by what r read. It goes by nothing older, so a machine whose
// repositories or open runs got fewer is held after all.
func (r *holdRead) lookSize(m heldMachine) lookSize {
	groups, repos := map[string]bool{}, map[string]bool{}
	for _, l := range m.Roster {
		if g := m.group(r, l); g != "" && !strings.Contains(l.Scope, "/") {
			groups[g], groups[strings.ToLower(l.Scope)] = true, true // whom it admits, and the list of them all
		}
		for _, repo := range m.access(r, l) {
			repos[repo] = true
		}
	}
	z := lookSize{most: r.most, repos: len(repos)}
	for repo := range repos {
		z.runs += r.open[repo] // the jobs of each are read
	}
	z.need = len(groups) + z.repos*(len(github.ListsForHold)+1) + z.runs
	return z
}

// reposFor are the repositories whose jobs are read for the machines: those that may
// use their runners. A machine that is yet to be held and whose last look would be too
// big adds none: it isn't held, and others need the requests.
func (r *holdRead) reposFor(machines []heldMachine) map[string]bool {
	used := map[string]bool{}
	for _, m := range machines {
		if m.ID == 0 && r.lookSize(m).tooBig() {
			continue
		}
		for _, l := range m.Roster {
			for _, repo := range m.access(r, l) {
				used[repo] = true
			}
		}
	}
	return used
}

// isRunner: a is l as its machine's agent reports it.
func isRunner(l scaler.Listener, a routeRunner) bool {
	return strings.EqualFold(l.Scope, a.scope) && (l.ID != 0 && l.ID == a.githubID || (l.ID == 0 || a.githubID == 0) && strings.EqualFold(l.Name, a.name))
}

// runner is l as GitHub lists it: by its id or, without one, by a name that only
// one runner there has.
func (r *holdRead) runner(l scaler.Listener) (found runnerNow, ok bool) {
	for _, n := range r.runners[strings.ToLower(l.Scope)] {
		if l.ID != 0 && n.id == l.ID {
			return n, true
		}
		if l.ID == 0 && strings.EqualFold(n.name, l.Name) {
			if ok {
				return runnerNow{}, false
			}
			found, ok = n, true
		}
	}
	return found, ok
}

// group is the runner group of an organization's runner, "" when nobody says it:
// GitHub's list need not, and then the last full sync does.
func (m heldMachine) group(r *holdRead, l scaler.Listener) string {
	if n, _ := r.runner(l); n.group != 0 {
		return runnerGroupKey(strings.ToLower(l.Scope), n.group)
	}
	for _, a := range m.agent {
		if isRunner(l, a) {
			return a.group
		}
	}
	return ""
}

// access is which repositories may use l, nil when that is not known.
func (m heldMachine) access(r *holdRead, l scaler.Listener) []string {
	if scope := strings.ToLower(l.Scope); strings.Contains(scope, "/") {
		return []string{scope}
	}
	return r.access[m.group(r, l)]
}

// holdBatch reads keys, several at a time. What fails is noted and does not keep
// the others from being read.
type holdBatch func(keys []string, read func(ctx context.Context, c *github.Client, i int) error)

var (
	// errNoSpare is why a read for the holds is not whole although GitHub did not fail.
	errNoSpare = fmt.Errorf("the queue read and starts can need all the requests that are left: %w", holdWhy{refusedTooMuch, ""})
	// errNoTime: it was not asked for before the read ended, or not answered.
	errNoTime = errors.New("there was no time left for it")
)

// spareForHolds returns the check of each request of one read for the holds: errNoSpare
// while none can be spared (fastSpare), by the settings of now. key is that of the budget
// it goes by, and most how many requests a last look could ever get.
func (s *Server) spareForHolds(ctx context.Context) (spare spareCheck, key string, most int) {
	settings, err := s.Store.Settings(ctx)
	cred, err1 := s.pollingCredential(ctx)
	limit, err2 := s.hourlyLimit(ctx, cred)
	if err := errors.Join(err, err1, err2); err != nil {
		return func(githubBudget, time.Time) error { return err }, "", holdReads // nobody knows
	}
	limit = cred.queueLimit(limit)
	perRead, interval := cred.queuePerRead(settings, limit), time.Duration(cred.queueIntervalS(settings.QueueIntervalS))*time.Second
	left := func(b githubBudget, now time.Time) int {
		return b.fastSpare(now, limit, cred.queueFloor(), perRead, interval)
	}
	return func(b githubBudget, now time.Time) error {
		if left(b, now) <= 0 {
			return errNoSpare
		}
		return nil
	}, cred.BudgetKey, mostOfLook(left)
}

// mostOfLook is how many requests a last look could get if nothing else had been asked in
// the last hour, wherever in a minute it begins. left is what can be spared. The most can
// be at the very end of a minute: the fewest reads of the queue have to fit in until its
// requests count no more. And the look has time to go on into the next minute. There one
// read less may have to fit in until those first requests count no more, so what that one
// would have taken can be spared too.
func mostOfLook(left func(githubBudget, time.Time) int) int {
	next := time.Unix(60, 0) // any full minute
	first := max(0, left(githubBudget{}, next.Add(-1)))
	b := githubBudget{FastMinutes: map[int64]int{0: first}}
	return min(holdReads, first+max(0, left(b, next.Add(holdLookTime-1))))
}

// readHolds reads for all machines at once, so that five holds cost what one
// does. before is each repository as the last read saw it: a run that was not
// done then and is on no list any more is looked up by its id, and so is an open
// job, for it may have ended without ever having had a runner. It makes only
// requests that can be spared, but the runner lists that close a hold are read in
// any case: its machine waits for them.
func (s *Server) readHolds(ctx context.Context, client *github.Client, parallel int, machines []heldMachine, before map[string]map[int64]holdRun) *holdRead {
	client = limitedClient(client, holdReads, holdWhy{refusedTooMuch, ""})
	spare, key, most := s.spareForHolds(ctx)
	careful := *client
	careful.BeforeRequest = func(ctx context.Context, path string) error {
		return client.BeforeRequest(context.WithValue(ctx, spareKey{}, spare), path)
	}
	r := &holdRead{began: s.Now(), runners: map[string][]runnerNow{}, access: map[string][]string{}, runs: map[string]map[int64]holdRun{}, open: map[string]int{}, failed: map[string]holdWhy{}, most: most}
	slots := make(chan struct{}, parallel)
	each := func(keys []string, read func(context.Context, *github.Client, int) error) {
		errs := slices.Repeat([]error{errNoTime}, len(keys)) // until it was read
		_ = stopBatch(ctx, slots, &careful, len(keys), func(ctx context.Context, c *github.Client, i int) error {
			if errs[i] = read(ctx, c, i); errs[i] != nil && ctx.Err() != nil {
				errs[i] = errNoTime // the client only says that the request failed
			}
			return nil
		})
		late := errors.Is(ctx.Err(), context.DeadlineExceeded)
		for i, err := range errs {
			if err != nil {
				why := holdWhy{holdReadFailed, keys[i]}
				if late && errors.Is(err, errNoTime) && strings.Contains(keys[i], "/") {
					why.Why = holdTooSlow // for all the repositories together
				}
				errors.As(err, &why)
				r.failed[keys[i]] = why
				s.Log.Warn("GitHub could not be read whole for a hold", "of", keys[i], "err", err)
			}
		}
	}

	scopes, groups := map[string]bool{}, map[string]bool{}
	for _, m := range machines {
		for _, l := range m.Roster {
			scope := strings.ToLower(l.Scope)
			scopes[scope] = scopes[scope] || m.Phase == store.HoldRelease
		}
	}
	delete(scopes, "") // nobody knows where that one is registered
	keys := slices.Sorted(maps.Keys(scopes))
	lists := make([]*sharedList, len(keys))
	each(keys, func(ctx context.Context, _ *github.Client, i int) error {
		if !scopes[keys[i]] { // it closes no hold
			b, err := s.readGitHubBudget(ctx, key)
			if err = cmp.Or(err, spare(b, s.Now())); err != nil {
				return err
			}
		}
		// Decisions go by it too, and a start may share it: once begun it is read.
		lists[i] = s.sharedList(client, keys[i], r.began, true)
		select {
		case <-lists[i].done:
			return lists[i].err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	for i, scope := range keys {
		if _, failed := r.failed[scope]; !failed {
			r.runners[scope] = lists[i].runners
		}
	}

	// To let a machine go its labels say enough.
	machines = slices.DeleteFunc(slices.Clone(machines), func(m heldMachine) bool { return m.Phase == store.HoldRelease })
	from := r.began
	for _, m := range machines {
		if m.Since.Before(from) {
			from = m.Since
		}
		for _, l := range m.Roster {
			if g := m.group(r, l); g != "" && !strings.Contains(l.Scope, "/") {
				groups[g] = true
			}
		}
	}
	r.readGroups(slices.Sorted(maps.Keys(groups)), each)

	r.jobsBegan = s.Now()
	repos := slices.Sorted(maps.Keys(r.reposFor(machines)))
	from = from.Add(-holdSlack).Truncate(time.Minute) // the same for a hold's life, so that its list can come from the cache
	listed := make([][]github.Run, len(repos))
	each(repos, func(ctx context.Context, c *github.Client, i int) (err error) {
		listed[i], err = runsForHold(ctx, c, repos[i], from, r.jobsBegan, before[repos[i]])
		return err
	})
	for i, repo := range repos {
		for _, run := range listed[i] {
			if run.Status != "completed" {
				r.open[repo]++
			}
		}
	}
	used := r.reposFor(machines) // fewer, once the open runs make a last look too big
	var work []holdRun
	keys = nil
	for i, repo := range repos {
		if _, failed := r.failed[repo]; failed || !used[repo] {
			continue
		}
		r.runs[repo] = map[int64]holdRun{}
		for _, run := range listed[i] {
			if b, known := before[repo][run.ID]; known && run.Status == "completed" && b.done(r.jobsBegan) && !b.Older(run) {
				r.runs[repo][run.ID] = b
				continue
			}
			work, keys = append(work, holdRun{Run: run}), append(keys, repo)
		}
	}
	each(keys, func(ctx context.Context, c *github.Client, i int) (err error) {
		work[i].jobs, err = jobsForHold(ctx, c, keys[i], work[i].Run, before[keys[i]][work[i].ID])
		return err
	})
	for i, w := range work {
		r.runs[keys[i]][w.ID] = w
	}
	r.ended = s.Now()
	return r
}

// readGroups reads which repositories may use the runner groups.
func (r *holdRead) readGroups(keys []string, each holdBatch) {
	owners := map[string]bool{}
	owner := func(key string) string {
		org, _, _ := strings.Cut(key, ":")
		return org
	}
	for _, key := range keys {
		owners[owner(key)] = true
	}
	orgs := slices.Sorted(maps.Keys(owners))
	groups := make([][]github.OrgRunnerGroup, len(orgs))
	each(orgs, func(ctx context.Context, c *github.Client, i int) (err error) {
		groups[i], err = c.OrgRunnerGroups(ctx, orgs[i])
		return err
	})
	repos := make([][]string, len(keys))
	each(keys, func(ctx context.Context, c *github.Client, i int) (err error) {
		org := owner(keys[i])
		if why, failed := r.failed[org]; failed {
			return why
		}
		for _, g := range groups[slices.Index(orgs, org)] {
			if runnerGroupKey(org, g.ID) != keys[i] {
				continue
			}
			// "all" and "private" let every repository of the organization in, also
			// one that is created later. A group of the enterprise can have others.
			if g.Visibility != "selected" || g.Inherited == nil || *g.Inherited {
				return holdWhy{holdGroupOpen, g.Name}
			}
			repos[i], err = c.RunnerGroupRepos(ctx, org, g.ID)
			return err
		}
		return errors.New("GitHub does not list the runner group")
	})
	for i, key := range keys {
		if _, failed := r.failed[key]; failed {
			continue
		}
		access := []string{}
		for _, repo := range repos[i] {
			access = append(access, strings.ToLower(repo))
		}
		slices.Sort(access)
		r.access[key] = access
	}
}

// runGone is the conclusion of a run that GitHub no longer has.
const runGone = "gone"

// runsForHold is every run of repo that can still give a job to a runner, each
// created since from, and those of before that were not done and are on no list now.
func runsForHold(ctx context.Context, c *github.Client, repo string, from, now time.Time, before map[int64]holdRun) ([]github.Run, error) {
	runs, err := c.RunsForHold(ctx, repo, from, from.Add(time.Hour))
	if err != nil {
		return nil, err
	}
	for id, b := range before {
		if b.done(now) || slices.ContainsFunc(runs, func(r github.Run) bool { return r.ID == id }) {
			continue
		}
		run, err := c.Run(ctx, repo, id)
		if notThere(err) { // deleted since, and its jobs with it
			run, err = b.Run, nil
			run.Status, run.Conclusion = "completed", runGone
		}
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// jobsForHold is every job of the run. One that before has open and GitHub no
// longer lists is looked up by its id; without an answer it ended with no runner.
func jobsForHold(ctx context.Context, c *github.Client, repo string, run github.Run, before holdRun) ([]github.Job, error) {
	if run.Conclusion == runGone {
		return nil, nil // it is judged without them
	}
	jobs, err := c.EveryJob(ctx, repo, run.ID)
	if err != nil {
		return nil, err
	}
	for _, j := range before.jobs {
		if j.Status == "completed" || slices.ContainsFunc(jobs, func(x github.Job) bool { return x.ID == j.ID }) {
			continue
		}
		now, err := c.WaitingJob(ctx, repo, j.ID)
		switch {
		case notThere(err):
			j.Status, j.Conclusion, j.Completed = "completed", "", nil
		case err != nil:
			return nil, err
		default:
			j.Status, j.RunnerID, j.RunnerName, j.Labels = now.Status, now.RunnerID, now.RunnerName, now.Labels
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// notThere: GitHub has no such run or job.
func notThere(err error) bool {
	var e *github.HTTPError
	return errors.As(err, &e) && e.Status == 404
}
