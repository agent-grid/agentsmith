package pause

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// does is what each runner does, in an answer.
func does(a answer) string {
	var all []string
	for _, r := range a.Runners {
		all = append(all, fmt.Sprint(r.ID, " ", r.State))
	}
	return strings.Join(all, ", ")
}

func TestPauseSealAndSettle(t *testing.T) {
	f := newFake(t)
	a := f.ask(doPause)
	f.want(a, statePaused, "")
	f.frozen("paused")
	if a.V != 1 || a.ID != f.id || a.Boot != f.boot || a.PauseBoot != f.boot || a.ThawIn != 240 || a.FrozenFor != 1 || !a.At.Equal(f.now) ||
		does(a) != "11 frozen, 12 frozen" {
		t.Fatalf("answer %+v", a)
	}
	if !f.closed[f.id] || len(f.timers) != 1 || f.hold {
		t.Fatalf("gate closed %v, timers %v, hold %v", f.closed, f.timers, f.hold)
	}
	a = f.ask(doSeal)
	f.want(a, stateSealed, "")
	f.off("sealed")
	if len(f.timers) != 0 || !f.closed[f.id] || a.ID != f.id || a.ThawIn != 0 || a.FrozenFor != 0 || does(a) != "11 held, 12 held" {
		t.Fatalf("answer %+v, timers %v, gate closed %v", a, f.timers, f.closed)
	}
	f.pass(time.Hour)
	f.off("an hour later")
	f.want(f.ask(doSeal), stateSealed, "") // a further one says it again
	f.want(f.status(), stateSealed, "")
	if len(f.started) > 0 {
		t.Fatalf("started %v", f.started)
	}
	a = f.ask(doThaw, outcome(outcomeFailed))
	f.want(a, stateIdle, "")
	if a.ID != f.id || a.Runners != nil || a.FrozenFor != 0 {
		t.Fatalf("answer %+v", a)
	}
	f.runs("settled")
	if !slices.Equal(f.started, []string{serviceA, serviceB}) {
		t.Fatalf("started %v", f.started)
	}
}

// A seal ends the runners as they are, stopped and frozen, so that none wakes
// up for it. The machine in memory fails a test when one is ended that is not
// frozen or that has a job, when that comes before the hold, and when systemd
// is asked to stop a service in which something is left.
func TestTheOrderOfASeal(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	n := len(f.steps)
	f.want(f.ask(doSeal), stateSealed, "")
	steps := f.steps[n:]
	var order []string
	for _, call := range steps {
		if slices.Contains([]string{"Gate check", "Hold", "Kill", "Off", "StopTimer", "Procs"}, call) && (len(order) == 0 || order[len(order)-1] != call) {
			order = append(order, call)
		}
	}
	// The last look is the one for the answer.
	if want := []string{"Gate check", "Procs", "Hold", "Kill", "Off", "Procs", "StopTimer", "Procs"}; !slices.Equal(order, want) {
		t.Fatalf("got  %v\nwant %v", order, want)
	}
	for _, call := range []string{"Thaw", "Continue", "Start", "Unhold"} {
		if slices.Contains(steps, call) {
			t.Errorf("a seal calls %s", call)
		}
	}
	if f.skipped != 0 {
		t.Errorf("systemd came to start a runner again %d times", f.skipped)
	}
}

func TestThawOrTimerEndsAPause(t *testing.T) {
	f := newFake(t)
	f.want(f.ask(doPause), statePaused, "")
	f.want(f.ask(doThaw), stateIdle, "")
	f.runs("thawed")

	f.id = strings.Repeat("b", 32)
	f.want(f.ask(doPause), statePaused, "")
	f.pass(4*time.Minute - time.Second)
	f.want(f.status(), statePaused, "")
	f.pass(time.Second)
	f.runs("expired")
}

// events are what other programs may do to the machine at any moment.
var events = map[string]func(*fake){
	"a job begins":        func(f *fake) { f.spawn(serviceB, "Runner.Worker") },
	"an update begins":    func(f *fake) { f.spawn(serviceB, "_update.sh") },
	"the listener ends":   func(f *fake) { delete(f.procs, f.listener(serviceB).PID) },
	"its pid is reused":   func(f *fake) { reuse(f, serviceB) },
	"the service stops":   func(f *fake) { f.end(serviceB) },
	"the service is gone": func(f *fake) { f.end(serviceB); delete(f.units, serviceB) },
	"the service restarts": func(f *fake) {
		f.end(serviceB)
		f.begin(serviceB)
	},
	"somebody thaws it": func(f *fake) {
		f.meddled = true
		l := f.listener(serviceB)
		delete(f.ice, l.Cgroup)
		if l.PID != 0 {
			l.Stopped = false
			f.procs[l.PID] = l
		}
		f.spawn(serviceB, "Runner.Worker")
	},
	"another runner starts": func(f *fake) {
		f.add(proc{Parent: 1, UIDs: []int{1500, 1500, 1500, 1500}, Exe: "/srv/r/bin/Runner.Listener", Cgroup: "/user.slice"})
	},
	"another runner is installed": func(f *fake) { f.units["actions.runner.acme.new.service"] = unit{Active: "inactive"} },
	"the account logs in": func(f *fake) {
		f.add(proc{Parent: 1, UIDs: []int{runnerID, runnerID, runnerID, runnerID}, Exe: "/usr/bin/bash", Cgroup: "/user.slice"})
	},
	"a unit of the account starts": func(f *fake) {
		f.units["user@1001.service"] = unit{Active: "active", Sub: "running", User: "1001"}
	},
	"the owner's file breaks":      func(f *fake) { f.fileErr = errors.New("broken") },
	"the start condition goes":     func(f *fake) { f.noCond[serviceB] = true },
	"another unit would stop it":   func(f *fake) { f.tied[serviceB] = true },
	"a unit that it needs stops":   func(f *fake) { f.units[storage] = unit{Active: "inactive"}; f.end(serviceB) },
	"a unit that it needs fails":   func(f *fake) { f.units[storage] = unit{Active: "failed"} },
	"one deeper is about to stop":  func(f *fake) { f.units[disk] = unit{Active: "active", Job: true} },
	"its processes can't be ended": func(f *fake) { f.tough = serviceB },
}

// mend is what a person puts in order again after such an event.
func (f *fake) mend() {
	f.fileErr = nil
	f.supply(serviceB)
	if f.tough != "" {
		if f.units[f.tough].Active == "deactivating" {
			f.end(f.tough)
		}
		f.tough = ""
	}
	if _, ok := f.units[serviceB]; !ok {
		f.units[serviceB] = unit{Active: "inactive", Sub: "dead", User: "runner"}
	}
}

// maybeOff has the events after which a listed runner may be off for good: that
// is not the work of this command.
var maybeOff = []string{"the listener ends", "its pid is reused", "the service stops", "the service is gone", "a unit that it needs stops"}

// reuse ends the listener of a service and gives its pid to another program.
func reuse(f *fake, service string) {
	if l := f.listener(service); l.PID != 0 {
		delete(f.procs, l.PID)
		f.add(proc{PID: l.PID, Parent: 1, UIDs: []int{2000, 2000, 2000, 2000}, Exe: "/usr/bin/database", Cgroup: "/system.slice/db.service"})
	}
}

// atEveryStep runs a scene once for every step it has: the scene arms the hook
// with arm, which calls do before that step.
func atEveryStep(t *testing.T, do func(*fake), scene func(f *fake, arm func(), when string)) {
	t.Helper()
	for n := 1; ; n++ {
		f, done := newFake(t), false
		first := 0
		arm := func() {
			first = len(f.steps)
			f.hook = func(step int, call string) {
				if step == first+n && !done {
					done = true
					do(f)
				}
			}
		}
		scene(f, arm, fmt.Sprintf("before step %d", n))
		if !done {
			if n < 10 {
				t.Fatalf("only %d steps", n)
			}
			return
		}
	}
}

// holds fails the test unless both runners are as the state says, frozen and
// idle or ended, or the next status says that they are not: what happens after
// the last look of a call can't be in its answer. A job is never frozen, not
// even for that long.
func (f *fake) holds(when string) {
	f.t.Helper()
	for _, p := range f.procs {
		if strings.HasSuffix(p.Exe, "/Runner.Worker") && f.ice[p.Cgroup] {
			f.t.Fatalf("%s: a job is frozen", when)
		}
	}
	if a := f.status(); a.Code == "" {
		if a.State == stateSealed {
			f.off(when)
		} else {
			f.frozen(when)
		}
	}
}

// Whatever happens at whatever moment of a pause: either both runners are
// frozen and idle, or everything is taken back. No other process is touched.
func TestAnyEventDuringAPause(t *testing.T) {
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			atEveryStep(t, event, func(f *fake, arm func(), when string) {
				arm()
				a := f.ask(doPause)
				f.hook = nil
				if a.Code == "" {
					f.want(a, statePaused, "")
					f.holds(when)
				} else if a.State == stateIdle {
					f.fileErr = nil
					f.fire() // a timer that is left finds nothing to do
					f.works(when + ", refused with " + a.Code)
				}
				f.fire()
				f.fileErr = nil
				f.works(when + ", after the timer")
			})
		})
	}
}

// The same during a seal. One that is answered holds for good: both runners
// have ended and stay so. One that is refused leaves nothing that the timer
// does not end, and then the runners run again.
func TestAnyEventDuringASeal(t *testing.T) {
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			atEveryStep(t, event, func(f *fake, arm func(), when string) {
				f.want(f.ask(doPause), statePaused, "")
				arm()
				a := f.ask(doSeal)
				f.hook = nil
				if a.State == stateSealed {
					if !f.hold || len(f.timers) != 0 {
						t.Fatalf("%s: sealed with hold %v, timers %v", when, f.hold, f.timers)
					}
					f.holds(when)
					f.want(f.ask(doThaw), stateSealed, codeSealed)
					f.ask(doThaw, outcome(outcomeNeverSent))
				} else if a.Code == "" {
					t.Fatalf("%s: %+v", when, a)
				}
				f.mend()
				f.fire()
				if slices.Contains(maybeOff, name) {
					f.works(when)
				} else {
					f.runs(when)
				}
			})
		})
	}
}

// The same while a pause ends. What is over must not be held up by it, and no
// other process gets a signal.
func TestAnyEventDuringAThaw(t *testing.T) {
	for name, event := range events {
		t.Run(name, func(t *testing.T) {
			for _, sealed := range []bool{false, true} {
				atEveryStep(t, event, func(f *fake, arm func(), when string) {
					f.ask(doPause)
					if sealed {
						f.ask(doSeal)
					}
					arm()
					f.ask(doThaw, outcome(outcomeNeverSent))
					f.hook = nil
					f.mend()
					f.fire()
					if slices.Contains(maybeOff, name) {
						f.works(when)
					} else {
						f.runs(when)
					}
				})
			}
		})
	}
}

// The command crashes at any step of any call, so also between any two writes.
// Up to the seal the timer alone ends what is left, within 5 minutes of the
// first stop. Once it is sealed, a settled thaw does. Until then no runner is
// awake, and a status says if the seal was left half done.
func TestCrashAtEveryStep(t *testing.T) {
	die := func(*fake) { panic(crash{}) }
	settle := func(f *fake, when string) {
		f.hook = nil
		f.fire()
		if a := f.status(); a.State == stateSealed {
			if !f.hold {
				t.Fatalf("%s: sealed without a hold", when)
			}
			if a.Code == "" {
				f.off(when)
			} else {
				f.want(a, stateSealed, codeKill)
			}
			f.asleep(when)
			f.ask(doThaw, outcome(outcomeFailed))
			f.fire()
		}
		f.runs(when)
	}
	t.Run("pause", func(t *testing.T) {
		atEveryStep(t, die, func(f *fake, arm func(), when string) {
			arm()
			f.crashes(func() { f.ask(doPause) })
			settle(f, when)
		})
	})
	t.Run("seal", func(t *testing.T) {
		atEveryStep(t, die, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			arm()
			f.crashes(func() { f.ask(doSeal) })
			settle(f, when)
		})
	})
	t.Run("thaw", func(t *testing.T) {
		atEveryStep(t, die, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			arm()
			f.crashes(func() { f.ask(doThaw) })
			settle(f, when)
		})
	})
	t.Run("settled thaw", func(t *testing.T) {
		atEveryStep(t, die, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			f.ask(doSeal)
			arm()
			f.crashes(func() { f.ask(doThaw, outcome(outcomeFailed)) })
			settle(f, when)
		})
	})
	t.Run("timer", func(t *testing.T) {
		atEveryStep(t, die, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			arm()
			f.crashes(func() { f.expire(f.id) })
			settle(f, when)
		})
	})
}

// The machine restarts at any step of any call. All that was frozen, ended or
// sealed is gone with it: the runners start with the machine, this command
// starts none of them, and a thaw tidies up what is left.
func TestRestartAtEveryStep(t *testing.T) {
	restart := func(f *fake) { f.reboot(); panic(crash{}) }
	for name, calls := range map[string][]func(*fake){
		"pause":        {func(f *fake) { f.ask(doPause) }},
		"seal":         {func(f *fake) { f.ask(doPause) }, func(f *fake) { f.ask(doSeal) }},
		"settled thaw": {func(f *fake) { f.ask(doPause); f.ask(doSeal) }, func(f *fake) { f.ask(doThaw, outcome(outcomeFailed)) }},
		"thaw after a restart": {func(f *fake) { f.ask(doPause); f.ask(doSeal); f.reboot() },
			func(f *fake) { f.ask(doThaw, outcome(outcomeOff)) }},
	} {
		t.Run(name, func(t *testing.T) {
			atEveryStep(t, restart, func(f *fake, arm func(), when string) {
				for _, before := range calls[:len(calls)-1] {
					before(f)
				}
				arm()
				if !f.crashes(func() { calls[len(calls)-1](f) }) {
					f.reboot()
				}
				f.hook, f.started = nil, nil
				for _, s := range []string{serviceA, serviceB} {
					if !f.awake(f.listener(s)) {
						t.Fatalf("%s: %s did not start with the machine", when, s)
					}
				}
				if a := f.status(); a.State == stateSealed || a.State != stateIdle && a.Code == "" {
					t.Fatalf("%s: %+v", when, a)
				}
				f.ask(doThaw, outcome(outcomeOff))
				f.fire()
				f.runs(when)
				if len(f.started) > 0 {
					t.Fatalf("%s: started %v", when, f.started)
				}
			})
		})
	}
}

// After a restart no seal counts any more: a new stop needs a new pause, with
// all its checks. A runner that is off then is off for a reason of its own.
func TestARestartEndsASeal(t *testing.T) {
	for how, settle := range map[string]func(f *fake) answer{
		"off":            func(f *fake) answer { return f.ask(doThaw, outcome(outcomeOff)) },
		"never sent":     func(f *fake) answer { return f.ask(doThaw, outcome(outcomeNeverSent)) },
		"no outcome":     func(f *fake) answer { return f.ask(doThaw) },
		"by an operator": func(f *fake) answer { return f.ask(doRelease) },
	} {
		f := newFake(t)
		f.ask(doPause)
		f.ask(doSeal)
		f.reboot()
		f.end(serviceB)
		a := f.status()
		f.want(a, statePaused, codeBoot)
		if a.PauseBoot == a.Boot || a.ThawIn != 0 || a.FrozenFor != 0 || does(a) != "11 running, 12 other" {
			t.Fatalf("answer %+v", a)
		}
		f.want(f.ask(doSeal), statePaused, codeNotPaused)
		id := f.id
		f.id = strings.Repeat("b", 32)
		f.want(f.ask(doPause), statePaused, codeOpen)
		f.id = id
		n := len(f.steps)
		f.want(settle(f), stateIdle, "")
		f.works(how)
		for _, call := range []string{"Start", "Off", "Kill", "Pin", "Thaw"} {
			if slices.Contains(f.steps[n:], call) {
				t.Errorf("%s: calls %s", how, call)
			}
		}
	}
}

// The way back from a seal: the hold goes, and it is looked whether it is gone.
// Then the runners start, and it is looked whether they run. If either is not
// so, that has a code of its own, for an alarm.
func TestTheWayBack(t *testing.T) {
	sealed := func() *fake {
		f := newFake(t)
		f.ask(doPause)
		f.want(f.ask(doSeal), stateSealed, "")
		return f
	}
	// While the hold is there, nothing is started or called done.
	for name, stays := range map[string]func(*fake){
		"it can't be removed": func(f *fake) { f.fail["Unhold"] = errors.New("read-only") },
		"it comes back":       func(f *fake) { f.hook = func(int, string) { f.hold = true } },
	} {
		f := sealed()
		stays(f)
		f.want(f.ask(doThaw, outcome(outcomeFailed)), stateSealed, codeStart)
		f.fire()
		if f.off(name); slices.Contains(f.steps, "Start") {
			t.Fatalf("%s: a start", name)
		}
		f.hook = nil
		clear(f.fail)
		f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
		f.runs(name + ", asked again")
	}
	// Nor while nobody can tell. The timer goes on once somebody can.
	f := sealed()
	f.hook = func(_ int, call string) {
		if call == "Unhold" {
			f.fail["Held"] = errors.New("the folder can't be read")
		}
	}
	if a := f.ask(doThaw, outcome(outcomeFailed)); a.Code != codeStart || slices.Contains(f.steps, "Start") || len(f.timers) != 1 {
		t.Fatalf("%+v, timers %v", a, f.timers)
	}
	f.hook = nil
	clear(f.fail)
	f.fire()
	f.runs("the folder can be read again")

	// Systemd stops no runner that lives, or that may live: here none has ended.
	for _, can := range []error{nil, errors.New("nobody can tell")} {
		f := newFake(t)
		f.ask(doPause)
		at("Kill", func(*fake) { panic(crash{}) })(f)
		f.crashes(func() { f.ask(doSeal) })
		f.fail["Alive"] = can
		f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
		if f.runs("a seal cut short"); slices.Contains(f.steps, "Off") || len(f.started) > 0 {
			t.Fatalf("stopped or started a runner: %v", f.steps)
		}
	}

	// A start that systemd refuses, or that is no error and has no effect.
	for name, start := range map[string]func(*fake){
		"systemd refuses": func(f *fake) { f.fail["Start"] = errors.New("exit status 1") },
		"the service ends at once": func(f *fake) {
			f.hook = func(int, string) {
				if f.units[serviceA].Active == "active" {
					f.end(serviceA)
				}
			}
		},
		"the condition keeps it back": func(f *fake) {
			f.hook = func(_ int, call string) {
				if slices.Contains(f.steps, "Unhold") {
					f.hold = call == "Start"
				}
			}
		},
		"systemd can't be read": func(f *fake) {
			f.hook = func(_ int, call string) {
				switch call {
				case "Frozen": // the last thing before it
					f.fail["Units"] = errors.New("no answer in time")
				case "Gate open":
					delete(f.fail, "Units")
				}
			}
		},
	} {
		f := sealed()
		start(f)
		a := f.ask(doThaw, outcome(outcomeFailed))
		f.want(a, stateUndoing, codeStart)
		if f.hold || len(f.closed) > 0 || len(f.timers) != 1 || a.Runner == 0 != (name == "systemd can't be read") {
			t.Fatalf("%s: %+v, hold %v, gate %v, timers %v", name, a, f.hold, f.closed, f.timers)
		}
		f.hook = nil
		clear(f.fail)
		f.want(f.status(), stateUndoing, codeStart)
		f.fire()
		f.runs(name + ", tried again")
	}

	// A service that takes some seconds is no failure, and is asked for once.
	f = sealed()
	asked := time.Duration(0)
	f.hook = func(_ int, call string) {
		u := f.units[serviceB]
		if u.Active == "active" && asked == 0 {
			u.Active, asked = "activating", f.up
		} else if u.Active == "activating" && f.up-asked > 4*time.Second {
			u.Active = "active"
		}
		f.units[serviceB] = u
	}
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
	f.hook = nil
	if f.runs("started late"); !slices.Equal(f.started, []string{serviceA, serviceB}) {
		t.Fatalf("started %v", f.started)
	}

	// What no seal has touched is not started: a runner that somebody switches
	// off during a pause stays off.
	f = newFake(t)
	f.ask(doPause)
	f.end(serviceB)
	f.want(f.ask(doThaw), stateIdle, "")
	if f.works("switched off"); len(f.started) > 0 {
		t.Fatalf("started %v", f.started)
	}
}

// refused fails the test unless a pause is refused with the code before
// anything has an effect.
func refused(t *testing.T, do func(*fake), code string) {
	t.Helper()
	f := newFake(t)
	do(f)
	before := fmt.Sprint(f.procs, f.ice)
	a := f.ask(doPause)
	if a.Code != code || a.State == statePaused {
		t.Fatalf("answer %+v, want %s", a, code)
	}
	for _, call := range []string{"Stop", "Freeze", "Gate close", "Hold", "Kill", "Off", "Start"} {
		if slices.Contains(f.steps, call) {
			t.Fatalf("%s before the refusal", call)
		}
	}
	if fmt.Sprint(f.procs, f.ice) != before {
		t.Fatal("something was changed")
	}
}

func TestRefusals(t *testing.T) {
	listener := func(change func(*proc)) func(*fake) {
		return func(f *fake) {
			l := f.listener(serviceB)
			change(&l)
			f.procs[l.PID] = l
		}
	}
	for _, tc := range []struct {
		name string
		do   func(*fake)
		code string
	}{
		{"no owner's file", func(f *fake) { f.fileErr = errors.New("missing") }, codeOwner},
		{"no such agent account", func(f *fake) { delete(f.accounts, "agentsmith") }, codeOwner},
		{"a job runs", func(f *fake) { f.spawn(serviceB, "Runner.Worker") }, codeRunnerBusy},
		{"an update runs", func(f *fake) { f.spawn(serviceB, "_update.sh") }, codeRunnerNotIdle},
		{"a listed runner is off", func(f *fake) { f.end(serviceB) }, codeRunnerInactive},
		{"a listed service is active and does not run", func(f *fake) { u := f.units[serviceB]; u.Sub = "exited"; f.units[serviceB] = u }, codeRunnerInactive},
		{"a listed runner is not installed", func(f *fake) { f.end(serviceB); delete(f.units, serviceB) }, codeRunnerInactive},
		{"a listed runner is about to start", func(f *fake) { u := f.units[serviceB]; u.Active = "activating"; f.units[serviceB] = u }, codeRunnerInactive},
		{"its listener is missing", events["the listener ends"], codeRunnerNotIdle},
		{"the listener is another program", listener(func(p *proc) { p.Exe = "/tmp/bin/Runner.Listener" }), codeRunnerNotIdle},
		{"the listener's file was replaced", listener(func(p *proc) { p.Exe += " (deleted)" }), codeRunnerNotIdle},
		{"it is no child of the launcher", listener(func(p *proc) { p.Parent = 1 }), codeRunnerNotIdle},
		{"the launcher is not systemd's", func(f *fake) {
			p := f.procs[f.units[serviceB].Main]
			p.Parent = 50
			f.procs[p.PID] = p
		}, codeRunnerNotIdle},
		{"the launcher is no shell", func(f *fake) {
			p := f.procs[f.units[serviceB].Main]
			p.Exe = "/usr/bin/python3"
			f.procs[p.PID] = p
		}, codeRunnerNotIdle},
		{"a job left something behind", func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{runnerID}, Exe: "/usr/bin/daemon", Cgroup: "/system.slice/" + serviceB})
		}, codeRunnerNotIdle},
		{"something is in a cgroup below", func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/usr/bin/daemon", Cgroup: "/system.slice/" + serviceB + "/job"})
		}, codeRunnerNotIdle},
		{"it was stopped before", listener(func(p *proc) { p.Stopped = true }), codeRunnerNotIdle},
		{"the service was frozen before", func(f *fake) { f.ice["/system.slice/"+serviceB] = true }, codeRunnerNotIdle},
		{"a runner service that isn't listed", func(f *fake) { f.run("actions.runner.acme.extra.service") }, codeRunnerUnknown},
		{"one that is only installed", events["another runner is installed"], codeRunnerUnknown},
		{"a runner that is no service", events["another runner starts"], codeRunnerUnknown},
		{"one whose file is gone", func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/srv/r/bin/Runner.Listener (deleted)"})
		}, codeRunnerUnknown},
		{"its job, whose file is gone", func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/srv/r/bin/Runner.Worker (deleted)"})
		}, codeRunnerUnknown},
		{"a login of the account", events["the account logs in"], codeAccountActive},
		{"a unit of the account by uid", events["a unit of the account starts"], codeAccountActive},
		{"a unit of the account by name", func(f *fake) { f.units["watch.service"] = unit{Active: "activating", User: "runner"} }, codeAccountActive},
		{"a cgroup that is not the service's own", func(f *fake) {
			u := f.units[serviceB]
			for pid, p := range f.procs {
				if p.Cgroup == u.Cgroup {
					p.Cgroup = "/ci.slice"
					f.procs[pid] = p
				}
			}
			u.Cgroup = "/ci.slice"
			f.units[serviceB] = u
		}, codeRunnerNotIdle},
		{"no start condition", events["the start condition goes"], codeCondition},
		{"another unit would stop it", events["another unit would stop it"], codeOtherStop},
		{"a systemd that does not show every such unit", func(f *fake) { f.systemd = 248 }, codeSystemd},
		{"a systemd that would not start it again", func(f *fake) { f.systemd = 256 }, codeSystemd},
		{"a systemd without a version", func(f *fake) { f.fail["Version"] = errors.New("x") }, codeSystemd},
		{"a runner as root", func(f *fake) { u := f.units[serviceB]; u.User = ""; f.units[serviceB] = u }, codeAccountRoot},
		{"an account with uid 0", func(f *fake) { f.accounts["runner"] = account{UID: 0} }, codeAccountRoot},
		{"a process with uid 0", listener(func(p *proc) { p.UIDs = []int{runnerID, 0, runnerID, runnerID} }), codeAccountRoot},
		{"a process of another account", listener(func(p *proc) { p.UIDs = []int{1500, 1500, 1500, 1500} }), codeRunnerChanged},
		{"a runner as the agent", func(f *fake) { f.accounts["agentsmith"] = account{UID: runnerID} }, codeAccountAgent},
		{"an account with sudo", func(f *fake) { f.accounts["runner"] = account{UID: runnerID, Sudo: true} }, codeAccountSudo},
		{"an account in a root group", func(f *fake) { f.accounts["runner"] = account{UID: runnerID, Groups: []string{"lxd"}} }, codeAccountGroup},
		{"a service with a root group", listener(func(p *proc) { p.Groups = []int{runnerID, 999} }), codeAccountGroup},
		{"the account can't be read", func(f *fake) { delete(f.accounts, "runner") }, codeSystem},
		{"systemd can't be read", func(f *fake) { f.fail["Units"] = errors.New("x") }, codeSystem},
		{"the processes can't be read", func(f *fake) { f.fail["Procs"] = errors.New("x") }, codeSystem},
		{"nobody can tell whether it is frozen", func(f *fake) { f.fail["Frozen"] = errors.New("x") }, codeSystem},
		{"no gate", func(f *fake) { f.fail["GateSum"] = errors.New("missing") }, codeGate},
		{"no timer", func(f *fake) { f.fail["SetTimer"] = errors.New("x") }, codeTimer},
		{"another call at work", func(f *fake) { f.locked = true }, codeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) { refused(t, tc.do, tc.code) })
	}
	// Which runner it is about is said by its id.
	f := newFake(t)
	f.spawn(serviceB, "Runner.Worker")
	if a := f.ask(doPause); a.Runner != 12 {
		t.Fatalf("answer %+v", a)
	}
}

// Every unit that a listed service needs has to be active, with nothing about to
// change, however deep in the chain it is: systemd passes its stop on, which
// would wake the runner. A refusal names the unit.
func TestNeededUnits(t *testing.T) {
	for depth, name := range []string{storage, "srv-data.mount", disk} {
		for what, do := range map[string]func(*fake){
			"is off":             func(f *fake) { f.units[name] = unit{Active: "inactive"} },
			"has failed":         func(f *fake) { f.units[name] = unit{Active: "failed"} },
			"is being stopped":   func(f *fake) { f.units[name] = unit{Active: "deactivating"} },
			"is being started":   func(f *fake) { f.units[name] = unit{Active: "activating"} },
			"is about to change": func(f *fake) { f.units[name] = unit{Active: "active", Job: true} },
			"is missing":         func(f *fake) { delete(f.units, name) },
		} {
			t.Run(fmt.Sprintf("one %d deep %s", depth+1, what), func(t *testing.T) {
				refused(t, do, codeNeeded)
				about := func(a answer) {
					t.Helper()
					if a.Runner != 12 || a.Unit != name {
						t.Errorf("it is about %s: %+v", name, a)
					}
				}
				f := newFake(t)
				do(f)
				about(f.ask(doPause))

				// The same once the runners are frozen.
				f = newFake(t)
				f.ask(doPause)
				do(f)
				a := f.status()
				f.want(a, statePaused, codeNeeded)
				about(a)
				a = f.ask(doSeal)
				f.want(a, stateIdle, codeNeeded)
				about(a)
				if slices.Contains(f.steps, "Kill") {
					t.Error("the runners were ended")
				}
				f.runs("refused")
			})
		}
	}
	// A stop or a restart of the runner's own service may be about to come too.
	own := func(f *fake) { u := f.units[serviceB]; u.Job = true; f.units[serviceB] = u }
	refused(t, own, codeNeeded)
	f := newFake(t)
	own(f)
	if a := f.ask(doPause); a.Runner != 12 || a.Unit != serviceB {
		t.Errorf("%+v", a)
	}
	refused(t, func(f *fake) { f.fail["Show"] = errors.New("x") }, codeSystem)
}

// The owner can see what the runners need, and that differs between machines.
// While no pause is on, nothing in that list is refused.
func TestAStatusShowsWhatTheRunnersNeed(t *testing.T) {
	all := func(change ...need) []need {
		list := []need{{"-.mount", "active", false}, {"-.slice", "active", false}, {disk, "active", false}, {"srv-data.mount", "active", false},
			{storage, "active", false}, {"sysinit.target", "active", false}, {"system.slice", "active", false}}
		for _, c := range change {
			list[slices.IndexFunc(list, func(n need) bool { return n.Unit == c.Unit })] = c
		}
		return list
	}
	f := newFake(t)
	shows := func(state, code string, want []need) {
		t.Helper()
		a := f.status()
		if f.want(a, state, code); !slices.Equal(a.Needs, want) {
			t.Errorf("%s: needs %v, want %v", state, a.Needs, want)
		}
	}
	shows(stateIdle, "", all())
	f.units[storage], f.units[disk] = unit{Active: "failed"}, unit{Active: "active", Job: true}
	shows(stateIdle, "", all(need{storage, "failed", false}, need{disk, "active", true}))
	f.needs[disk] = []string{storage, serviceB} // a circle, which systemd allows here
	shows(stateIdle, "", all(need{storage, "failed", false}, need{disk, "active", true}))
	f.mend()
	f.ask(doPause)
	shows(statePaused, "", all())
	f.ask(doSeal)
	shows(stateSealed, "", nil)
	f.ask(doThaw, outcome(outcomeFailed))

	// It is no reason to refuse a status that this can't be read.
	f.fail["Show"] = errors.New("x")
	shows(stateIdle, "", nil)
	delete(f.fail, "Show")
	f.fileErr = errors.New("missing")
	shows(stateIdle, "", nil)
}

// What the runners need may end with them, once they are sealed.
func TestWhatEndsWithTheRunners(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	at("Off", func(f *fake) { f.units[storage] = unit{Active: "inactive"} })(f)
	f.want(f.ask(doSeal), stateSealed, "")
	f.want(f.status(), stateSealed, "")
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
	f.runs("on the way back")
	if f.units[storage].Active != "active" {
		t.Fatal("systemd has not started it with the runner")
	}
}

// A unit that a frozen runner needs was stopped after the freeze, and is back
// before anybody looked. With it systemd has stopped the runner, or begun to,
// and has so thawed it. The seal has to see that by the runner alone, up to its
// last step before it ends anything.
func TestASealSeesThatANeededUnitWasStopped(t *testing.T) {
	for name, do := range map[string]func(*fake){
		"the runner is off":      func(f *fake) { f.end(serviceB) },
		"the runner is back too": events["the service restarts"],
		"the runner is being stopped": func(f *fake) {
			u := f.units[serviceB]
			delete(f.ice, u.Cgroup)
			u.Active, u.Sub = "deactivating", "stop-sigterm"
			f.units[serviceB] = u
		},
		"the runner was only thawed": func(f *fake) { delete(f.ice, "/system.slice/"+serviceB) },
	} {
		for _, call := range []string{"Gate check", "Hold"} {
			f := newFake(t)
			f.want(f.ask(doPause), statePaused, "")
			at(call, do)(f)
			a := f.ask(doSeal)
			f.hook = nil
			// Right before the hold it is written down that the runners may have
			// ended. So from there on they are started, which has to wait for the stop.
			waits := call == "Hold" && f.units[serviceB].Active == "deactivating"
			if waits && (a.State != stateUndoing || a.Code != codeStart) || !waits && (a.State != stateIdle || a.Code != codeRunnerChanged) {
				t.Errorf("%s, before %s: %+v", name, call, a)
			}
			if slices.Contains(f.steps, "Kill") {
				t.Errorf("%s, before %s: a runner was ended", name, call)
			}
			if waits {
				f.end(serviceB)
				f.fire()
				f.runs(name)
			}
		}
	}
}

// at arms an event for the first time that a call is made.
func at(call string, event func(*fake)) func(*fake) {
	return func(f *fake) {
		f.hook = func(_ int, now string) {
			if now == call {
				f.hook = nil
				event(f)
			}
		}
	}
}

// What is not in the way of a pause.
func TestNoRefusal(t *testing.T) {
	for name, do := range map[string]func(*fake){
		"a unit of the account that has ended": func(f *fake) { f.units["old.service"] = unit{Active: "failed", User: "runner"} },
		"a process of it that has ended": func(f *fake) {
			f.add(proc{Parent: 50, UIDs: []int{runnerID}, Dead: true})
		},
		"the first systemd that shows all":  func(f *fake) { f.systemd = 249 },
		"the last one that starts it again": func(f *fake) { f.systemd = 255 },
		"a cgroup that only begins like a runner's": func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/usr/bin/x", Cgroup: "/system.slice/" + serviceB + "-x"})
		},
		"units that are nothing to it": func(f *fake) {
			f.units["web.service"] = unit{Active: "active"}
			f.noCond["web.service"], f.tied["web.service"] = true, true
		},
		"other accounts": func(f *fake) {
			f.units["web.service"] = unit{Active: "active", User: "web"}
			f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/usr/bin/bash", Cgroup: "/user.slice"})
		},
	} {
		f := newFake(t)
		do(f)
		if a := f.ask(doPause); a.State != statePaused || a.Code != "" {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

// What can go wrong once the work has begun is taken back at once.
func TestFailuresOnTheWay(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		do         func(*fake)
	}{
		{"the state can't be written", codeState, func(f *fake) {
			f.hook = func(_ int, call string) {
				if call == "Gate close" {
					f.fail["Save"] = errors.New("disk full")
				}
				if call == "Continue" {
					delete(f.fail, "Save")
				}
			}
		}},
		{"a stop fails", codeSystem, func(f *fake) { f.fail["Stop"] = errors.New("x") }},
		{"a listener ends before its stop", codeRunnerChanged, at("Stop", func(f *fake) { reuse(f, serviceA) })},
		{"the time can't be read", codeSystem, at("Gate close", func(f *fake) {
			f.fail["Uptime"] = errors.New("x")
			f.hook = func(_ int, call string) {
				if call == "Gate open" {
					delete(f.fail, "Uptime")
				}
			}
		})},
		{"a job begins", codeRunnerBusy, at("Stop", events["a job begins"])},
		{"an update begins", codeRunnerNotIdle, at("Stop", events["an update begins"])},
		{"another runner starts", codeRunnerUnknown, at("Stop", events["another runner starts"])},
		{"the account logs in", codeAccountActive, at("Freeze", events["the account logs in"])},
		{"the service restarts and somebody stops it", codeRunnerChanged, at("Freeze", func(f *fake) {
			events["the service restarts"](f)
			l := f.listener(serviceB)
			l.Stopped = true
			f.procs[l.PID] = l
			f.hook = func(int, string) {
				if l := f.listener(serviceB); len(f.closed) == 0 && l.Stopped { // they let it go on later
					l.Stopped = false
					f.procs[l.PID] = l
				}
			}
		})},
		{"a freeze fails", codeFreeze, func(f *fake) { f.fail["Freeze"] = errors.New("x") }},
		{"a freeze is never confirmed", codeFreeze, func(f *fake) {
			f.hook = func(_ int, call string) { clear(f.ice) }
		}},
		{"a listener never stops", codeFreeze, func(f *fake) {
			f.hook = func(_ int, call string) {
				l := f.listener(serviceA)
				l.Stopped = false
				f.procs[l.PID] = l
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			tc.do(f)
			f.want(f.ask(doPause), stateIdle, tc.code)
			f.hook = nil
			f.works("undone")
		})
	}
}

// The kernel may need a moment to freeze or thaw a service. That is no failure.
func TestAFreezeOrThawThatShowsLate(t *testing.T) {
	f := newFake(t)
	late := func(done string) {
		first := len(f.steps)
		f.hook = func(_ int, call string) {
			now := f.steps[first:]
			if call != "Frozen" || !slices.Contains(now, done) {
				return
			}
			if (done == "Freeze") == slices.Contains(now, "Sleep") {
				f.ice["/system.slice/"+serviceB] = true
			} else {
				delete(f.ice, "/system.slice/"+serviceB)
			}
		}
	}
	late("Freeze")
	f.want(f.ask(doPause), statePaused, "")
	f.frozen("frozen late")
	late("Thaw")
	f.want(f.ask(doThaw), stateIdle, "")
	f.hook = nil
	f.runs("thawed late")
}

// Waiting ends in time on a machine that answers slowly. The lock is held
// meanwhile, and the timer needs it too.
func TestSlowAnswersCountAsWaiting(t *testing.T) {
	f := newFake(t)
	slow := func(ice func()) {
		f.hook = func(_ int, call string) {
			ice()
			if call == "Units" {
				f.now, f.up = f.now.Add(2*time.Second), f.up+2*time.Second
			}
		}
	}
	inTime := func(do, state, code string) {
		t.Helper()
		began := f.now
		f.want(f.ask(do), state, code)
		if took := f.now.Sub(began); took > 6*settleTime {
			t.Fatalf("a %s took %v", do, took)
		}
	}
	slow(func() { clear(f.ice) })
	inTime(doPause, stateIdle, codeFreeze)
	f.hook, f.id = nil, strings.Repeat("b", 32)
	f.want(f.ask(doPause), statePaused, "")
	slow(func() { f.ice["/system.slice/"+serviceB] = true })
	inTime(doThaw, stateUndoing, codeThaw)
}

// When systemd hangs in the middle of a pause, the listeners that are only
// stopped go on before it is asked for anything else.
func TestListenersDoNotWaitForSystemd(t *testing.T) {
	f := newFake(t)
	f.fail["Freeze"] = errors.New("no answer in time")
	f.hook = func(_ int, call string) {
		if call == "Thaw" {
			for _, s := range []string{serviceA, serviceB} {
				if f.listener(s).Stopped {
					t.Fatalf("%s waits for systemd", s)
				}
			}
		}
	}
	f.want(f.ask(doPause), stateIdle, codeFreeze)
	if n := len(slices.DeleteFunc(slices.Clone(f.steps), func(call string) bool { return call != "Freeze" })); n != 1 || !slices.Contains(f.steps, "Thaw") {
		t.Fatalf("systemd was asked for %d more freezes, or not to thaw: a freeze could still come", n-1)
	}
	f.hook = nil
	f.runs("undone")
}

// A thaw that isn't confirmed is never called done; the timer goes on.
func TestPartialThawIsTriedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(*fake)
	}{
		{"systemd refuses", func(f *fake) { f.fail["Thaw"] = errors.New("busy") }},
		{"systemd refuses while nothing is frozen yet", func(f *fake) {
			f.fail["Thaw"] = errors.New("busy: a freeze is under way")
			f.hook = func(int, string) { clear(f.ice) }
		}},
		{"it stays frozen", func(f *fake) {
			f.hook = func(int, string) { f.ice["/system.slice/"+serviceB] = true }
		}},
		{"the listener can't be continued", func(f *fake) { f.fail["Continue"] = errors.New("x") }},
		{"the listener stays stopped", func(f *fake) {
			f.hook = func(int, string) {
				l := f.listener(serviceB)
				l.Stopped = true
				f.procs[l.PID] = l
			}
		}},
		{"nobody can tell whether it is frozen", func(f *fake) { f.fail["Frozen"] = errors.New("x") }},
		{"systemd can't be read", func(f *fake) { f.fail["Units"] = errors.New("x") }},
		{"the processes can't be read", func(f *fake) { f.fail["Procs"] = errors.New("x") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.want(f.ask(doPause), statePaused, "")
			tc.do(f)
			a := f.ask(doThaw)
			f.want(a, stateUndoing, codeThaw)
			if len(f.timers) != 1 {
				t.Fatal("nothing tries again")
			}
			f.hook, f.fail = nil, map[string]error{}
			f.want(f.status(), stateUndoing, codeThaw) // the reason is kept
			f.want(f.ask(doSeal), stateUndoing, codeNotPaused)
			f.id = strings.Repeat("c", 32)
			f.want(f.ask(doPause), stateUndoing, codeOpen)
			f.fire()
			f.runs("tried again")
		})
	}
}

// A pause that is not as it was is ended by a seal, not sealed. That goes for
// all that somebody else can do between the freeze and the seal, before the
// last look as well as after it: nothing is ended that is not frozen.
func TestSealRefusesWhatHasChanged(t *testing.T) {
	change := func(do func(l *proc, u *unit)) func(*fake) {
		return func(f *fake) {
			l, u := f.listener(serviceB), f.units[serviceB]
			do(&l, &u)
			f.procs[l.PID], f.units[serviceB] = l, u
		}
	}
	for name, tc := range map[string]struct {
		do   func(*fake)
		code string
	}{
		"somebody thaws it":           {events["somebody thaws it"], codeRunnerChanged},
		"the service stops":           {events["the service stops"], codeRunnerChanged},
		"the service restarts":        {events["the service restarts"], codeRunnerChanged},
		"another runner starts":       {events["another runner starts"], codeRunnerUnknown},
		"the account logs in":         {events["the account logs in"], codeAccountActive},
		"the start condition goes":    {events["the start condition goes"], codeCondition},
		"another unit would stop it":  {events["another unit would stop it"], codeOtherStop},
		"it is thawed, still stopped": {func(f *fake) { delete(f.ice, "/system.slice/"+serviceB) }, codeRunnerChanged},
		"it goes on, still frozen":    {change(func(l *proc, _ *unit) { l.Stopped = false }), codeRunnerChanged},
	} {
		f := newFake(t)
		f.ask(doPause)
		tc.do(f)
		f.want(f.ask(doSeal), stateIdle, tc.code)
		if slices.Contains(f.steps, "Hold") || slices.Contains(f.steps, "Kill") {
			t.Fatalf("%s: a hold was written, or a runner ended", name)
		}
		f.works(name)
	}
	// Another listener has its pid: that one is not ours, so nobody touches it.
	f := newFake(t)
	f.ask(doPause)
	change(func(l *proc, _ *unit) { l.Start++ })(f)
	f.want(f.ask(doSeal), stateIdle, codeRunnerChanged)
	if !f.listener(serviceB).Stopped || slices.Contains(f.steps, "Hold") || slices.Contains(f.steps, "Kill") {
		t.Fatalf("another process was ended or got a signal: %v", f.steps)
	}
	// Right after the last look, before the hold is written and after it.
	once := func(call string, held bool) func(*fake) { // it fails a single time
		return func(f *fake) {
			f.hook = func(_ int, now string) {
				if clear(f.fail); now == call && f.hold == held {
					f.hook = func(int, string) { f.hook = nil; clear(f.fail) }
					f.fail[call] = errors.New("x")
				}
			}
		}
	}
	for name, tc := range map[string]struct {
		do   func(*fake)
		code string
	}{
		"somebody thaws it":                    {at("Hold", events["somebody thaws it"]), codeRunnerChanged},
		"the service restarts":                 {at("Hold", events["the service restarts"]), codeRunnerChanged},
		"it can't be noted":                    {at("Save", once("Save", false)), codeState},
		"the hold can't be written":            {once("Hold", false), codeState},
		"nobody can tell whether it is frozen": {once("Frozen", true), codeRunnerChanged},
	} {
		f := newFake(t)
		f.ask(doPause)
		tc.do(f)
		f.want(f.ask(doSeal), stateIdle, tc.code)
		if slices.Contains(f.steps, "Kill") || name == "it can't be noted" && slices.Contains(f.steps, "Hold") {
			t.Fatalf("%s: a runner was ended, or a hold written", name)
		}
		f.runs(name)
	}
}

// Whatever goes wrong while the runners are ended is said, so that nothing is
// sent, and undone: the hold goes and all runners run again. Systemd is asked
// for nothing that could wake a runner that is still there.
func TestAKillThatFails(t *testing.T) {
	second := func(f *fake) { // the first runner has ended by then
		f.hook = func(_ int, call string) {
			if call == "Kill" && f.listener(serviceA).PID == 0 {
				f.fail["Kill"] = errors.New("no such file")
			}
		}
	}
	for name, tc := range map[string]struct {
		do     func(*fake)
		runner int64
	}{
		"the kernel can't":      {func(f *fake) { f.fail["Kill"] = errors.New("no such file") }, 11},
		"only one can be ended": {second, 12},
		"nobody can tell":       {at("Kill", func(f *fake) { f.fail["Alive"] = errors.New("x") }), 12},
	} {
		f := newFake(t)
		f.ask(doPause)
		tc.do(f)
		a := f.ask(doSeal)
		f.want(a, stateIdle, codeKill)
		if a.Runner != tc.runner {
			t.Fatalf("%s: %+v", name, a)
		}
		f.hook = nil
		clear(f.fail)
		f.runs(name)
	}

	// One that does not end in 5 seconds.
	f := newFake(t)
	f.ask(doPause)
	f.tough = serviceB
	began := f.now
	a := f.ask(doSeal)
	if a.Code != codeKill && a.Code != codeStart && a.Code != codeThaw || a.State != stateUndoing || a.Runner != 12 || f.hold {
		t.Fatalf("%+v, hold %v", a, f.hold)
	}
	if !strings.Contains(f.out.String(), "cause=kill_failed") {
		t.Fatalf("not said:\n%s", f.out.String())
	}
	if took := f.now.Sub(began); took < settleTime || took > 4*settleTime {
		t.Fatalf("it took %v", took)
	}
	if u := f.units[serviceA]; u.Active != "active" {
		t.Fatalf("the other one waits for it: %+v", u)
	}
	f.pass(time.Minute)
	f.mend()
	f.fire()
	f.runs("it has ended at last")

	// One that needs a moment is no failure.
	f = newFake(t)
	f.ask(doPause)
	f.tough = serviceB
	f.hook = func(_ int, call string) {
		if call == "Sleep" {
			f.end(serviceB)
			f.units[serviceB] = unit{Active: "failed", Sub: "failed", User: "runner"}
		}
	}
	f.want(f.ask(doSeal), stateSealed, "")
	f.hook = nil
	f.off("ended late")
}

// The look after the end. Every service is off for good, with nothing of it
// left anywhere and nothing that would start it.
func TestTheLastCheckOfASeal(t *testing.T) {
	set := func(change func(*unit)) func(*fake) {
		return func(f *fake) {
			u := f.units[serviceB]
			change(&u)
			f.units[serviceB] = u
		}
	}
	runner := func(exe, cgroup string) func(*fake) {
		return func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{runnerID, runnerID, runnerID, runnerID}, Exe: exe, Cgroup: cgroup})
		}
	}
	for name, tc := range map[string]struct {
		do   func(*fake)
		code string
	}{
		"systemd will start it again soon": {set(func(u *unit) { u.Active, u.Sub = "activating", "auto-restart" }), codeKill},
		"it starts":                        {set(func(u *unit) { u.Active, u.Sub = "activating", "condition" }), codeKill},
		"it still stops":                   {set(func(u *unit) { u.Active, u.Sub = "deactivating", "stop-post" }), codeKill},
		"it is marked as failed":           {set(func(u *unit) { u.Active, u.Sub = "failed", "failed" }), codeKill},
		"it is active":                     {set(func(u *unit) { u.Active, u.Sub = "active", "exited" }), codeKill},
		"a start is queued":                {set(func(u *unit) { u.Job = true }), codeKill},
		"it is gone":                       {func(f *fake) { f.units[serviceB] = unit{} }, codeKill},
		"something is left in its cgroup": {func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{runnerID}, Exe: "/usr/bin/x", Cgroup: "/system.slice/" + serviceB})
		}, codeKill},
		"or in one below": {func(f *fake) {
			f.add(proc{Parent: 1, UIDs: []int{runnerID}, Exe: "/usr/bin/x", Cgroup: "/system.slice/" + serviceB + "/x"})
		}, codeKill},
		"a listener elsewhere":             {runner("/home/runner/bin/Runner.Listener", "/user.slice"), codeRunnerUnknown},
		"a worker elsewhere":               {runner("/home/runner/bin/Runner.Worker", "/user.slice"), codeRunnerUnknown},
		"something else of the account":    {runner("/usr/bin/bash", "/user.slice"), codeAccountActive},
		"a unit of the account":            {events["a unit of the account starts"], codeAccountActive},
		"a unit of it by name":             {func(f *fake) { f.units["watch.service"] = unit{Active: "active", User: "runner"} }, codeAccountActive},
		"the condition is gone":            {events["the start condition goes"], codeCondition},
		"the hold is gone":                 {func(f *fake) { f.hold = false }, codeRunnerChanged},
		"the condition can't see the hold": {func(f *fake) { f.fail["Held"] = errors.New("a link that leads nowhere") }, codeState},
		"systemd can't be read":            {func(f *fake) { f.fail["Units"] = errors.New("x") }, codeSystem},
		"the processes can't be read":      {func(f *fake) { f.fail["Procs"] = errors.New("x") }, codeSystem},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.ask(doPause)
			offs := 0
			f.hook = func(_ int, call string) {
				if call == "Off" {
					offs++
				} else if offs == 2 { // both have ended and are stopped
					f.hook = nil
					before := len(f.procs)
					tc.do(f)
					f.hook = func(_ int, call string) {
						if call == "Unhold" || call == "Off" { // what was wrong is over
							clear(f.fail)
							for pid := range f.procs {
								if len(f.procs) > before && pid == f.pid-1 {
									delete(f.procs, pid)
								}
							}
						}
					}
				}
			}
			a := f.ask(doSeal)
			f.hook = nil
			if a.Code != tc.code || a.State == stateSealed {
				t.Fatalf("%+v, want %s", a, tc.code)
			}
			clear(f.fail)
			f.mend()
			f.fire()
			if f.runs(name); len(f.started) != 2 {
				t.Fatalf("started %v", f.started)
			}
			if i := slices.Index(f.steps, "StopTimer"); i < slices.Index(f.steps, "Unhold") && f.steps[i-1] != "Alive" && f.steps[i-1] != "Off" {
				t.Fatalf("the timer was stopped before the seal was complete: %v", f.steps)
			}
		})
	}

	// What has ended is not left, even while nobody has taken note of it yet.
	f := newFake(t)
	f.ask(doPause)
	at("Off", func(f *fake) {
		f.add(proc{Parent: 1, UIDs: []int{runnerID}, Cgroup: "/system.slice/" + serviceA, Dead: true})
	})(f)
	f.want(f.ask(doSeal), stateSealed, "")

	// A service that isn't enabled is dropped by systemd once it is off. It is
	// asked for by name, so what is known of it is still known.
	f = newFake(t)
	f.forgets = true
	f.ask(doPause)
	f.want(f.ask(doSeal), stateSealed, "")
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
	f.runs("not enabled")
}

// After a restart nothing of an unsealed pause is left but the state and the
// closed gate. Only a thaw ends it.
func TestUnsealedPauseAfterARestart(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.reboot()
	a := f.status()
	f.want(a, statePaused, codeBoot)
	if a.Runners[0].State != runnerRunning || a.PauseBoot == a.Boot || a.ThawIn != 0 || a.FrozenFor != 0 {
		t.Fatalf("answer %+v", a)
	}
	f.want(f.ask(doSeal), statePaused, codeNotPaused)
	if slices.Contains(f.steps, "Gate check") || f.hold {
		t.Fatal("a seal began")
	}
	// What can't be undone at once is tried again here too.
	f.gateSum = "sum-2"
	f.want(f.ask(doThaw), stateUndoing, codeGateOpen)
	if len(f.timers) != 1 {
		t.Fatal("nothing tries again")
	}
	f.gateSum = "sum-1"
	f.fire()
	f.runs("thawed")
}

// The recorded processes are of one boot. In the next one, another process
// may have the same pid and even the same start time.
func TestNoSignalAfterARestart(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		f := newFake(t)
		f.ask(doPause)
		twin := f.listener(serviceA)
		if sealed {
			f.ask(doSeal)
		}
		f.reboot()
		twin.UIDs, twin.Exe, twin.Cgroup = []int{2000}, "/usr/bin/database", "/system.slice/db.service"
		f.procs[twin.PID] = twin
		n := len(f.steps)
		f.want(f.ask(doThaw, outcome(outcomeOff)), stateIdle, "")
		if !f.procs[twin.PID].Stopped || slices.Contains(f.steps[n:], "Pin") {
			t.Fatal("another process got a signal")
		}
	}
}

func TestTimerAgainstSealAndThaw(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	left := f.timers[f.id]
	f.ask(doSeal)
	f.timers[f.id] = left // it could not be stopped
	f.fire()
	f.want(f.status(), stateSealed, "")
	f.off("sealed")

	// It ends only its own pause.
	f = newFake(t)
	f.ask(doPause)
	other, err := fromTimer(left.arg)
	if other.ID = strings.Repeat("d", 32); err != nil {
		t.Fatal(err)
	}
	f.engine().expire(other)
	f.want(f.status(), statePaused, "")

	// First come, first served: a seal after the thaw finds nothing.
	f.want(f.ask(doThaw), stateIdle, "")
	f.want(f.ask(doSeal), stateIdle, codeOver)
	if f.hold {
		t.Fatal("a refused seal left a hold")
	}
	f.id = strings.Repeat("e", 32)
	f.want(f.ask(doSeal), stateIdle, codeNotPaused)
}

// A seal comes at most 3:30 after the first stop. Neither the time that the
// owner's program took before it counts, nor what the date does. One that is
// too late ends the pause at once.
func TestSealComesInTime(t *testing.T) {
	const limit = 3*time.Minute + 30*time.Second
	for age, code := range map[time.Duration]string{limit: "", limit + time.Second: codeTooLate} {
		f := newFake(t)
		first := time.Duration(0)
		f.hook = func(_ int, call string) {
			if call == "Gate close" || call == "Stop" {
				if call == "Stop" && first == 0 {
					first = f.up
				}
				f.up += 3 * time.Second
			}
		}
		f.want(f.ask(doPause), statePaused, "")
		f.hook = nil
		f.up, f.now = first+age, f.now.Add(-time.Hour)
		if code == "" {
			f.want(f.ask(doSeal), stateSealed, "")
		} else {
			f.want(f.ask(doSeal), stateIdle, code)
			f.runs("too late")
		}
	}

	// A new pause has a time of its own, but only once the old one is over.
	f := newFake(t)
	f.ask(doPause)
	f.pass(limit)
	f.want(f.ask(doPause), statePaused, codeOpen)
	f.want(f.ask(doThaw), stateIdle, "")
	f.want(f.ask(doPause), stateIdle, codeOver)
	f.id = strings.Repeat("b", 32)
	f.want(f.ask(doPause), statePaused, "")
	f.pass(limit)
	f.want(f.ask(doSeal), stateSealed, "")
}

// The limits hold for the last step too, right before the first runner is
// ended, whatever has taken the time: the owner's program, a slow disk or a
// slow look. A request that was good when it came may be too old by then.
func TestTheLastStepIsInTime(t *testing.T) {
	const limit = 3*time.Minute + 30*time.Second
	for _, call := range []string{"Gate check", "Procs", "Save", "Hold", "Frozen"} {
		for code, slow := range map[string]func(f *fake){
			codeTooLate: func(f *fake) { f.up += limit },
			codeExpired: func(f *fake) { f.now = f.now.Add(30 * time.Second) },
		} {
			f := newFake(t)
			f.ask(doPause)
			f.up += time.Second
			held := false
			f.hook = func(_ int, now string) {
				held = held || now == "Hold"
				if now == call && (call != "Frozen" || held) {
					f.hook = nil
					slow(f)
				}
			}
			f.want(f.ask(doSeal, func(r *request) { r.Expires = f.now.Add(30 * time.Second).Unix() }), stateIdle, code)
			if slices.Contains(f.steps, "Kill") {
				t.Fatalf("%s at %s: a runner was ended", code, call)
			}
			f.runs(code + " at " + call)
		}
	}
	// Just in time.
	f := newFake(t)
	f.ask(doPause)
	at("Hold", func(f *fake) { f.up, f.now = f.up+limit, f.now.Add(29*time.Second) })(f)
	f.want(f.ask(doSeal, func(r *request) { r.Expires = f.now.Add(30 * time.Second).Unix() }), stateSealed, "")
	// Without a clock nobody knows.
	f = newFake(t)
	f.ask(doPause)
	at("Gate check", func(f *fake) { f.fail["Uptime"] = errors.New("x") })(f)
	if a := f.ask(doSeal); a.Code != codeSystem || slices.Contains(f.steps, "Hold") {
		t.Fatalf("%+v", a)
	}
}

// How long the runners are frozen is in every answer and in the log, until a
// thaw is confirmed. So when one fails, an alarm can be raised in time.
func TestTheAgeOfTheFreeze(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.pass(100 * time.Second)
	if a := f.status(); a.FrozenFor != 101 || a.ThawIn != 140 {
		t.Fatalf("%+v", a)
	}
	f.fail["Thaw"] = errors.New("busy")
	f.pass(200 * time.Second) // the timer has tried since 4:00
	a := f.status()
	f.want(a, stateUndoing, codeThaw)
	if a.FrozenFor < 301 || a.FrozenFor > 310 || a.ThawIn != 0 {
		t.Fatalf("%+v", a)
	}
	tries := regexp.MustCompile(`do=expire .*frozen_for=(2[4-9]|30)[0-9] code=thaw_failed `).FindAllString(f.out.String(), -1)
	if len(tries) < 5 || len(tries) != strings.Count(f.out.String(), "do=expire") {
		t.Fatalf("the log of a minute with a failing thaw:\n%s", f.out.String())
	}

	// The thaw works, the owner's program does not: nothing is frozen any more.
	delete(f.fail, "Thaw")
	f.gateSum = "sum-2"
	f.pass(10 * time.Second)
	a = f.status()
	f.want(a, stateUndoing, codeGateOpen)
	if a.FrozenFor != 0 || a.Runners[0].State != runnerRunning {
		t.Fatalf("%+v", a)
	}
	f.gateSum = "sum-1"
	f.fire()
	if f.longest < 5*time.Minute { // that is what works looks at, and here the system refused
		t.Fatalf("frozen for %v", f.longest)
	}
	f.longest = 0
	f.runs("at last")

	// Once all have ended nothing is frozen. If a crash has kept a seal from
	// ending them, it counts on, also while systemd does not answer.
	f.id = strings.Repeat("b", 32)
	f.ask(doPause)
	f.pass(time.Minute)
	f.hook = func(_ int, call string) {
		if call == "Kill" {
			panic(crash{})
		}
	}
	f.crashes(func() { f.ask(doSeal) })
	f.hook = nil
	f.pass(time.Hour)
	if a := f.status(); a.State != stateSealed || a.Code != codeKill || a.FrozenFor != 3661 || does(a) != "11 frozen, 12 frozen" {
		t.Fatalf("%+v", a)
	}
	f.fail["Units"] = errors.New("x")
	if a := f.status(); a.State != stateSealed || a.Code != codeSystem || a.FrozenFor != 3661 {
		t.Fatalf("%+v", a)
	}
	clear(f.fail)
	f.want(f.ask(doSeal), stateSealed, codeKill) // a further one ends nothing
	f.frozen("the seal is not finished by another")
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
	f.runs("undone")

	// It is not known without a clock.
	f.id = strings.Repeat("c", 32)
	f.ask(doPause)
	f.fail["Uptime"] = errors.New("x")
	f.want(f.status(), statePaused, codeSystem)
}

// Before anything can be stopped it is on disk that it will be, so that no
// crash leaves a freeze of which nobody knows the age.
func TestTheAgeIsKnownAfterACrash(t *testing.T) {
	f := newFake(t)
	f.hook = func(_ int, call string) {
		if call == "Freeze" {
			panic(crash{})
		}
	}
	f.crashes(func() { f.ask(doPause) })
	f.hook = nil
	f.pass(time.Minute)
	if a := f.status(); a.State != stateUndoing || a.FrozenFor != 61 {
		t.Fatalf("%+v", a)
	}
}

// A sealed pause ends only with an outcome, and "off" only after a restart.
func TestSealedNeedsASettledOutcome(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.want(f.ask(doThaw), stateSealed, codeSealed)
	f.want(f.ask(doThaw, outcome(outcomeOff)), stateSealed, codeNotOff)
	f.want(f.ask(doRelease, outcome(outcomeOff), func(r *request) { r.AzureID = "" }), stateSealed, codeNotOff)
	f.off("still sealed")
	// While the hold can't be removed it stays sealed, for a timer too.
	f.fail["Unhold"] = errors.New("read-only")
	f.want(f.ask(doRelease), stateSealed, codeStart)
	f.fire()
	f.off("the hold is there")
	delete(f.fail, "Unhold")
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
	f.runs("settled")
}

// looks are the calls that change nothing.
var looks = []string{"Lock", "Load", "Held", "Uptime", "Owner", "Units", "Show", "Procs", "Frozen"}

func TestStatusChangesNothing(t *testing.T) {
	f := newFake(t)
	look := func() {
		t.Helper()
		before, n := fmt.Sprint(f.procs, f.ice, f.units, string(f.state), f.hold, f.timers, f.closed), len(f.steps)
		f.status()
		if after := fmt.Sprint(f.procs, f.ice, f.units, string(f.state), f.hold, f.timers, f.closed); after != before {
			t.Fatalf("before %s\nafter %s", before, after)
		}
		for _, call := range f.steps[n:] {
			if !slices.Contains(looks, call) {
				t.Fatalf("a status calls %s", call)
			}
		}
	}
	look()
	f.ask(doPause)
	look()
	f.ask(doSeal)
	look()
	f.reboot()
	look()
}

// A status tells what the runners do, not what was meant.
func TestStatusSeesWhatChanged(t *testing.T) {
	type want struct{ does, code string }
	check := func(state string, cases map[string]want) {
		for name, tc := range cases {
			f := newFake(t)
			f.ask(doPause)
			first := runnerFrozen
			if state == stateSealed {
				f.ask(doSeal)
				first = runnerHeld
			}
			events[name](f)
			a := f.status()
			if a.State != state || a.Code != tc.code || a.Runners[0].State != first || a.Runners[1].State != tc.does {
				t.Errorf("%s, %s: %+v", state, name, a)
			}
		}
	}
	events["systemd thaws it, the listener is still stopped"] = func(f *fake) { delete(f.ice, "/system.slice/"+serviceB) }
	events["another listener with the same pid"] = func(f *fake) {
		l := f.listener(serviceB)
		l.Start++
		f.procs[l.PID] = l
	}
	events["the listener goes on in the frozen service"] = func(f *fake) {
		l := f.listener(serviceB)
		l.Stopped = false
		f.procs[l.PID] = l
	}
	events["the service has ended, its processes have not"] = func(f *fake) {
		u := f.units[serviceB]
		u.Active = "failed"
		f.units[serviceB] = u
	}
	events["the condition would not see the hold"] = func(f *fake) { f.fail["Held"] = errors.New("a link that leads nowhere") }
	events["somebody runs it all the same"] = func(f *fake) { f.run(serviceB) }
	defer func() {
		for _, name := range []string{"systemd thaws it, the listener is still stopped", "another listener with the same pid",
			"the listener goes on in the frozen service", "the service has ended, its processes have not",
			"the condition would not see the hold", "somebody runs it all the same"} {
			delete(events, name)
		}
	}()
	check(statePaused, map[string]want{
		"its pid is reused":                               {runnerOther, codeRunnerChanged},
		"the service stops":                               {runnerOther, codeRunnerChanged},
		"the service restarts":                            {runnerRunning, codeRunnerChanged},
		"somebody thaws it":                               {runnerRunning, codeRunnerChanged},
		"another runner starts":                           {runnerFrozen, codeRunnerUnknown},
		"the account logs in":                             {runnerFrozen, codeAccountActive},
		"a unit of the account starts":                    {runnerFrozen, codeAccountActive},
		"the start condition goes":                        {runnerFrozen, codeCondition},
		"another unit would stop it":                      {runnerFrozen, codeOtherStop},
		"systemd thaws it, the listener is still stopped": {runnerOther, codeRunnerChanged},
		"another listener with the same pid":              {runnerOther, codeRunnerChanged},
		"the listener goes on in the frozen service":      {runnerOther, codeRunnerChanged},
		"the service has ended, its processes have not":   {runnerOther, codeRunnerChanged},
	})
	check(stateSealed, map[string]want{
		"the service restarts":                          {runnerHeld, ""}, // the condition keeps it back
		"somebody runs it all the same":                 {runnerRunning, codeKill},
		"another runner starts":                         {runnerHeld, codeRunnerUnknown},
		"the account logs in":                           {runnerHeld, codeAccountActive},
		"a unit of the account starts":                  {runnerHeld, codeAccountActive},
		"the start condition goes":                      {runnerHeld, codeCondition},
		"the condition would not see the hold":          {runnerHeld, codeState},
		"the service has ended, its processes have not": {runnerOther, codeKill}, // here only marked as failed
	})

	// The hold counts as it is at the look, not as it was when the call began.
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.hook = func(_ int, call string) { f.hold = f.hold && call != "Units" }
	f.want(f.status(), stateSealed, "")
	f.want(f.status(), statePaused, codeRunnerChanged)

	// After a crash there may be more to undo than the timer has done yet.
	f = newFake(t)
	f.hook = func(_ int, call string) {
		if call == "Freeze" {
			panic(crash{})
		}
	}
	f.crashes(func() { f.ask(doPause) })
	f.hook = nil
	f.want(f.status(), stateUndoing, codeUndoing)
}

func TestOwnersFileChangesDuringAPause(t *testing.T) {
	changes := map[string]func(*fake){
		"removed": func(f *fake) { f.fileErr = errors.New("missing") },
		"changed": func(f *fake) {
			f.file.Runners = f.file.Runners[:1]
			f.file.Host = "machine-2"
			f.file.Scaler.Key = f.operator.Public().(ed25519.PublicKey)
			f.file.Gate = "/usr/local/sbin/another"
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			// It allows no seal, and ends nothing.
			f := newFake(t)
			f.ask(doPause)
			change(f)
			f.want(f.status(), statePaused, "")
			f.want(f.ask(doSeal), statePaused, codeOwner)
			f.frozen("not sealed")
			f.want(f.ask(doThaw), stateIdle, "")
			f.runs("thawed")

			f = newFake(t)
			f.ask(doPause)
			change(f)
			f.fire()
			f.runs("expired")

			for do, by := range map[string]func(*request){doThaw: outcome(outcomeFailed), doRelease: func(*request) {}} {
				for _, restart := range []bool{false, true} {
					f = newFake(t)
					f.ask(doPause)
					f.ask(doSeal)
					change(f)
					f.fire()
					f.want(f.status(), stateSealed, "")
					f.want(f.ask(doThaw), stateSealed, codeSealed)
					f.off("still sealed")
					if restart {
						f.reboot()
						f.want(f.status(), statePaused, codeBoot)
					}
					f.want(f.ask(do, by), stateIdle, "")
					f.runs(do)
				}
			}
		})
	}
}

func TestGateDecides(t *testing.T) {
	refusals := map[string]func(verb, id string) (string, error){
		"it refuses":        func(_, id string) (string, error) { return "busy " + id, nil },
		"it names another":  func(_, id string) (string, error) { return "clear " + strings.Repeat("f", 32), nil },
		"it says more":      func(_, id string) (string, error) { return "clear " + id + "\nbut", nil },
		"it says it twice":  func(_, id string) (string, error) { return "clear " + id + "\n\n", nil },
		"it fails":          func(_, id string) (string, error) { return "clear " + id, errors.New("exit status 1") },
		"it takes too long": func(_, id string) (string, error) { return "", errors.New("too long") },
	}
	for name, no := range refusals {
		t.Run(name, func(t *testing.T) {
			at := func(verb string) func(string, string) (string, error) {
				return func(v, id string) (string, error) {
					if v == verb {
						f, err := no(v, id)
						return f, err
					}
					return "", nil
				}
			}
			f := newFake(t)
			f.answers = at("close")
			f.want(f.ask(doPause), stateIdle, codeGate)
			if slices.Contains(f.steps, "Stop") || !slices.Contains(f.steps, "Gate open") {
				t.Fatal("a runner was stopped, or local work was not allowed again")
			}
			f.runs("refused at the pause")

			f = newFake(t)
			f.ask(doPause)
			f.answers = at("check")
			f.want(f.ask(doSeal), stateIdle, codeGate)
			if slices.Contains(f.steps, "Hold") || slices.Contains(f.steps, "Kill") {
				t.Fatal("a runner was ended all the same")
			}
			f.runs("refused at the seal")
		})
	}
	// Another program in its place is not asked.
	f := newFake(t)
	f.ask(doPause)
	f.gateSum = "sum-2"
	f.want(f.ask(doSeal), stateUndoing, codeGateOpen)
}

// The runners are thawed even if the owner's program is gone. That is said,
// and tried again until it opens or an operator ends it.
func TestGateGoneAtTheEnd(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.gateSum = "sum-2"
	a := f.ask(doThaw, outcome(outcomeFailed))
	f.want(a, stateUndoing, codeGateOpen)
	if len(f.ice) > 0 || f.hold || a.Runners[0].State != runnerRunning || a.Runners[1].State != runnerRunning {
		t.Fatalf("%+v, frozen %v, hold %v", a, f.ice, f.hold)
	}
	f.want(f.status(), stateUndoing, codeGateOpen)
	f.gateSum = "sum-1"
	f.fire()
	f.runs("opened later")

	f = newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.gateSum = "sum-2"
	f.want(f.ask(doRelease), stateIdle, codeGateOpen)
	delete(f.closed, f.id) // by hand
	f.runs("released by hand")

	// That is all an operator can pass over.
	f = newFake(t)
	f.ask(doPause)
	f.fail["Thaw"] = errors.New("busy")
	f.want(f.ask(doRelease), stateUndoing, codeThaw)
	f = newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.fail["Start"] = errors.New("exit status 1")
	f.want(f.ask(doRelease), stateUndoing, codeStart)
}

func TestReleaseByAnOperator(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.fail["Audit"] = errors.New("not as written")
	f.want(f.ask(doRelease), stateSealed, codeAudit)
	f.off("not written down, not released")
	delete(f.fail, "Audit")
	f.hook = func(_ int, call string) {
		if len(f.audit) == 0 && slices.Contains([]string{"Off", "StopTimer", "SetTimer", "Unhold", "Start"}, call) {
			t.Fatalf("%s before it was written down", call)
		}
	}
	f.want(f.ask(doRelease), stateIdle, "")
	f.runs("released")
	var line map[string]string
	if len(f.audit) != 1 || json.Unmarshal([]byte(f.audit[0]), &line) != nil {
		t.Fatalf("audit %q", f.audit)
	}
	for k, v := range map[string]string{"operator": "alice", "id": f.id, "outcome": outcomeFailed,
		"reason": "the server is gone", "boot": f.boot, "was": stateSealed} {
		if line[k] != v {
			t.Errorf("audit %s = %q", k, line[k])
		}
	}
}

func TestRequestsAreRefused(t *testing.T) {
	f := newFake(t)
	stranger := newFake(t).scaler
	edit := func(c func(*request)) func() []byte { return func() []byte { return f.request(doPause, c) } }
	in := func(d time.Duration) func() []byte {
		return edit(func(r *request) { r.Expires = f.now.Add(d).Unix() })
	}
	payload := func(s string) func() []byte { return func() []byte { return signed(f.scaler, "fleet", []byte(s)) } }
	good := func() string {
		r, _ := json.Marshal(request{Do: doPause, Host: "machine-1", Boot: f.boot, ID: f.id, Expires: f.now.Add(time.Minute).Unix(), Generation: 9, Seq: 9})
		return string(r)
	}()
	for _, tc := range []struct {
		name, code string
		input      func() []byte
	}{
		{"nothing", codeRequest, func() []byte { return nil }},
		{"no JSON", codeRequest, func() []byte { return []byte("pause") }},
		{"a signed one of another version", codeRequest, func() []byte {
			return []byte(strings.Replace(string(f.request(doPause)), `"v":1`, `"v":2`, 1))
		}},
		{"an action that isn't known", codeRequest, func() []byte { return f.request("reboot") }},
		{"an operator who asks for a pause in the form of a release", codeRequest, func() []byte {
			return f.request(doRelease, func(r *request) { r.Do = doPause })
		}},
		{"an unsigned pause", codeRequest, func() []byte { return []byte(`{"v":1,"do":"pause"}`) }},
		{"a status with more", codeRequest, func() []byte { return []byte(`{"v":1,"do":"status","key":"fleet"}`) }},
		{"another version", codeRequest, func() []byte { return []byte(`{"v":2,"do":"status"}`) }},
		{"an unknown field", codeRequest, func() []byte { return []byte(`{"v":1,"do":"status","x":1}`) }},
		{"two objects", codeRequest, func() []byte { return []byte(`{"v":1,"do":"status"}{}`) }},
		{"too long", codeRequest, func() []byte { return []byte(`{"v":1,"do":"status"}` + strings.Repeat(" ", maxInput)) }},
		{"the wrong key", codeSignature, func() []byte { return signed(stranger, "fleet", []byte(good)) }},
		{"an unknown name", codeSignature, func() []byte { return signed(f.scaler, "other", []byte(good)) }},
		{"the operator's key under the scaler's name", codeSignature, func() []byte { return signed(f.operator, "fleet", []byte(good)) }},
		{"a changed payload", codeSignature, func() []byte {
			var env envelope
			_ = json.Unmarshal(signed(f.scaler, "fleet", []byte(good)), &env)
			env.Payload = base64.StdEncoding.EncodeToString([]byte(strings.Replace(good, "machine-1", "machine-2", 1)))
			out, _ := json.Marshal(env)
			return out
		}},
		{"a signature for something else", codeSignature, func() []byte {
			out, _ := json.Marshal(envelope{V: 1, Key: "fleet", Payload: base64.StdEncoding.EncodeToString([]byte(good)),
				Sig: base64.StdEncoding.EncodeToString(ed25519.Sign(f.scaler, []byte(good)))})
			return out
		}},
		{"bad base64", codeRequest, func() []byte { return []byte(`{"v":1,"key":"fleet","payload":"%","sig":"AA=="}`) }},
		{"a field twice", codeRequest, payload(strings.Replace(good, `"do"`, `"do":"seal","do"`, 1))},
		{"a field in capitals", codeRequest, payload(strings.Replace(good, `"do"`, `"Do"`, 1))},
		{"a field that isn't known", codeRequest, payload(strings.Replace(good, `"do"`, `"force":true,"do"`, 1))},
		{"an operator who asks for a pause", codeRequest, func() []byte { return signed(f.operator, "alice", []byte(good)) }},
		{"the scaler as an operator", codeRequest, edit(func(r *request) {
			r.Do, r.Operator, r.Outcome, r.Reason = doRelease, "alice", outcomeFailed, "x"
		})},
		{"an operator under another name", codeRequest, func() []byte { return f.request(doRelease, func(r *request) { r.Operator = "bob" }) }},
		{"a release without a reason", codeRequest, func() []byte { return f.request(doRelease, func(r *request) { r.Reason = "" }) }},
		{"a release without an outcome", codeRequest, func() []byte { return f.request(doRelease, func(r *request) { r.Outcome = "" }) }},
		{"a reason on two lines", codeRequest, func() []byte { return f.request(doRelease, func(r *request) { r.Reason = "a\nb" }) }},
		{"an outcome that isn't known", codeRequest, func() []byte { return f.request(doThaw, outcome("maybe")) }},
		{"an outcome without Azure's id", codeRequest, func() []byte { return f.request(doThaw, func(r *request) { r.Outcome = outcomeFailed }) }},
		{"an id of what was never sent", codeRequest, func() []byte {
			return f.request(doThaw, func(r *request) { r.Outcome, r.AzureID = outcomeNeverSent, "0a" })
		}},
		{"a pause with an outcome", codeRequest, edit(outcome(outcomeFailed))},
		{"no number", codeRequest, edit(func(r *request) { r.Seq = 0 })},
		{"an id that is none", codeRequest, edit(func(r *request) { r.ID = "../x" })},
		{"another machine", codeHost, edit(func(r *request) { r.Host = "machine-2" })},
		{"another boot", codeBoot, edit(func(r *request) { r.Boot = "b00000000009" })},
		{"expired", codeExpired, in(0)},
		{"valid for too long", codeExpired, in(maxValid + time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.steps = nil
			a := f.engine().serve(tc.input())
			if a.Code != tc.code || a.State == statePaused {
				t.Fatalf("answer %+v, want %s", a, tc.code)
			}
			if slices.Contains(f.steps, "Save") || slices.Contains(f.steps, "SetTimer") {
				t.Fatalf("a refused request had an effect: %v", f.steps)
			}
		})
	}
	f.want(f.engine().serve(in(maxValid)()), statePaused, "")
}

// Every request of the scaler counts once. Only the very same one is answered
// again, as its answer may have been lost, and does nothing more.
func TestRequestsCountOnce(t *testing.T) {
	f := newFake(t)
	pause := f.request(doPause)
	f.want(f.engine().serve(pause), statePaused, "")
	n := len(f.steps)
	f.want(f.engine().serve(pause), statePaused, "")
	if slices.Contains(f.steps[n:], "Save") || slices.Contains(f.steps[n:], "Stop") {
		t.Fatal("the same request did something twice")
	}
	f.seq-- // the same number in another request
	f.want(f.ask(doSeal), statePaused, codeOld)

	seal, thaw := f.request(doSeal), f.request(doThaw)
	f.want(f.engine().serve(thaw), stateIdle, "")
	f.want(f.engine().serve(thaw), stateIdle, "")
	f.want(f.engine().serve(seal), stateIdle, codeOld)  // came late
	f.want(f.engine().serve(pause), stateIdle, codeOld) // came again
	f.want(f.ask(doPause), stateIdle, codeOver)         // a new one for an id that is over
	f.runs("after late requests")

	// One that was refused has counted too: it doesn't come true later.
	f.id = strings.Repeat("f", 32)
	f.spawn(serviceB, "Runner.Worker")
	pause = f.request(doPause)
	f.want(f.engine().serve(pause), stateIdle, codeRunnerBusy)
	for pid, p := range f.procs {
		if strings.HasSuffix(p.Exe, "/Runner.Worker") {
			delete(f.procs, pid)
		}
	}
	f.want(f.engine().serve(pause), stateIdle, codeRepeated)
	// And without a note that it has counted, nothing is done.
	f.fail["Save"] = errors.New("disk full")
	f.want(f.ask(doPause), stateIdle, codeState)
	delete(f.fail, "Save")
	f.runs("refused requests")

	// A pause that ended meanwhile is not reported as on.
	f.id = strings.Repeat("b", 32)
	pause = f.request(doPause)
	f.want(f.engine().serve(pause), statePaused, "")
	f.expire(f.id)
	f.want(f.engine().serve(pause), stateIdle, codeRepeated)

	// Nor does the same seal end anything twice, or say so when it was undone.
	f.id = strings.Repeat("8", 32)
	f.ask(doPause)
	seal = f.request(doSeal)
	f.want(f.engine().serve(seal), stateSealed, "")
	n = len(f.steps)
	f.want(f.engine().serve(seal), stateSealed, "")
	if slices.Contains(f.steps[n:], "Save") || slices.Contains(f.steps[n:], "Kill") {
		t.Fatal("the same seal did something twice")
	}
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
	f.want(f.engine().serve(seal), stateIdle, codeOld)
	f.runs("sealed once")

	// A thaw that overtakes its pause makes that worth nothing.
	f.id = strings.Repeat("c", 32)
	pause = f.request(doPause)
	f.want(f.ask(doThaw), stateIdle, "")
	f.want(f.engine().serve(pause), stateIdle, codeOld)
	f.want(f.ask(doPause), stateIdle, codeOver)

	// A higher generation counts from the start, a lower one never again.
	f.id = strings.Repeat("d", 32)
	gen := func(g, s int64) func(*request) { return func(r *request) { r.Generation, r.Seq = g, s } }
	f.want(f.ask(doPause, gen(2, 1)), statePaused, "")
	f.want(f.ask(doThaw, gen(1, 1000)), statePaused, codeOld)
	f.want(f.ask(doThaw, gen(2, 2)), stateIdle, "")

	// So does a new key of the scaler.
	f.scaler = newFake(t).scaler
	f.file.Scaler.Key = f.scaler.Public().(ed25519.PublicKey)
	f.id = strings.Repeat("e", 32)
	f.want(f.ask(doPause, gen(1, 1)), statePaused, "")
}

func TestOnePauseAtATime(t *testing.T) {
	f := newFake(t)
	first := f.id
	f.ask(doPause)
	f.id = strings.Repeat("b", 32)
	for _, do := range []string{doPause, doSeal, doThaw} {
		a := f.ask(do)
		f.want(a, statePaused, codeOpen)
		if a.ID != first {
			t.Fatalf("answer %+v", a)
		}
	}
	f.frozen("the first pause")
}
