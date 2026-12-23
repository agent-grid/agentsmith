package burst

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// Ledger keeps the rows (table burst_vms) and the pause (burst_pause). Each
// write that the audit log names adds its audit row in the same transaction,
// and fails with it. The one exception is the end reason of a failed start.
type Ledger interface {
	InsertBurstVM(ctx context.Context, r Row) error
	// LiveBurstVMs is every row that is not deleted, oldest first.
	LiveBurstVMs(ctx context.Context) ([]Row, error)
	// UpdateBurstVM writes r if the row still has r.Rev, and says whether it
	// did. The stored Rev then is r.Rev+1. It can be true beside an error: r
	// is written and only the audit row of a failed start is missing.
	UpdateBurstVM(ctx context.Context, r Row) (bool, error)
	// BurstOrgs is every organization with a row that is live or was deleted
	// at since or later.
	BurstOrgs(ctx context.Context, since time.Time) ([]string, error)

	// BurstVMsSince is every row that is live or was deleted after since.
	BurstVMsSince(ctx context.Context, since time.Time) ([]Row, error)
	// UnjudgedBurstVMs is every row with an EndReason and no Outcome.
	UnjudgedBurstVMs(ctx context.Context) ([]Row, error)
	// JudgeBurstVM writes the outcome of an ended VM that has none.
	// UpdateBurstVM never writes it.
	JudgeBurstVM(ctx context.Context, id string, o Outcome, at time.Time) error
	// JudgedBurstVMs is the pool's rows judged after after, newest first. It
	// may end with the first that ran a job and was judged at settled or
	// before.
	JudgedBurstVMs(ctx context.Context, pool Pool, after, settled time.Time) ([]Row, error)

	// BurstPause is the stored pause.
	BurstPause(ctx context.Context) (Pause, error)
	// PauseBurst stores p's time, reason and pool, unless burst is paused.
	PauseBurst(ctx context.Context, p Pause) error
	// ResumeBurst ends the pause and stores when. Without one it does nothing.
	// A passwordHash that is not empty must still be the admin password's.
	ResumeBurst(ctx context.Context, by, passwordHash string, at time.Time) error

	// AuditBurstReap writes the audit row of a delete by the reaper, unless
	// that VM or runner has one.
	AuditBurstReap(ctx context.Context, r Removed, at time.Time) error
	// BurstVMsListed stores that the cloud's list, read at at, named n VMs of
	// this installation, with a row or without.
	BurstVMsListed(ctx context.Context, n int, at time.Time) error
}

// Engine starts VMs and moves them through their life. How many a backlog
// needs it is told.
type Engine struct {
	Ledger Ledger
	// Cloud and Runners are changed by UseClients once anything runs.
	Cloud   Cloud
	Runners Runners
	// CheckGroup returns the id of the spec's runner group, read live, when
	// only the pool's repositories can use it and none of them runs code from
	// outside, else an error: ErrGroupOpen, or that of a read that failed.
	// Only Start calls it.
	CheckGroup func(context.Context, StartSpec) (int64, error)
	Control    func(context.Context) (Control, error)
	Now        func() time.Time
	Install    string // this installation's id

	pass sync.Mutex // one pass at a time

	reaping  sync.Mutex            // one run of the reaper at a time
	failing  map[Trouble]time.Time // since when
	refused  map[Trouble]bool      // of those: the last try was a refused credential
	sent     map[Trouble]sentDelete
	unlogged map[Removed]time.Time // deletes whose audit row could not be written yet

	mu       sync.Mutex
	starting map[string]bool // rows whose Start is running in this process
	replaced replaced        // how often each part was
	unstored *Pause          // a pause that could not be stored yet

	storing sync.Mutex // held while unstored is stored, and while Resume ends a pause

	evaluating sync.Mutex // one evaluation at a time
	evaluated  time.Time  // the last sample
}

// ErrNotStarted: burst is off or paused, GitHub's count is down to the reserve,
// the runner group is not safe, or the row was ended while the VM was being
// started. The next pass clears up what is left.
var ErrNotStarted = errors.New("burst VM not started")

// ErrGroupOpen: the runner group admits more than the pool's repositories, or
// one of those could run a stranger's code, or GitHub did not say.
var ErrGroupOpen = errors.New("the runner group is open")

// refused is why Start wrote no row, as a Held* code.
type refused struct {
	reason string
	error
}

func (r refused) Unwrap() error { return r.error }

func refuse(reason string, err error) error { return errors.Join(ErrNotStarted, refused{reason, err}) }

// StartSpec is one VM to start.
type StartSpec struct {
	Org, Repo, Group string
	PoolRepos        []string // the only ones the group may admit
	Labels           []string
	Size             string // the cloud's name for it, for the audit row
	Lifetime         time.Duration
	USDPerHour       float64
}

// UseClients replaces the clients, for new settings or credentials. What is
// going on uses the new ones from its next call on, but a run of the reaper
// and a start keep their cloud client: the new one may reach another account
// once no row is live. The caller sees to it that it reaches the same VMs
// while one is. changed is what an answer that is still to come can no longer
// speak for: see saw.
func (e *Engine) UseClients(c Cloud, r Runners, changed Changed) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Cloud, e.Runners = c, r
	if changed.Account {
		e.replaced.account++
	}
	if changed.Account || changed.CloudCredential {
		e.replaced.cloudCredential++
	}
	if changed.GitHubToken {
		e.replaced.githubToken++
	}
}

// Changed is what new clients have that those before did not. Other settings,
// such as the size of a VM, are not in it.
type Changed struct {
	Account         bool // the cloud's, so its quota and its credential too
	CloudCredential bool
	GitHubToken     bool
}

type replaced struct{ account, cloudCredential, githubToken int }

func (e *Engine) cloud() boundedCloud {
	e.mu.Lock()
	defer e.mu.Unlock()
	return boundedCloud{e.Cloud, e.sawNow()}
}

func (e *Engine) runners() boundedRunners {
	e.mu.Lock()
	defer e.mu.Unlock()
	return boundedRunners{e.Runners, e.sawNow()}
}

// sawNow is saw for a call with the clients of now. Hold e.mu.
func (e *Engine) sawNow() sawFunc {
	asked := e.replaced
	return func(ctx context.Context, err error, start bool) { e.saw(ctx, err, start, asked) }
}

// control reads the settings and the pause. With an error nothing may start.
func (e *Engine) control(ctx context.Context) (control, error) {
	p, err := e.PauseState(ctx)
	if err != nil {
		return control{paused: true}, err
	}
	c, err := e.Control(ctx)
	return control{c, p.Paused()}, err
}

func (e *Engine) setStarting(id string, v bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.starting == nil {
		e.starting = map[string]bool{}
	}
	if v {
		e.starting[id] = true
	} else {
		delete(e.starting, id)
	}
}

func (e *Engine) isStarting(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.starting[id]
}

// write stores r and gives it its new revision; false when the row changed
// since it was read. It finishes even when the server is stopping: losing the
// answer to a create would cost ten minutes of not knowing.
func (e *Engine) write(ctx context.Context, r *Row) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	ok, err := e.Ledger.UpdateBurstVM(ctx, *r)
	if ok {
		r.Rev++
	}
	return ok, err
}

// Start starts one VM: the row first, then the runner, then the VM. The row
// tells every later pass what may exist, wherever this stops. It asks for the
// price, the mode, the pause, GitHub's reserve and the runner group; Evaluate
// applies the limits.
func (e *Engine) Start(ctx context.Context, spec StartSpec) (Row, error) {
	if !(spec.USDPerHour > 0) { // the spend cap would not see it
		return Row{}, refuse(HeldNoPrice, errors.New("the VM has no price"))
	}
	c, err := e.control(ctx)
	if err != nil {
		return Row{}, err
	}
	if !c.starts() {
		return Row{}, ErrNotStarted
	}
	// Asked once, before anything exists. A start under way is finished: the
	// create needs no GitHub request, and stopping would cost one more.
	if err := e.runners().MayStart(ctx, spec.Org); err != nil {
		return Row{}, refuse(HeldReserve, err)
	}
	// Last, so that a VM that can't start for another reason costs none of its
	// requests, and so that little can change before the registration.
	group, err := e.checkGroup(ctx, spec)
	if err != nil {
		reason := HeldUnknown
		if errors.Is(err, ErrGroupOpen) {
			reason = HeldGroupOpen
		}
		return Row{}, refuse(reason, named("runner group", err))
	}
	now := e.Now()
	id := NewRowID()
	r := Row{ID: id, Name: VMName(e.Install, id), Org: spec.Org, Repo: spec.Repo, Labels: spec.Labels, Group: spec.Group, Size: spec.Size,
		State: Planned, StateAt: now, CreatedAt: now, ExpiresAt: now.Add(spec.Lifetime), USDPerHour: spec.USDPerHour}
	e.setStarting(id, true)
	defer e.setStarting(id, false)
	if err := e.Ledger.InsertBurstVM(ctx, r); err != nil {
		return Row{}, err
	}
	// Kept to the end. From here on the row holds the account, until a pass
	// or Delete all ends it.
	cloud := e.cloud()

	runner, jit, err := e.runners().Register(ctx, RunnerSpec{Org: r.Org, Name: r.Name, GroupID: group, Labels: r.Labels})
	if err != nil {
		// It may be registered all the same: the pass looks it up by name.
		r.EndReason = EndRegisterFailed
		if errors.Is(err, ErrRunnerRefused) {
			r.EndReason = EndRegisterRefused
		}
		_, werr := e.write(ctx, &r)
		return r, errors.Join(err, werr)
	}
	r = r.move(Creating, "", e.Now())
	r.RunnerID = runner
	if ok, err := e.write(ctx, &r); !ok || err != nil {
		// The row ended meanwhile, and nobody else knows this runner's id.
		return r, errors.Join(ErrNotStarted, err, ignoreGone(e.runners().Delete(context.WithoutCancel(ctx), r.Org, runner)))
	}

	// The admin may have turned burst off while GitHub answered.
	if c, err = e.control(ctx); err != nil || !c.starts() {
		return r, errors.Join(ErrNotStarted, err)
	}
	r.SentAt = e.Now()
	if ok, err := e.write(ctx, &r); !ok || err != nil {
		return r, errors.Join(ErrNotStarted, err)
	}
	err = cloud.Create(ctx, VMSpec{Name: r.Name, Expires: r.ExpiresAt, JITConfig: NewSecret(jit)})
	var refused *CloudError
	switch {
	case err == nil:
		r = r.move(Booting, "", e.Now())
	case errors.As(err, &refused) && refused.Definite:
		r.AnsweredAt = e.Now()
		r = r.move(Deleting, endCloud+refused.Code, r.AnsweredAt)
	default:
		return r, err // unknown: every pass looks for the VM by name
	}
	ok, werr := e.write(ctx, &r)
	if ok || werr != nil {
		return r, errors.Join(err, werr)
	}
	// A pass or Delete all was quicker, and what it wrote stands.
	return e.overtaken(ctx, cloud, r, err)
}

// overtaken is the end of a start whose row was changed meanwhile. If the row
// has ended, the VM is deleted here: a row that is deleted already is in no
// later pass.
func (e *Engine) overtaken(ctx context.Context, cloud boundedCloud, r Row, createErr error) (Row, error) {
	ctx = context.WithoutCancel(ctx)
	rows, err := e.Ledger.LiveBurstVMs(ctx)
	if err != nil {
		return r, errors.Join(createErr, err)
	}
	live := false
	for _, x := range rows {
		if x.ID == r.ID && x.State != Deleting {
			return x, createErr
		}
		if x.ID == r.ID {
			r, live = x, true
		}
	}
	if !live {
		r = r.move(Deleted, "", e.Now())
	}
	return r, errors.Join(ErrNotStarted, createErr, cloud.Delete(ctx, r.Name))
}

func ignoreGone(err error) error {
	if errors.Is(err, ErrRunnerNotFound) {
		return nil
	}
	return err
}

// Pass reads every live VM and its runner and moves the rows. It runs in
// every mode. Its error joins what could not be read or done; the rows it
// concerns stay as they are and are tried again by the next pass.
func (e *Engine) Pass(ctx context.Context) (err error) {
	if !e.pass.TryLock() {
		return nil
	}
	defer e.pass.Unlock()
	defer func() { err = errors.Join(err, e.storePause(ctx)) }()
	rows, err := e.Ledger.LiveBurstVMs(ctx)
	if err != nil {
		return err
	}
	rows, errs := e.endExpired(ctx, rows)
	if len(rows) == 0 {
		return errors.Join(errs...)
	}
	set, err := e.Control(ctx)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	p, err := e.PauseState(ctx) // paused with an error too, and the pass goes on
	errs = append(errs, err)
	c := control{set, p.Paused()}
	view := e.read(ctx, rows)
	errs = append(errs, view.errs...)
	for _, r := range rows {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		if err := e.advance(ctx, r, view, c); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// endExpired ends the rows past their end time and returns the others. It
// comes before a pass reads anything else, so that its own slow reads can't
// delay an end time. A row that could not be written is tried again by the
// next pass.
func (e *Engine) endExpired(ctx context.Context, rows []Row) (rest []Row, errs []error) {
	for _, r := range rows {
		if r.State == Deleting || e.Now().Before(r.ExpiresAt) {
			rest = append(rest, r)
			continue
		}
		r = r.move(Deleting, EndExpired, e.Now())
		ok, err := e.write(ctx, &r)
		if ok && !r.SentAt.IsZero() {
			err = errors.Join(err, e.cloud().Delete(ctx, r.Name))
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return rest, errs
}

// view is what a pass read, once for all rows.
type view struct {
	runners map[string]map[string]Runner // by organization, then name; an organization that could not be read is absent
	vms     map[string]VM                // by name; nil when they could not be read
	errs    []error
}

func (e *Engine) read(ctx context.Context, rows []Row) view {
	v := view{runners: map[string]map[string]Runner{}}
	tried := map[string]bool{}
	sent := false
	for _, r := range rows {
		sent = sent || !r.SentAt.IsZero()
		if tried[r.Org] || r.State == Deleting {
			continue
		}
		tried[r.Org] = true
		list, err := e.runners().List(ctx, r.Org)
		if err != nil {
			v.errs = append(v.errs, err)
			continue
		}
		byName := map[string]Runner{}
		for _, x := range list {
			byName[x.Name] = x
		}
		v.runners[r.Org] = byName
	}
	if !sent {
		return v
	}
	list, err := e.cloud().List(ctx)
	if err != nil {
		v.errs = append(v.errs, err)
		return v
	}
	v.vms = map[string]VM{}
	for _, x := range list {
		v.vms[x.Name] = x
	}
	return v
}

// look is what the pass knows about one row. A list may lag, so what it does
// not name is asked for by itself, and only that answer can say it is gone.
func (e *Engine) look(ctx context.Context, r Row, v view) (seen, error) {
	var s seen
	var errs []error
	if byName, ok := v.runners[r.Org]; ok && r.State != Deleting {
		x, listed := byName[r.Name]
		switch {
		case listed:
			s.runner, s.busy = runnerSight(x), x.Busy
		case r.RunnerID == 0:
			s.runner = gone // planned: no id to ask for, and no VM was requested
		default:
			x, err := e.runners().Get(ctx, r.Org, r.RunnerID)
			switch {
			case errors.Is(err, ErrRunnerNotFound):
				s.runner = gone
			case err != nil:
				errs = append(errs, err)
			default:
				s.runner, s.busy = runnerSight(x), x.Busy
			}
		}
	}
	if r.SentAt.IsZero() {
		return s, errors.Join(errs...)
	}
	if v.vms == nil {
		return s, errors.Join(errs...)
	}
	x, listed := v.vms[r.Name]
	if !listed {
		var err error
		if x, err = e.cloud().Get(ctx, r.Name); CloudCode(err) == CloudNotFound {
			s.vm = gone
			return s, errors.Join(errs...)
		} else if err != nil {
			return s, errors.Join(append(errs, err)...)
		}
	}
	s.vm = on
	if x.State == VMFailed {
		s.vm = off
	}
	return s, errors.Join(errs...)
}

func runnerSight(x Runner) sight {
	if x.Online {
		return on
	}
	return off
}

func (e *Engine) advance(ctx context.Context, r Row, v view, c control) error {
	s, readErr := e.look(ctx, r, v)
	st := next(r, s, c, e.isStarting(r.ID), e.Now())
	switch {
	case st.free != nil:
		r.FreeSince = *st.free
		_, err := e.write(ctx, &r)
		return errors.Join(readErr, err)
	case st.to == "" && r.State == Deleting:
		return errors.Join(readErr, e.cloud().Delete(ctx, r.Name))
	case st.to == "":
		return readErr
	}
	if st.runnerFirst {
		// Claim the row first. Its start may have gone on since the pass read
		// it, and then this runner is about to be needed.
		if ok, err := e.write(ctx, &r); !ok || err != nil {
			return errors.Join(readErr, err)
		}
		if done, err := e.dropRunner(ctx, r, v); !done {
			return errors.Join(readErr, err)
		}
	}
	r = r.move(st.to, st.reason, e.Now())
	ok, err := e.write(ctx, &r)
	if ok && r.State == Deleting && !r.SentAt.IsZero() {
		err = errors.Join(err, e.cloud().Delete(ctx, r.Name))
	}
	return errors.Join(readErr, err)
}

// dropRunner deletes the row's runner and says whether it is gone. A runner
// that has a job, or whose state is not known, stays, and so does its VM.
func (e *Engine) dropRunner(ctx context.Context, r Row, v view) (bool, error) {
	byName, ok := v.runners[r.Org]
	if !ok {
		return false, nil // the failed list is reported already
	}
	id := r.RunnerID
	if id == 0 {
		x, listed := byName[r.Name]
		if !listed {
			return true, nil
		}
		id = x.ID
	}
	d, err := e.deleteIdle(ctx, r.Org, id, func() {})
	if d == dropBusy && (r.State == Booting || r.State == Idle) {
		r = r.move(Busy, "", e.Now())
		_, err = e.write(ctx, &r)
	}
	return d == dropDone || d == dropGone, err
}

// dropped is what became of a runner that was to be deleted.
type dropped int

const (
	dropKept   dropped = iota // it could not be read, or GitHub refused
	dropBusy                  // it has a job
	dropUnsure                // the delete was sent, and failed or was not answered
	dropGone                  // it was gone already
	dropDone                  // deleted by this call
)

// deleteIdle deletes a runner unless it has a job. It reads it just before,
// and GitHub's refusal is the last word. before runs when it is about to send
// the delete, and when the time is up by then, none is sent.
func (e *Engine) deleteIdle(ctx context.Context, org string, id int64, before func()) (dropped, error) {
	x, err := e.runners().Get(ctx, org, id)
	switch {
	case errors.Is(err, ErrRunnerNotFound):
		return dropGone, nil
	case err != nil:
		return dropKept, err
	case x.Busy:
		return dropBusy, nil
	}
	before()
	if err := ctx.Err(); err != nil {
		return dropKept, err
	}
	switch err := e.runners().Delete(ctx, org, id); {
	case err == nil:
		return dropDone, nil
	case errors.Is(err, ErrRunnerNotFound):
		return dropGone, nil
	case errors.Is(err, ErrRunnerBusy):
		return dropKept, nil // the next read sees it busy
	default:
		return dropUnsure, err
	}
}

// EndAll is Delete all but for the cloud's deletes. It pauses burst, or the same
// jobs would start new VMs, and then marks every live row as ending, busy ones
// too, without asking GitHub. From then on every pass sends the delete, after a
// restart too; while the settings can't be read, only the reaper does. It returns the VMs for DeleteEnded, with those whose row could
// not be written: their delete is sent once. A pause that can't be stored holds
// in this process and stops nothing. by is who asked, for the audit row.
func (e *Engine) EndAll(ctx context.Context, by string) ([]Row, error) {
	errs := []error{e.pause(ctx, Pause{At: e.Now(), Reason: PauseDeleteAll, By: by})}
	var out []Row
	for again := true; again; {
		rows, err := e.Ledger.LiveBurstVMs(ctx)
		if err != nil {
			return out, errors.Join(append(errs, err)...)
		}
		again = false
		for _, r := range rows {
			if r.State == Deleting {
				continue
			}
			r = r.move(Deleting, EndDeleteAll, e.Now())
			ok, err := e.write(ctx, &r)
			errs = append(errs, err) // the other VMs still go
			if !ok && err == nil {
				again = true // it moved since it was read: read it again
			} else if !r.SentAt.IsZero() && !slices.ContainsFunc(out, func(x Row) bool { return x.ID == r.ID }) {
				out = append(out, r)
			}
		}
	}
	return out, errors.Join(errs...)
}

// DeleteEnded sends the cloud's delete for what EndAll returned, one after the
// other. It ends with ctx; the passes do the rest.
func (e *Engine) DeleteEnded(ctx context.Context, rows []Row) error {
	var errs []error
	for _, r := range rows {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		errs = append(errs, e.cloud().Delete(ctx, r.Name))
	}
	return errors.Join(errs...)
}
