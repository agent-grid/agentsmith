package burst

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Sample is what one evaluation is asked, for one queue sample.
type Sample struct {
	At time.Time // the queue sample; a time that was evaluated already is skipped
	// SyncedAt is when the last successful GitHub sync began. Overdue and Ran
	// are what it found.
	SyncedAt time.Time
	// Wanted is the VMs the backlog needs, oldest need first.
	Wanted  []StartSpec
	Overdue []Pool      // the pools with an overdue job
	Ran     []RunnerRef // the runners that jobs name, at least since the oldest VM not judged
}

// RunnerRef is a runner that a job names. The id alone is not enough: nobody
// says that GitHub never uses one in two organizations.
type RunnerRef struct {
	Org string
	ID  int64
}

// Evaluation is what one evaluation did.
type Evaluation struct {
	// Skipped: another one is going on, or this sample was evaluated already.
	// Nothing was looked at.
	Skipped bool
	// Started is every VM that was written down, whatever became of it since:
	// its state and EndReason say so.
	Started []Row
	Held    []Held // the others, in the order of Wanted
	// Failed is the VMs that this one judged to be failures, each once.
	Failed []Row
}

// Held is a wanted VM that was not started, and why.
type Held struct {
	Spec   StartSpec
	Reason string // a Held* code
}

// Evaluate judges the VMs that ended, and starts those of s.Wanted that the
// caps, the pools' waits and the pause allow. It is called for every queue
// sample, in every mode, also when nothing is wanted: only it judges.
func (e *Engine) Evaluate(ctx context.Context, s Sample) (out Evaluation, err error) {
	if !e.evaluating.TryLock() {
		return Evaluation{Skipped: true}, nil
	}
	defer e.evaluating.Unlock()
	if !s.At.After(e.evaluated) {
		return Evaluation{Skipped: true}, e.notAhead(e.evaluated)
	}
	e.evaluated = s.At
	defer func() { err = errors.Join(err, e.storePause(ctx)) }()

	rows, err := e.Ledger.BurstVMsSince(ctx, e.Now().Add(-capWindow))
	if err != nil {
		return Evaluation{Held: holdAll(s.Wanted, HeldUnknown)}, err
	}
	// The memory of samples ends with the process. A VM made since this one
	// says the same, and the sample does not know of it.
	for _, r := range rows {
		if !r.CreatedAt.Before(s.At.Truncate(time.Second)) {
			return Evaluation{Skipped: true}, e.notAhead(r.CreatedAt)
		}
	}

	out.Failed, err = e.judge(ctx, s)
	errs := []error{err}
	// What one start was refused for holds the others of its organization (the
	// count) or pool (the group) too: they are not asked about again.
	refusals := map[string]string{}
	for i, spec := range s.Wanted {
		// Read again for each: a start takes minutes.
		reason, err := e.held(ctx, spec, len(out.Started))
		if err != nil {
			out.Held = append(out.Held, holdAll(s.Wanted[i:], reason)...)
			errs = append(errs, err)
			break
		}
		org, pool := strings.ToLower(spec.Org), Pool{spec.Org, spec.Group, spec.Labels}.Key()
		if reason == "" {
			reason = cmp.Or(refusals[org], refusals[pool])
		}
		if reason == "" {
			row, err := e.Start(ctx, spec)
			if !errors.Is(err, ErrGitHubReserve) { // that one is no fault
				errs = append(errs, err)
			}
			if row.ID != "" {
				out.Started = append(out.Started, row)
				continue
			}
			reason = HeldUnknown
			var no refused
			if errors.As(err, &no) {
				reason = no.reason
				switch reason {
				case HeldReserve:
					refusals[org] = reason
				case HeldGroupOpen, HeldUnknown:
					refusals[pool] = reason
				}
			}
			if now, _ := e.held(ctx, spec, len(out.Started)); now != "" {
				reason = now // paused or turned off just then
			}
		}
		out.Held = append(out.Held, Held{spec, reason})
	}
	return out, errors.Join(errs...)
}

// ErrClock: the last VM or sample is dated in the future, so the clock was set
// back. Until it is past that time no sample is evaluated.
var ErrClock = errors.New("the clock was set back: nothing is evaluated until it passes the last VM or sample")

func (e *Engine) notAhead(t time.Time) error {
	if t.After(e.Now()) {
		return ErrClock
	}
	return nil
}

func holdAll(specs []StartSpec, reason string) []Held {
	var out []Held
	for _, spec := range specs {
		out = append(out, Held{spec, reason})
	}
	return out
}

// held is why spec may not start now, or "". With an error it may not either.
func (e *Engine) held(ctx context.Context, spec StartSpec, started int) (string, error) {
	p, err := e.PauseState(ctx)
	if err != nil {
		return HeldPaused, err
	}
	c, err := e.Control(ctx)
	if err != nil {
		return HeldUnknown, err
	}
	pool := Pool{spec.Org, spec.Group, spec.Labels}
	s := standing{now: e.Now(), control: control{c, p.Paused()}, started: started}
	if s.rows, err = e.Ledger.BurstVMsSince(ctx, s.now.Add(-capWindow)); err != nil {
		return HeldUnknown, err
	}
	unjudged, err := e.Ledger.UnjudgedBurstVMs(ctx)
	if err != nil {
		return HeldUnknown, err
	}
	s.unjudged = slices.ContainsFunc(unjudged, func(r Row) bool { return r.Pool().Key() == pool.Key() })
	if s.judged, err = e.judged(ctx, pool, p); err != nil {
		return HeldUnknown, err
	}
	return guard(s), nil
}

// judged is what backoff needs of a pool. A job that ran longer ago than the
// longest wait ends the history: nothing before it still counts.
func (e *Engine) judged(ctx context.Context, pool Pool, p Pause) ([]Row, error) {
	return e.Ledger.JudgedBurstVMs(ctx, pool, p.ResumedAt, e.Now().Add(-laterWait))
}

// judge gives every VM that ended before the last sync its outcome, once.
func (e *Engine) judge(ctx context.Context, s Sample) (failed []Row, _ error) {
	rows, err := e.Ledger.UnjudgedBurstVMs(ctx)
	if err != nil {
		return nil, err
	}
	overdue, ran := map[string]bool{}, map[RunnerRef]bool{}
	for _, p := range s.Overdue {
		overdue[p.Key()] = true
	}
	ref := func(org string, id int64) RunnerRef { return RunnerRef{strings.ToLower(org), id} }
	for _, r := range s.Ran {
		ran[ref(r.Org, r.ID)] = true
	}
	now := e.Now().Truncate(time.Second) // as it is stored
	var ended []Row
	for _, r := range rows {
		// Rows hold whole seconds, so the sync's second must be a later one.
		if !s.SyncedAt.Truncate(time.Second).After(r.StateAt) {
			continue
		}
		r.JudgedAt = now
		r.Outcome = outcomeOf(r, r.RunnerID != 0 && ran[ref(r.Org, r.RunnerID)], overdue[r.Pool().Key()])
		ended = append(ended, r)
	}
	slices.SortStableFunc(ended, ranFirst)
	var errs []error
	for _, r := range ended {
		if r.Outcome == OutcomeFailed {
			// The pause first. Without it the VM stays unjudged, its pool waits,
			// and the next evaluation tries again, after a restart too.
			if err := e.pauseAtLimit(ctx, r); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := e.Ledger.JudgeBurstVM(ctx, r.ID, r.Outcome, r.JudgedAt); err != nil {
			errs = append(errs, err)
		} else if r.Outcome == OutcomeFailed {
			failed = append(failed, r)
		}
	}
	return failed, errors.Join(errs...)
}

// pauseAtLimit pauses burst if r, about to be judged a failure, is its pool's
// third in a row.
func (e *Engine) pauseAtLimit(ctx context.Context, r Row) error {
	p, err := e.PauseState(ctx)
	if err != nil {
		return err
	}
	pool := r.Pool()
	judged, err := e.judged(ctx, pool, p)
	if err != nil {
		return err
	}
	if n, _ := backoff(append(judged, r)); n < maxFailures {
		return nil
	}
	return e.pause(ctx, Pause{At: r.JudgedAt, Reason: PauseFailures, Pool: &pool})
}
