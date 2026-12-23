package burst

import (
	"context"
	"errors"
	"time"
)

// The pause (SPEC.md §3.8 "When VMs start"): it stops new starts and nothing
// else, and lasts until Resume.

// Why burst paused itself (Pause.Reason).
const (
	PauseFailures   = "failures"   // three failures in a row of one pool
	PauseQuota      = "quota"      // the cloud's quota
	PauseCredential = "credential" // a credential was refused, the cloud's or GitHub's
	PauseDeleteAll  = "delete_all" // the admin deleted every VM
)

// Pause is the stored pause.
type Pause struct {
	At     time.Time // zero: not paused
	Reason string
	Pool   *Pool // of PauseFailures
	// By is who paused it, "" for the server itself. It goes into the audit
	// row only and is never read back.
	By string
	// ResumedAt is the last Resume. Failures judged until then don't count.
	ResumedAt time.Time
}

// Paused says whether burst is paused.
func (p Pause) Paused() bool { return !p.At.IsZero() }

// pause stores a pause, unless there is one: the first cause stays. One that
// can't be stored holds in this process, and is tried again by whatever asks
// next.
func (e *Engine) pause(ctx context.Context, p Pause) error {
	e.mu.Lock()
	if e.unstored == nil {
		e.unstored = &p
	}
	e.mu.Unlock()
	return e.storePause(ctx)
}

// storePause stores the pause that could not be stored before, if any. It
// finishes even when the server is stopping.
func (e *Engine) storePause(ctx context.Context) error {
	e.storing.Lock()
	defer e.storing.Unlock()
	return e.storePauseLocked(ctx)
}

func (e *Engine) storePauseLocked(ctx context.Context) error {
	e.mu.Lock()
	p := e.unstored
	e.mu.Unlock()
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := e.Ledger.PauseBurst(ctx, *p); err != nil {
		return named("pause", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unstored == p {
		e.unstored = nil
	}
	return nil
}

// PauseState is the pause as it holds now. When it can't be read or stored,
// it says paused and returns the error.
func (e *Engine) PauseState(ctx context.Context) (Pause, error) {
	storeErr := e.storePause(ctx)
	p, err := e.Ledger.BurstPause(ctx)
	if err != nil {
		p = Pause{At: e.Now()}
		err = named("read the pause", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unstored != nil && !p.Paused() {
		p.At, p.Reason, p.Pool = e.unstored.At, e.unstored.Reason, e.unstored.Pool
	}
	return p, errors.Join(storeErr, err)
}

// PauseForDeleteAll is the first step of DeleteAll. It needs no client.
func (e *Engine) PauseForDeleteAll(ctx context.Context, by string) error {
	return e.pause(ctx, Pause{At: e.Now(), Reason: PauseDeleteAll, By: by})
}

// Resume ends the pause. The failures judged before it no longer count. When
// burst is not paused it changes nothing. by is who asked, for the audit row,
// and passwordHash what they confirmed with: see Ledger.ResumeBurst.
func (e *Engine) Resume(ctx context.Context, by, passwordHash string) error {
	// Nobody who read the pause before may store it after its end.
	e.storing.Lock()
	defer e.storing.Unlock()
	if err := e.storePauseLocked(ctx); err != nil {
		return err
	}
	return e.Ledger.ResumeBurst(ctx, by, passwordHash, e.Now())
}

// saw pauses burst when err, of a call to the cloud or GitHub, says that a
// credential was refused or a quota is used up. No access to one organization
// pauses only on a start: passes and the reaper also ask about organizations
// that are in no pool any more, and those must not stop the others. asked is
// what the call was made with: a refusal of a credential that was replaced
// since, or the quota of an account that was, says nothing about what is in
// use now.
func (e *Engine) saw(ctx context.Context, err error, start bool, asked replaced) {
	e.mu.Lock()
	now := e.replaced
	e.mu.Unlock()
	reason := ""
	switch {
	case asked.cloudCredential == now.cloudCredential && has(err, func(err error) bool { return cloudCode(err) == CloudCredential }),
		asked.githubToken == now.githubToken && has(err, func(err error) bool { return err == ErrRunnerCredential || start && err == ErrRunnerForbidden }):
		reason = PauseCredential
	case asked.account == now.account && start && has(err, func(err error) bool { return cloudCode(err) == CloudQuota }):
		reason = PauseQuota
	default:
		return
	}
	// An error stays in unstored, and the next to ask for the pause gets it.
	_ = e.pause(ctx, Pause{At: e.Now(), Reason: reason})
}

// has looks at every error in err, all those that were joined included;
// errors.As stops at the first of a kind.
func has(err error, is func(error) bool) bool {
	if err == nil {
		return false
	}
	if is(err) {
		return true
	}
	switch x := err.(type) {
	case interface{ Unwrap() error }:
		return has(x.Unwrap(), is)
	case interface{ Unwrap() []error }:
		for _, err := range x.Unwrap() {
			if has(err, is) {
				return true
			}
		}
	}
	return false
}

// cloudCode is the code of err itself, not of what it wraps.
func cloudCode(err error) string {
	if ce, ok := err.(*CloudError); ok && ce != nil {
		return ce.Code
	}
	return ""
}
