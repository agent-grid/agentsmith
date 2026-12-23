package burst

import (
	"testing"
	"time"
)

// Every row of the state table in SPEC.md §3.8 "Life of a VM", and the cases
// that must not move a VM.
func TestNext(t *testing.T) {
	const (
		min    = time.Minute
		normal = 5 * min // in the state for less than any limit
	)
	running := control{Control: Control{On: true, IdleTimeout: 10 * min}}
	turnedOff, paused := running, running
	turnedOff.On, paused.paused = false, true
	sentAgo := func(d time.Duration) func(*Row) { return func(r *Row) { r.SentAt = now.Add(-d) } }
	freeFor := func(d time.Duration) func(*Row) { return func(r *Row) { r.FreeSince = now.Add(-d) } }
	both := func(fs ...func(*Row)) func(*Row) {
		return func(r *Row) {
			for _, f := range fs {
				f(r)
			}
		}
	}
	expired := func(r *Row) { r.ExpiresAt = now }
	ran := func(r *Row) { r.RanJob = true }
	answered := func(r *Row) { r.AnsweredAt = now }
	del := func(reason string) step { return step{to: Deleting, reason: reason} }
	first := func(reason string) step { return step{to: Deleting, reason: reason, runnerFirst: true} }
	stay := step{}

	for _, tc := range []struct {
		name     string
		state    State
		age      time.Duration
		edit     func(*Row)
		seen     seen
		ctl      control
		starting bool
		want     step
	}{
		{name: "planned, GitHub is answering", state: Planned, age: normal, ctl: running, starting: true, want: stay},
		{name: "planned, 10 minutes", state: Planned, age: 10 * min, ctl: running, starting: true, want: first(EndRegisterTimeout)},
		{name: "planned, restarted", state: Planned, ctl: running, want: first(EndRestart)},
		{name: "planned, GitHub refused", state: Planned, edit: func(r *Row) { r.EndReason = EndRegisterRefused }, ctl: running, want: first(EndRegisterRefused)},
		{name: "planned, off", state: Planned, ctl: turnedOff, starting: true, want: first(EndCancelled)},
		{name: "planned, paused", state: Planned, ctl: paused, starting: true, want: first(EndCancelled)},
		{name: "planned, end time", state: Planned, edit: expired, ctl: running, starting: true, want: del(EndExpired)},

		{name: "creating, no answer yet", state: Creating, age: normal, edit: sentAgo(normal), seen: seen{vm: gone}, ctl: running, want: stay},
		{name: "creating, unreadable", state: Creating, age: normal, edit: sentAgo(normal), ctl: running, want: stay},
		{name: "creating, found", state: Creating, age: normal, edit: sentAgo(normal), seen: seen{vm: on}, ctl: running, want: step{to: Booting}},
		{name: "creating, found late", state: Creating, age: 11 * min, edit: sentAgo(11 * min), seen: seen{vm: on}, ctl: running, want: step{to: Booting}},
		{name: "creating, found failed", state: Creating, age: normal, edit: sentAgo(normal), seen: seen{vm: off}, ctl: running, want: step{to: Booting}},
		{name: "creating, 10 minutes", state: Creating, age: 10 * min, edit: sentAgo(10 * min), seen: seen{vm: gone}, ctl: running, want: first(EndCreateTimeout)},
		{name: "creating, about to be sent", state: Creating, age: min, ctl: running, starting: true, want: stay},
		{name: "creating, broken off before the create", state: Creating, ctl: running, want: first(EndRestart)},
		{name: "creating, not sent for 10 minutes", state: Creating, age: 10 * min, ctl: running, starting: true, want: first(EndRestart)},
		{name: "creating, off", state: Creating, edit: sentAgo(min), ctl: turnedOff, want: first(EndCancelled)},
		{name: "creating, paused before the create", state: Creating, ctl: paused, want: first(EndCancelled)},
		{name: "creating, paused after the create", state: Creating, edit: sentAgo(min), ctl: paused, want: stay},
		{name: "creating, end time", state: Creating, edit: expired, ctl: running, want: del(EndExpired)},

		{name: "booting", state: Booting, age: normal, seen: seen{runner: off, vm: on}, ctl: running, want: stay},
		{name: "booting, online", state: Booting, age: normal, seen: seen{runner: on, vm: on}, ctl: running, want: step{to: Idle}},
		{name: "booting, online late", state: Booting, age: 11 * min, seen: seen{runner: on, vm: on}, ctl: running, want: step{to: Idle}},
		{name: "booting, busy at once", state: Booting, age: normal, seen: seen{runner: on, busy: true, vm: on}, ctl: running, want: step{to: Busy}},
		{name: "booting, busy and off", state: Booting, age: normal, seen: seen{runner: on, busy: true, vm: on}, ctl: turnedOff, want: step{to: Busy}},
		{name: "booting, 10 minutes", state: Booting, age: 10 * min, seen: seen{runner: off, vm: on}, ctl: running, want: first(EndBootTimeout)},
		{name: "booting, 10 minutes, runner unreadable", state: Booting, age: 30 * min, seen: seen{vm: on}, ctl: running, want: stay},
		{name: "booting, the cloud failed it", state: Booting, age: normal, seen: seen{runner: off, vm: off}, ctl: running, want: first(EndProvisionFailed)},
		{name: "booting, off", state: Booting, seen: seen{runner: off, vm: on}, ctl: turnedOff, want: first(EndCancelled)},
		{name: "booting, paused", state: Booting, seen: seen{runner: off, vm: on}, ctl: paused, want: stay},
		{name: "booting, runner gone", state: Booting, seen: seen{runner: gone, vm: on}, ctl: running, want: del(EndRunnerGone)},
		{name: "booting, VM gone", state: Booting, seen: seen{runner: off, vm: gone}, ctl: running, want: del(EndVMGone)},
		{name: "booting, end time", state: Booting, edit: expired, ctl: running, want: del(EndExpired)},

		{name: "idle", state: Idle, edit: freeFor(9 * min), seen: seen{runner: on, vm: on}, ctl: running, want: stay},
		{name: "idle, a job came", state: Idle, edit: freeFor(20 * min), seen: seen{runner: on, busy: true, vm: on}, ctl: running, want: step{to: Busy}},
		{name: "idle too long", state: Idle, edit: freeFor(10 * min), seen: seen{runner: on, vm: on}, ctl: running, want: first(EndIdle)},
		{name: "idle too long, offline", state: Idle, edit: freeFor(10 * min), seen: seen{runner: off, vm: on}, ctl: running, want: first(EndIdle)},
		{name: "idle too long, unreadable", state: Idle, edit: freeFor(time.Hour), seen: seen{vm: on}, ctl: running, want: stay},
		{name: "idle, off", state: Idle, edit: freeFor(min), seen: seen{runner: on, vm: on}, ctl: turnedOff, want: first(EndCancelled)},
		{name: "idle, paused", state: Idle, edit: freeFor(min), seen: seen{runner: on, vm: on}, ctl: paused, want: stay},
		{name: "idle, runner gone", state: Idle, edit: freeFor(min), seen: seen{runner: gone, vm: on}, ctl: running, want: del(EndRunnerGone)},
		{name: "idle, VM gone", state: Idle, edit: freeFor(min), seen: seen{runner: on, vm: gone}, ctl: running, want: del(EndVMGone)},
		{name: "idle, end time", state: Idle, edit: both(freeFor(min), expired), ctl: running, want: del(EndExpired)},

		{name: "busy", state: Busy, age: time.Hour, edit: ran, seen: seen{runner: on, busy: true, vm: on}, ctl: running, want: stay},
		{name: "busy, off", state: Busy, edit: ran, seen: seen{runner: on, busy: true, vm: on}, ctl: turnedOff, want: stay},
		{name: "busy, unreadable", state: Busy, edit: ran, ctl: turnedOff, want: stay},
		{name: "busy, no job any more", state: Busy, edit: ran, seen: seen{runner: off, vm: on}, ctl: running, want: step{free: &now}},
		{name: "busy again", state: Busy, edit: both(ran, freeFor(5*min)), seen: seen{runner: on, busy: true, vm: on}, ctl: running, want: step{free: &time.Time{}}},
		{name: "busy, long without a job", state: Busy, edit: both(ran, freeFor(10*min)), seen: seen{runner: off, vm: on}, ctl: running, want: first(EndDone)},
		{name: "busy, runner gone", state: Busy, edit: ran, seen: seen{runner: gone, vm: on}, ctl: running, want: del(EndDone)},
		{name: "busy, VM gone", state: Busy, edit: ran, seen: seen{runner: on, busy: true, vm: gone}, ctl: running, want: del(EndVMGone)},
		{name: "busy, end time", state: Busy, edit: both(ran, expired), seen: seen{runner: on, busy: true, vm: on}, ctl: running, want: del(EndExpired)},

		{name: "deleting, still there", state: Deleting, edit: both(sentAgo(time.Hour), answered), seen: seen{vm: on}, ctl: running, want: stay},
		{name: "deleting, unreadable", state: Deleting, edit: both(sentAgo(time.Hour), answered), ctl: running, want: stay},
		{name: "deleting, gone", state: Deleting, edit: both(sentAgo(min), answered), seen: seen{vm: gone}, ctl: running, want: step{to: Deleted}},
		{name: "deleting, gone, the create may still land", state: Deleting, edit: sentAgo(9 * min), seen: seen{vm: gone}, ctl: running, want: stay},
		{name: "deleting, gone long after the create", state: Deleting, edit: sentAgo(10 * min), seen: seen{vm: gone}, ctl: running, want: step{to: Deleted}},
		{name: "deleting, no VM was asked for", state: Deleting, ctl: running, want: step{to: Deleted}},
		{name: "deleting, past its end time", state: Deleting, edit: both(sentAgo(time.Hour), answered, expired), seen: seen{vm: on}, ctl: turnedOff, want: stay},
		{name: "deleted", state: Deleted, edit: expired, seen: seen{runner: on, vm: on}, ctl: running, want: stay},
	} {
		r := Row{State: tc.state, StateAt: now.Add(-tc.age), CreatedAt: now.Add(-tc.age), ExpiresAt: now.Add(time.Hour)}
		if tc.edit != nil {
			tc.edit(&r)
		}
		got := next(r, tc.seen, tc.ctl, tc.starting, now)
		sameFree := (got.free == nil) == (tc.want.free == nil) && (got.free == nil || got.free.Equal(*tc.want.free))
		if got.to != tc.want.to || got.reason != tc.want.reason || got.runnerFirst != tc.want.runnerFirst || !sameFree {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// Every end reason: which one says that GitHub or the cloud failed a start.
func TestStartFailed(t *testing.T) {
	for reason, want := range map[string]bool{
		"": false, EndDone: false, EndIdle: false, EndRunnerGone: false, EndVMGone: false, EndExpired: false,
		EndDeleteAll: false, EndCancelled: false, EndRestart: false, EndBootTimeout: false,
		EndRegisterRefused: true, EndRegisterFailed: true, EndRegisterTimeout: true, EndCreateTimeout: true, EndProvisionFailed: true,
		endCloud + CloudRefused: true, endCloud + CloudQuota: true, endCloud + CloudUnavailable: true,
	} {
		if got := (Row{EndReason: reason}).StartFailed(); got != want {
			t.Errorf("%q: %v", reason, got)
		}
	}
}
