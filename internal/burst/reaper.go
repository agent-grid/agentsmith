package burst

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
	KindSweep        = "sweep"       // of network parts and disks
	KindPartDelete   = "part_delete" // one of those, as Sweep names it
)

// Reaped is what one run did.
type Reaped struct {
	// Skipped: another run is going on, and this one knows nothing. The
	// other fields being empty then does not mean that all is well.
	Skipped bool
	// Deleted is what was deleted, each VM and runner once. One whose
	// delete was not answered is in it as soon as a list lacks it. A delete
	// that only repeats that of a deleting row is not in it. The memory for
	// this is in the process, so a restart can lose or repeat one.
	Deleted []Removed
	// Attention is what has failed for attentionAfter and still does. Young is
	// what failed too, for less: the times are in the process, so after a restart
	// that is all.
	Attention []Attention
	Young     []Trouble
}

// Removed is one VM or runner that the reaper deleted.
type Removed struct{ Kind, Org, Name, Reason string }

// Trouble is one thing that fails: Kind, and which one.
type Trouble struct{ Kind, Org, Name string }

// Attention is a trouble that has lasted.
type Attention struct {
	Trouble
	Since time.Time
	// Refused: a credential was refused at the last try of a list or sweep,
	// which also pauses burst.
	Refused bool
}

// sentDelete is a delete that was sent, kept until a list lacks its name (and,
// for a runner, GitHub says that its id is gone).
type sentDelete struct {
	Removed
	id   int64 // a runner's
	told bool  // it is in a Reaped
	// outlived: the runner was seen with a job after the delete, which so did
	// nothing. Its end is not our doing, unless another delete is sent.
	outlived bool
}

// Reap runs in every mode, below GitHub's reserve too. orgs are those of the
// pools; the ledger adds the ones it knows. What can't be read or deleted is
// in the error, and stops only what depends on it. A run ends after
// reapTimeout; what it did not reach counts as failed, never as gone.
func (e *Engine) Reap(ctx context.Context, orgs []string) (_ Reaped, err error) {
	if !e.reaping.TryLock() {
		return Reaped{Skipped: true}, nil
	}
	defer e.reaping.Unlock()
	defer func() { err = errors.Join(err, e.storePause(ctx)) }()
	if e.failing == nil {
		e.failing, e.refused, e.sent, e.unlogged = map[Trouble]time.Time{}, map[Trouble]bool{}, map[Trouble]sentDelete{}, map[Removed]time.Time{}
	}
	ctx, cancel := context.WithTimeout(ctx, reapTimeout)
	defer cancel()
	var out Reaped
	var errs []error
	missing := slices.Collect(maps.Keys(e.unlogged)) // of earlier runs
	cloud := e.cloud()                               // one for the whole run: see UseClients
	errs = append(errs, e.reapVMs(ctx, cloud, &out))

	known, err := e.Ledger.BurstOrgs(ctx, e.Now().Add(-orgsFor))
	errs = append(errs, err)
	orgs = slices.Concat(orgs, known)
	for i := range orgs {
		orgs[i] = strings.ToLower(orgs[i]) // GitHub ignores case
	}
	slices.Sort(orgs)
	orgs = slices.Compact(orgs)
	for _, org := range orgs {
		errs = append(errs, e.reapRunners(ctx, org, &out))
	}
	if err == nil {
		nobodys := func(t Trouble) bool { return t.Org != "" && !slices.Contains(orgs, t.Org) }
		e.forget(nobodys)
		maps.DeleteFunc(e.sent, func(t Trouble, _ sentDelete) bool { return nobodys(t) })
	}

	left, complete, err := cloud.Sweep(ctx, func(ctx context.Context) (map[string]bool, error) {
		rows, err := e.liveByName(ctx)
		live := map[string]bool{}
		for name := range rows {
			live[name] = true
		}
		return live, err
	})
	e.note(Trouble{Kind: KindSweep}, err)
	errs = append(errs, named("sweep", err))
	open := map[Trouble]bool{}
	for _, name := range left {
		t := Trouble{Kind: KindPartDelete, Name: name}
		open[t] = true
		e.fail(t)
	}
	if complete { // also when the delete of another part failed
		e.forget(func(t Trouble) bool { return t.Kind == KindPartDelete && !open[t] })
	}

	// Last, so that a locked database holds no delete back, and with a time of
	// their own: the deletes may have used up the run's.
	logCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer done()
	for _, r := range missing {
		if _, still := e.unlogged[r]; still {
			errs = append(errs, e.log(logCtx, r))
		}
	}

	for t, since := range e.failing {
		if !e.Now().Before(since.Add(attentionAfter)) {
			out.Attention = append(out.Attention, Attention{t, since, e.refused[t]})
		} else {
			out.Young = append(out.Young, t)
		}
	}
	slices.SortFunc(out.Attention, func(a, b Attention) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Org, b.Org), cmp.Compare(a.Name, b.Name))
	})
	return out, errors.Join(errs...)
}

func (e *Engine) reapVMs(ctx context.Context, cloud boundedCloud, out *Reaped) error {
	list, listErr := cloud.List(ctx)
	e.note(Trouble{Kind: KindVMList}, listErr)
	listErr = named("VM list", listErr)
	var errs []error
	if listErr == nil {
		names, ours := map[string]bool{}, 0
		for _, vm := range list {
			names[vm.Name] = true
			if _, ok := ParseVMName(e.Install, vm.Name); ok {
				ours++
			}
		}
		// At once: until it is stored, nothing keeps the credentials and the
		// account for a VM without a row. When that fails, the deletes go on.
		errs = append(errs, e.listed(ctx, ours))
		for t := range e.sent {
			if t.Kind == KindVMDelete && !names[t.Name] {
				e.settle(t, out)
			}
		}
	}
	rows, err := e.liveByName(ctx)
	if err != nil {
		return errors.Join(append(errs, listErr, err)...)
	}
	trouble := func(name string) Trouble { return Trouble{Kind: KindVMDelete, Name: name} }
	open := map[Trouble]bool{} // deletes that are not finished
	for name, r := range rows {
		if r.State == Deleting && !r.SentAt.IsZero() {
			t := trouble(name)
			open[t] = true
			e.failing[t] = r.StateAt // known after a restart too
		}
	}
	if listErr != nil {
		return listErr
	}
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
		e.fail(t)
		gone := Removed{Kind: KindVM, Name: vm.Name, Reason: reason}
		if reason != "" && ctx.Err() == nil {
			errs = append(errs, e.log(ctx, gone))
		}
		if ctx.Err() != nil {
			errs = append(errs, named("VM "+vm.Name, ctx.Err())) // out of time: nothing is sent
			continue
		}
		err := cloud.Delete(ctx, vm.Name)
		errs = append(errs, named("VM "+vm.Name, err))
		var ce *CloudError
		refused := errors.As(err, &ce) && ce.Definite
		if reason != "" && !refused {
			e.send(t, gone, 0)
		}
		if err == nil {
			e.tell(t, out)
		}
	}
	e.forget(func(t Trouble) bool { return t.Kind == KindVMDelete && !open[t] })
	return errors.Join(errs...)
}

// listed stores how many VMs of ours the list named. It finishes even when the
// server is stopping.
func (e *Engine) listed(ctx context.Context, n int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return named("store the VM list", e.Ledger.BurstVMsListed(ctx, n, e.Now()))
}

// reapRunners deletes the organization's runners of ended VMs. One that is
// busy stays until its job is over, whatever became of its row.
func (e *Engine) reapRunners(ctx context.Context, org string, out *Reaped) error {
	list, err := e.runners().List(ctx, org)
	e.note(Trouble{Kind: KindRunnerList, Org: org}, err)
	if err != nil {
		return named("runners of "+org, err)
	}
	names := map[string]bool{}
	for _, x := range list {
		names[x.Name] = true
		if x.Busy { // before anything that can end this run
			e.outlived(Trouble{KindRunnerDelete, org, x.Name})
		}
	}
	var errs []error
	open := map[Trouble]bool{} // deletes that are not finished
	for t, s := range e.sent {
		if t.Kind != KindRunnerDelete || t.Org != org || names[t.Name] {
			continue
		}
		// A list read in pages can miss a runner that is still there.
		x, err := e.runners().Get(ctx, org, s.id)
		switch {
		case errors.Is(err, ErrRunnerNotFound):
			e.settle(t, out)
			continue
		case err != nil:
			errs = append(errs, named("runner "+t.Name+" of "+org, err))
		case x.Busy:
			e.outlived(t)
			continue // it stays until its job is over
		}
		if !s.told {
			open[t] = true
			e.fail(t)
		}
	}
	rows, err := e.liveByName(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, x := range list {
		r, live := rows[x.Name]
		t := Trouble{KindRunnerDelete, org, x.Name}
		if x.Busy {
			continue
		}
		if _, ok := ParseVMName(e.Install, x.Name); !ok || live && r.State != Deleting {
			continue
		}
		reason := ReapNoRow
		if live {
			reason = ReapEnded
		}
		gone := Removed{KindRunner, org, x.Name, reason}
		d, err := e.deleteIdle(ctx, org, x.ID, func() { errs = append(errs, e.log(ctx, gone)) })
		if d == dropBusy || d == dropKept && err == nil { // GitHub refused: it has a job
			e.outlived(t)
		}
		if d == dropDone || d == dropUnsure {
			e.send(t, gone, x.ID)
		}
		if d == dropDone || d == dropGone { // gone is news only if a delete was sent before
			e.tell(t, out)
		}
		if d == dropKept || d == dropUnsure {
			open[t] = true
			e.fail(t)
			errs = append(errs, named("runner "+x.Name+" of "+org, err))
		}
	}
	e.forget(func(t Trouble) bool { return t.Kind == KindRunnerDelete && t.Org == org && !open[t] })
	return errors.Join(errs...)
}

// named says what an error is about.
func named(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// log writes the audit row of a delete that is about to be sent: afterwards, a
// server that stops could no longer know of it. When that fails the delete goes
// on, and every run tries the row again. Not when the run's time is up: then
// the delete is not sent either.
func (e *Engine) log(ctx context.Context, r Removed) error {
	at, ok := e.unlogged[r]
	if !ok {
		at = e.Now()
	}
	if err := e.Ledger.AuditBurstReap(ctx, r, at); err != nil {
		if ok || ctx.Err() == nil {
			e.unlogged[r] = at
		}
		return named("audit row of "+r.Kind+" "+r.Name, err)
	}
	delete(e.unlogged, r)
	return nil
}

// send remembers a delete that was sent, unless it is known already.
func (e *Engine) send(t Trouble, r Removed, id int64) {
	s, ok := e.sent[t]
	if !ok {
		s = sentDelete{Removed: r, id: id}
	}
	s.outlived = false
	e.sent[t] = s
}

func (e *Engine) outlived(t Trouble) {
	if s, ok := e.sent[t]; ok {
		s.outlived = true
		e.sent[t] = s
	}
}

// tell reports a delete that was sent, once, unless the runner outlived it.
func (e *Engine) tell(t Trouble, out *Reaped) {
	if s, ok := e.sent[t]; ok && !s.told && !s.outlived {
		out.Deleted = append(out.Deleted, s.Removed)
		s.told = true
		e.sent[t] = s
	}
}

// settle ends a delete that has worked: a list no longer names it. Only then
// is it forgotten, so a list that lags can't make it news again.
func (e *Engine) settle(t Trouble, out *Reaped) {
	e.tell(t, out)
	delete(e.sent, t)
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
func (e *Engine) fail(t Trouble) {
	if _, ok := e.failing[t]; !ok {
		e.failing[t] = e.Now()
	}
}

// note is fail, or the end of t when err is nil.
func (e *Engine) note(t Trouble, err error) {
	if err == nil {
		delete(e.failing, t)
		return
	}
	e.fail(t)
	e.refused[t] = has(err, func(err error) bool { return cloudCode(err) == CloudCredential || err == ErrRunnerCredential })
}

func (e *Engine) forget(over func(Trouble) bool) {
	maps.DeleteFunc(e.failing, func(t Trouble, _ time.Time) bool { return over(t) })
}
