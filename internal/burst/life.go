package burst

import (
	"context"
	"errors"
	"strings"
	"time"
)

// The life of one burst VM (SPEC.md §3.8 "Life of a VM"): what a row is, and
// what happens to it given what was just read. Pure; engine.go carries it out.

// State is where a VM is in its life.
type State string

const (
	Planned  State = "planned"  // written down; its runner is being registered
	Creating State = "creating" // registered; the cloud was asked for the VM, or is about to be
	Booting  State = "booting"  // the VM exists; its runner is not online yet
	Idle     State = "idle"     // online, no job yet
	Busy     State = "busy"     // took its one job
	Deleting State = "deleting" // to be deleted, until the cloud says it is gone
	Deleted  State = "deleted"  // gone. Final
)

// startTimeout is how long planned, creating and booting may each take, and
// how long after an unanswered create the VM may still turn up.
const startTimeout = 10 * time.Minute

// Why a VM ended (Row.EndReason).
const (
	EndDone            = "done"             // its runner took a job and is gone, or finished it
	EndIdle            = "idle"             // no job came
	EndRunnerGone      = "runner_gone"      // the runner was removed before a job was seen
	EndVMGone          = "vm_gone"          // the VM was removed by someone else
	EndExpired         = "expired"          // its end time passed
	EndDeleteAll       = "delete_all"       // the admin deleted every burst VM
	EndCancelled       = "cancelled"        // burst was turned off or paused
	EndRestart         = "restart"          // its start broke off before a VM was asked for, mostly by a restart
	EndRegisterRefused = "register_refused" // GitHub refused the runner
	EndRegisterFailed  = "register_failed"  // GitHub gave no usable answer
	EndRegisterTimeout = "register_timeout"
	EndCreateTimeout   = "create_timeout" // the cloud never said whether it made the VM
	EndBootTimeout     = "boot_timeout"   // the runner never came online
	EndProvisionFailed = "provision_failed"
	endCloud           = "cloud_" // + a CloudError code: the cloud refused the VM
)

// Row is one VM in the ledger. A zero time means not yet.
type Row struct {
	ID, Name string
	Org      string // whose runner it is
	Repo     string // with Labels: the waiting jobs it was started for
	Labels   []string
	Group    string // the runner group
	State    State
	StateAt  time.Time // when it entered State

	CreatedAt  time.Time
	ExpiresAt  time.Time // fixed at the start; the same as the VM's tag and power-off timer
	CreatingAt time.Time // the daily caps count from here
	SentAt     time.Time // the create was about to be sent: from here a VM may exist
	AnsweredAt time.Time // the cloud accepted or refused it, or the VM was seen
	FreeSince  time.Time // idle and busy: since when its runner has had no job
	DeletedAt  time.Time

	RunnerID  int64 // GitHub's, 0 until registered
	RanJob    bool  // its runner was seen busy
	EndReason string
	// Size goes into the audit row of the start only and is never read back.
	Size string
	// USDPerHour is the price when it started, for the estimates.
	USDPerHour float64
	// Outcome is what an ended VM says about its pool, "" until it is judged.
	Outcome  Outcome
	JudgedAt time.Time
	// Rev changes with every write. A write names the one it read, so a
	// decision made on an old row changes nothing.
	Rev int64
}

// StartFailed: GitHub or the cloud did not give what the start asked for.
func (r Row) StartFailed() bool {
	switch r.EndReason {
	case EndRegisterRefused, EndRegisterFailed, EndRegisterTimeout, EndCreateTimeout, EndProvisionFailed:
		return true
	}
	return strings.HasPrefix(r.EndReason, endCloud)
}

// Live: not deleted.
func (r Row) Live() bool { return r.State != Deleted }

// Runner is a GitHub runner as the pass sees it.
type Runner struct {
	ID           int64
	Name         string
	Online, Busy bool
}

// Runners is the organization's runners on GitHub (SPEC.md §3.8 "Runner
// registration"), with burst's own token. No error of it holds the token or a
// config: they are logged.
type Runners interface {
	// MayStart is ErrGitHubReserve when the token's remaining count under
	// /orgs, read from an answer about org, is down to the reserve, and an
	// error when the count is not known. It gates new VMs only: List, Get and Delete never wait for the
	// reserve, because a VM that can't be cleaned up goes on costing money.
	MayStart(ctx context.Context, org string) error
	// Register makes a runner for one job and returns its id and single-use
	// config, a secret. ErrRunnerRefused: GitHub said no.
	Register(ctx context.Context, spec RunnerSpec) (id int64, jitConfig string, err error)
	// List is every runner of the organization, or an error.
	List(ctx context.Context, org string) ([]Runner, error)
	// Get is ErrRunnerNotFound on GitHub's 404 for this id. A token that lost
	// its access can get that too, so it counts only beside a List that
	// succeeded in the same pass.
	Get(ctx context.Context, org string, id int64) (Runner, error)
	// Delete is ErrRunnerNotFound when it is gone already and ErrRunnerBusy
	// when GitHub refuses because it runs a job.
	Delete(ctx context.Context, org string, id int64) error
}

// RunnerSpec is one runner to register. GroupID is the group that was
// checked: its name may belong to another group by now.
type RunnerSpec struct {
	Org, Name string
	GroupID   int64
	Labels    []string
}

var (
	ErrRunnerNotFound = errors.New("runner not found")
	ErrRunnerBusy     = errors.New("runner is running a job")
	ErrRunnerRefused  = errors.New("GitHub refused the runner")
	ErrGitHubReserve  = errors.New("GitHub's request count is down to the reserve")
	// ErrRunnerCredential: GitHub refused burst's token itself.
	// ErrRunnerForbidden: the token may not do this in this organization. Any
	// call can return them, with another of these too.
	ErrRunnerCredential = errors.New("GitHub refused the burst token")
	ErrRunnerForbidden  = errors.New("the burst token has no access to the organization's runners")
)

// seen is what one pass read. The zero value is "could not be read", which
// never moves a row.
type seen struct {
	runner sight
	busy   bool // with runner on or off
	vm     sight
}

type sight int

const (
	unread sight = iota
	gone         // confirmed by the owner of the thing
	off          // a runner that is offline; a VM that failed to start
	on
)

// Control is what the admin has set, read again for every use.
type Control struct {
	On bool // mode is on
	// The caps on new VMs. One that is 0 lets none start.
	MaxVMs                         int
	MaxVMHoursPerDay, MaxUSDPerDay float64
	// IdleTimeout: how long an online runner may have no job.
	IdleTimeout time.Duration
}

// control is Control with the stored pause.
type control struct {
	Control
	paused bool
}

func (c control) starts() bool { return c.On && !c.paused }

// step is what to do with a row.
type step struct {
	to     State // "" stays
	reason string
	// runnerFirst: only after GitHub deleted the runner, which it refuses
	// while a job runs.
	runnerFirst bool
	// free: write this as FreeSince (with to empty).
	free *time.Time
}

// next is the state table. starting says that this process is still working
// on the row's start.
func next(r Row, s seen, c control, starting bool, now time.Time) step {
	first := func(reason string) step { return step{to: Deleting, reason: reason, runnerFirst: true} }
	late := !now.Before(r.StateAt.Add(startTimeout))
	switch r.State {
	case Deleted:
		return step{}
	case Deleting:
		// A create that was never answered may still turn up.
		settled := r.SentAt.IsZero() || !r.AnsweredAt.IsZero() || !now.Before(r.SentAt.Add(startTimeout))
		if r.SentAt.IsZero() || s.vm == gone && settled {
			return step{to: Deleted}
		}
		return step{}
	}
	if !now.Before(r.ExpiresAt) {
		return step{to: Deleting, reason: EndExpired}
	}
	switch r.State {
	case Planned:
		switch {
		case !starting && r.EndReason != "":
			return first(r.EndReason)
		case !starting:
			return first(EndRestart)
		case !c.starts():
			return first(EndCancelled)
		case late:
			return first(EndRegisterTimeout)
		}
	case Creating:
		switch {
		case s.vm == on || s.vm == off:
			return step{to: Booting}
		case !c.On || c.paused && r.SentAt.IsZero():
			return first(EndCancelled)
		case r.SentAt.IsZero() && (!starting || late):
			return first(EndRestart) // the cloud was never asked, and won't be
		case late:
			return first(EndCreateTimeout)
		}
	case Booting, Idle, Busy:
		return nextRunning(r, s, c, late, now)
	}
	return step{}
}

// nextRunning is next for a VM that exists.
func nextRunning(r Row, s seen, c control, late bool, now time.Time) step {
	first := func(reason string) step { return step{to: Deleting, reason: reason, runnerFirst: true} }
	read := s.runner == on || s.runner == off
	ended := EndRunnerGone
	if r.RanJob {
		ended = EndDone
	}
	switch {
	case s.runner == gone:
		return step{to: Deleting, reason: ended}
	case s.vm == gone:
		return step{to: Deleting, reason: EndVMGone}
	case read && s.busy && r.State != Busy:
		return step{to: Busy}
	case read && s.busy && !r.FreeSince.IsZero():
		return step{free: &time.Time{}}
	case read && s.busy:
		return step{}
	}
	switch r.State {
	case Booting:
		switch {
		case !c.On:
			return first(EndCancelled)
		case s.vm == off:
			return first(EndProvisionFailed)
		case s.runner == on:
			return step{to: Idle}
		case s.runner == off && late:
			return first(EndBootTimeout)
		}
	case Idle:
		switch {
		case !c.On:
			return first(EndCancelled)
		case read && !now.Before(r.FreeSince.Add(c.IdleTimeout)):
			return first(EndIdle)
		}
	case Busy:
		switch {
		case !read:
		case r.FreeSince.IsZero():
			return step{free: &now}
		case !now.Before(r.FreeSince.Add(c.IdleTimeout)):
			return first(EndDone)
		}
	}
	return step{}
}

// move is r after entering state to at now.
func (r Row) move(to State, reason string, now time.Time) Row {
	r.State, r.StateAt = to, now
	if reason != "" {
		r.EndReason = reason
	}
	switch to {
	case Creating:
		r.CreatingAt = now
	case Booting:
		if r.AnsweredAt.IsZero() {
			r.AnsweredAt = now
		}
	case Idle:
		r.FreeSince = now
	case Busy:
		r.RanJob, r.FreeSince = true, time.Time{}
	case Deleted:
		r.DeletedAt = now
	}
	return r
}
