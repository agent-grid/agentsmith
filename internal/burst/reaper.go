package burst

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"
)

// The reaper (SPEC.md §3.8 "Reaper") removes what no live row covers: after a
// crash, a lost answer or a restored database nothing else would. It always
// lists first and reads the rows after. A name found without a live row then
// never gets one, since row ids are random and never used again.

// attentionAfter is how long something may fail before it needs attention.
const attentionAfter = 30 * time.Minute

// orgsFor is how long after its last VM an organization is still looked at.
// GitHub itself removes a single-use runner that stays offline for a day, and
// a token that lost its access must not raise attention for ever.
const orgsFor = 7 * 24 * time.Hour

// Why the reaper deleted something (Removed.Reason).
const (
	ReapNoRow   = "no_row"    // it has no row, or a deleted one
	ReapExpired = "expired"   // a VM past its tag
	ReapEnded   = "row_ended" // a runner whose row is deleting
)

// What a Removed or a Trouble is about.
const (
	KindVM           = "vm"
	KindRunner       = "runner"
	KindVMList       = "vm_list"
	KindVMDelete     = "vm_delete"
	KindRunnerList   = "runner_list"
	KindRunnerDelete = "runner_delete"
	KindSweep        = "sweep" // of network parts and disks
)

// Reaped is what one run did.
type Reaped struct {
	// Skipped: another run is going on, and this one knows nothing. The
	// other fields being empty then does not mean that all is well.
	Skipped bool
	// Deleted is what was deleted, each VM and runner once. A delete that
	// only repeats that of a deleting row is not in it.
	Deleted []Removed
	// Attention is what has failed for attentionAfter and still does.
	Attention []Attention
}

// Removed is one VM or runner that the reaper deleted.
type Removed struct{ Kind, Org, Name, Reason string }

// Trouble is one thing that fails: Kind, and which one.
type Trouble struct{ Kind, Org, Name string }

// Attention is a trouble that has lasted.
type Attention struct {
	Trouble
	Since time.Time
}

// failing is a trouble's memory. It starts anew with the process.
type failing struct {
	since time.Time
	told  bool // the delete was accepted once, and is in a Reaped
}

// Reap runs in every mode, below GitHub's reserve too. orgs are those of the
// pools; the ledger adds the ones it knows. What can't be read or deleted is
// in the error, and stops only what depends on it.
func (e *Engine) Reap(ctx context.Context, orgs []string) (Reaped, error) {
	if !e.reaping.TryLock() {
		return Reaped{Skipped: true}, nil
	}
	defer e.reaping.Unlock()
	if e.failing == nil {
		e.failing = map[Trouble]failing{}
	}
	var out Reaped
	errs := []error{e.reapVMs(ctx, &out)}

	known, err := e.Ledger.BurstOrgs(ctx, e.Now().Add(-orgsFor))
	errs = append(errs, err)
	orgs = slices.Concat(orgs, known)
	slices.Sort(orgs)
	orgs = slices.Compact(orgs)
	for _, org := range orgs {
		errs = append(errs, e.reapRunners(ctx, org, &out))
	}
	if err == nil {
		e.forget(func(t Trouble) bool { return t.Org != "" && !slices.Contains(orgs, t.Org) })
	}

	err = e.cloud().Sweep(ctx, func(ctx context.Context) (map[string]bool, error) {
		rows, err := e.liveByName(ctx)
		live := map[string]bool{}
		for name := range rows {
			live[name] = true
		}
		return live, err
	})
	e.note(Trouble{Kind: KindSweep}, err)
	errs = append(errs, err)

	for t, f := range e.failing {
		if !e.Now().Before(f.since.Add(attentionAfter)) {
			out.Attention = append(out.Attention, Attention{t, f.since})
		}
	}
	slices.SortFunc(out.Attention, func(a, b Attention) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Org, b.Org), cmp.Compare(a.Name, b.Name))
	})
	return out, errors.Join(errs...)
}

func (e *Engine) reapVMs(ctx context.Context, out *Reaped) error {
	list, listErr := e.cloud().List(ctx)
	e.note(Trouble{Kind: KindVMList}, listErr)
	rows, err := e.liveByName(ctx)
	if err != nil {
		return errors.Join(listErr, err)
	}
	trouble := func(name string) Trouble { return Trouble{Kind: KindVMDelete, Name: name} }
	open := map[Trouble]bool{} // deletes that are not finished
	for name, r := range rows {
		if r.State == Deleting && !r.SentAt.IsZero() {
			t := trouble(name)
			open[t] = true
			f := e.failing[t]
			f.since = r.StateAt // known after a restart too
			e.failing[t] = f
		}
	}
	if listErr != nil {
		return listErr
	}
	var errs []error
	for _, vm := range list {
		if _, ok := ParseVMName(e.Install, vm.Name); !ok {
			continue
		}
		r, live := rows[vm.Name]
		reason := ""
		switch {
		case !live:
			reason = ReapNoRow
		case r.State == Deleting: // asked before, and still there
		case !vm.Expires.IsZero() && !e.Now().Before(vm.Expires):
			reason = ReapExpired
		default:
			continue
		}
		t := trouble(vm.Name)
		open[t] = true
		f := e.fail(t)
		if err := e.cloud().Delete(ctx, vm.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		if reason != "" && !f.told {
			out.Deleted = append(out.Deleted, Removed{Kind: KindVM, Name: vm.Name, Reason: reason})
			f.told = true
			e.failing[t] = f
		}
	}
	e.forget(func(t Trouble) bool { return t.Kind == KindVMDelete && !open[t] })
	return errors.Join(errs...)
}

// reapRunners deletes the organization's runners of ended VMs. One that is
// busy stays until its job is over, whatever became of its row.
func (e *Engine) reapRunners(ctx context.Context, org string, out *Reaped) error {
	list, err := e.runners().List(ctx, org)
	e.note(Trouble{Kind: KindRunnerList, Org: org}, err)
	if err != nil {
		return err
	}
	rows, err := e.liveByName(ctx)
	if err != nil {
		return err
	}
	var errs []error
	open := map[Trouble]bool{}
	for _, x := range list {
		r, live := rows[x.Name]
		if _, ok := ParseVMName(e.Install, x.Name); !ok || x.Busy || live && r.State != Deleting {
			continue
		}
		gone, busy, err := e.deleteIdle(ctx, org, x.ID)
		switch {
		case gone:
			reason := ReapNoRow
			if live {
				reason = ReapEnded
			}
			out.Deleted = append(out.Deleted, Removed{KindRunner, org, x.Name, reason})
		case !busy:
			t := Trouble{KindRunnerDelete, org, x.Name}
			open[t] = true
			e.fail(t)
			errs = append(errs, err)
		}
	}
	e.forget(func(t Trouble) bool { return t.Kind == KindRunnerDelete && t.Org == org && !open[t] })
	return errors.Join(errs...)
}

func (e *Engine) liveByName(ctx context.Context) (map[string]Row, error) {
	rows, err := e.Ledger.LiveBurstVMs(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string]Row{}
	for _, r := range rows {
		byName[r.Name] = r
	}
	return byName, nil
}

// fail remembers since when t fails.
func (e *Engine) fail(t Trouble) failing {
	f, ok := e.failing[t]
	if !ok {
		f.since = e.Now()
		e.failing[t] = f
	}
	return f
}

// note is fail, or the end of t when err is nil.
func (e *Engine) note(t Trouble, err error) {
	if err == nil {
		delete(e.failing, t)
		return
	}
	e.fail(t)
}

func (e *Engine) forget(over func(Trouble) bool) {
	for t := range e.failing {
		if over(t) {
			delete(e.failing, t)
		}
	}
}
