package pause

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPauseSealAndSettle(t *testing.T) {
	f := newFake(t)
	a := f.ask(doPause)
	f.want(a, statePaused, "")
	f.frozen("paused")
	if a.V != 1 || a.ID != f.id || a.Boot != f.boot || a.PauseBoot != f.boot || a.ThawIn != 240 || a.FrozenFor != 1 || !a.At.Equal(f.now) ||
		!reflect.DeepEqual(a.Runners, []runnerAnswer{{11, runnerFrozen, acceptedNo}, {12, runnerFrozen, acceptedNo}}) {
		t.Fatalf("answer %+v", a)
	}
	if !f.closed[f.id] || len(f.timers) != 1 || f.hold {
		t.Fatalf("gate closed %v, timers %v, hold %v", f.closed, f.timers, f.hold)
	}
	f.want(f.ask(doSeal), stateSealed, "")
	f.frozen("sealed")
	if len(f.timers) != 0 || !f.hold {
		t.Fatalf("sealed with timers %v and hold %v", f.timers, f.hold)
	}
	f.want(f.ask(doSeal), stateSealed, "") // a further one says it again
	f.want(f.status(), stateSealed, "")
	a = f.ask(doThaw, outcome(outcomeFailed))
	f.want(a, stateIdle, "")
	if a.ID != f.id || a.Runners != nil || a.FrozenFor != 0 {
		t.Fatalf("answer %+v", a)
	}
	f.runs("settled")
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
	"a job is accepted":   func(f *fake) { f.accept(serviceB) },
	"a job begins":        func(f *fake) { f.spawn(serviceB, "Runner.Worker") },
	"an update begins":    func(f *fake) { f.spawn(serviceB, "_update.sh") },
	"the listener ends":   func(f *fake) { delete(f.procs, f.listener(serviceB).PID) },
	"its pid is reused":   func(f *fake) { reuse(f, serviceB) },
	"the service stops":   func(f *fake) { f.end(serviceB) },
	"the service is gone": func(f *fake) { f.end(serviceB); delete(f.units, serviceB) },
	"the service restarts": func(f *fake) {
		f.end(serviceB)
		if f.hold {
			f.units[serviceB] = unit{Active: "inactive", User: "runner", Kept: true}
		} else {
			f.run(serviceB)
		}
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
	"the owner's file breaks":  func(f *fake) { f.fileErr = errors.New("broken") },
	"the start condition goes": func(f *fake) { f.noCond[serviceB] = true },
	"the log goes":             func(f *fake) { delete(f.logs, f.listener(serviceB).PID) },
}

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

// holds fails the test unless both runners are frozen and idle, or the next
// status says that they are not: what happens after the last look of a call
// can't be in its answer. A job is never frozen, not even for that long.
func (f *fake) holds(when string) {
	f.t.Helper()
	for _, p := range f.procs {
		if strings.HasSuffix(p.Exe, "/Runner.Worker") && f.ice[p.Cgroup] {
			f.t.Fatalf("%s: a job is frozen", when)
		}
	}
	if f.status().Code == "" {
		f.frozen(when)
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

// The same during a seal. A seal that is answered holds for good; one that is
// refused leaves nothing that the timer doesn't end.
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
				f.fire()
				f.fileErr = nil
				f.works(when)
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
					f.fire()
					f.fileErr = nil
					f.works(when)
				})
			}
		})
	}
}

// The command crashes at any step of any call, so also between any two writes.
// Up to the seal the timer alone ends what is left, within 5 minutes of the
// first stop. Once it is sealed, a settled thaw does.
func TestCrashAtEveryStep(t *testing.T) {
	die := func(*fake) { panic(crash{}) }
	settle := func(f *fake, when string) {
		f.hook = nil
		f.fire()
		if a := f.status(); a.State == stateSealed {
			f.want(a, stateSealed, "")
			f.frozen(when)
			if !f.hold {
				t.Fatalf("%s: sealed without a hold", when)
			}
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
			f.crashes(func() { f.engine().expire(f.id) })
			settle(f, when)
		})
	})
}

// The machine restarts at any step of a seal, of what follows it, or of a
// settled thaw after a restart. Once a pause is sealed, no runner starts
// before it is settled, and then all of them do.
func TestRestartAtEveryStep(t *testing.T) {
	restart := func(f *fake) { f.reboot(); panic(crash{}) }
	settle := func(f *fake, when string) {
		f.hook = nil
		a := f.status()
		if a.State == stateSealed {
			f.want(a, stateSealed, "")
			if !reflect.DeepEqual(a.Runners, []runnerAnswer{{11, runnerHeld, ""}, {12, runnerHeld, ""}}) {
				t.Fatalf("%s: %+v", when, a)
			}
		}
		if a.State != stateIdle {
			f.ask(doThaw, outcome(outcomeOff))
		}
		f.fire()
		f.runs(when)
	}
	t.Run("seal", func(t *testing.T) {
		atEveryStep(t, restart, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			arm()
			if !f.crashes(func() { f.want(f.ask(doSeal), stateSealed, "") }) {
				f.reboot()
			}
			settle(f, when)
		})
	})
	t.Run("pause", func(t *testing.T) {
		atEveryStep(t, restart, func(f *fake, arm func(), when string) {
			arm()
			if !f.crashes(func() { f.ask(doPause) }) {
				f.reboot()
			}
			settle(f, when)
		})
	})
	t.Run("settled thaw after a restart", func(t *testing.T) {
		atEveryStep(t, restart, func(f *fake, arm func(), when string) {
			f.ask(doPause)
			f.ask(doSeal)
			f.reboot()
			arm()
			f.crashes(func() { f.ask(doThaw, outcome(outcomeOff)) })
			settle(f, when)
		})
	})
}

func TestReleaseAfterARestartStartsOnlyWhatWasKept(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.reboot()
	f.units[serviceB] = unit{Active: "inactive", User: "runner"} // off for a reason of its own
	f.want(f.status(), stateSealed, "")
	f.want(f.ask(doThaw), stateSealed, codeSealed)
	f.want(f.ask(doThaw, outcome(outcomeOff)), stateIdle, "")
	if !slices.Equal(f.started, []string{serviceA}) {
		t.Fatalf("started %v", f.started)
	}
	f.works("released")

	// While the hold can't be removed, nothing is started or called done.
	f = newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.reboot()
	f.fail["Unhold"] = errors.New("read-only")
	f.want(f.ask(doThaw, outcome(outcomeOff)), stateUndoing, codeState)
	if len(f.started) > 0 || !f.hold {
		t.Fatalf("started %v, hold %v", f.started, f.hold)
	}
	delete(f.fail, "Unhold")
	f.fire()
	f.runs("tried again")

	// One that doesn't start is said, and tried again.
	f = newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.reboot()
	f.fail["Start"] = errors.New("exit status 1")
	a := f.ask(doThaw, outcome(outcomeOff))
	f.want(a, stateUndoing, codeStart)
	if a.Runner != 11 || f.hold || len(f.closed) > 0 {
		t.Fatalf("%+v, hold %v, gate %v", a, f.hold, f.closed)
	}
	delete(f.fail, "Start")
	f.fire()
	f.runs("tried again")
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
		{"a job was accepted, its worker is not there yet", func(f *fake) { f.accept(serviceB) }, codeRunnerBusy},
		{"the log can't be read", events["the log goes"], codeAccepted},
		{"the log does not say", func(f *fake) { f.logs[f.listener(serviceB).PID] = "[" + logAt + " INFO Runner] x\n" }, codeAccepted},
		{"an update runs", func(f *fake) { f.spawn(serviceB, "_update.sh") }, codeRunnerNotIdle},
		{"a listed runner is off", func(f *fake) { f.end(serviceB) }, codeRunnerInactive},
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
		{"a login of the account", events["the account logs in"], codeAccountActive},
		{"a unit of the account by uid", events["a unit of the account starts"], codeAccountActive},
		{"a unit of the account by name", func(f *fake) { f.units["watch.service"] = unit{Active: "activating", User: "runner"} }, codeAccountActive},
		{"no start condition", events["the start condition goes"], codeCondition},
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
		{"no gate", func(f *fake) { f.fail["GateSum"] = errors.New("missing") }, codeGate},
		{"no timer", func(f *fake) { f.fail["SetTimer"] = errors.New("x") }, codeTimer},
		{"another call at work", func(f *fake) { f.locked = true }, codeBusy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			tc.do(f)
			before := fmt.Sprint(f.procs, f.ice)
			a := f.ask(doPause)
			if a.Code != tc.code || a.State == statePaused {
				t.Fatalf("answer %+v, want %s", a, tc.code)
			}
			for _, call := range []string{"Stop", "Freeze", "Gate close", "Hold"} {
				if slices.Contains(f.steps, call) {
					t.Fatalf("%s before the refusal", call)
				}
			}
			if fmt.Sprint(f.procs, f.ice) != before {
				t.Fatal("something was changed")
			}
		})
	}
	// Which runner it is about is said by its id.
	f := newFake(t)
	f.spawn(serviceB, "Runner.Worker")
	if a := f.ask(doPause); a.Runner != 12 {
		t.Fatalf("answer %+v", a)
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
		"a job that is over":                   func(f *fake) { f.logs[f.listener(serviceB).PID] += logTaken + logOver },
		"a unit of the account that has ended": func(f *fake) { f.units["old.service"] = unit{Active: "failed", User: "runner"} },
		"a process of it that has ended": func(f *fake) {
			f.add(proc{Parent: 50, UIDs: []int{runnerID}, Dead: true})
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
		{"a listener accepts a job right before its stop", codeRunnerBusy, at("Stop", func(f *fake) { f.accept(serviceA) })},
		{"a log goes after the stop", codeAccepted, at("Freeze", events["the log goes"])},
		{"the time can't be read", codeSystem, at("Gate close", func(f *fake) {
			f.fail["Uptime"] = errors.New("x")
			f.hook = func(_ int, call string) {
				if call == "Gate open" {
					delete(f.fail, "Uptime")
				}
			}
		})},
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
	if !slices.Contains(f.steps, "Thaw") {
		t.Fatal("systemd was not asked to thaw: a freeze could still come")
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
		{"the machine can't be read", func(f *fake) { f.fail["Frozen"] = errors.New("x") }},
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
			f.id = strings.Repeat("c", 32)
			f.want(f.ask(doPause), stateUndoing, codeOpen)
			f.fire()
			f.runs("tried again")
		})
	}
	// After a seal the first timer is gone, so there must be a new one.
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.fail["Thaw"] = errors.New("busy")
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateUndoing, codeThaw)
	if len(f.timers) != 1 {
		t.Fatal("nothing tries again")
	}
	delete(f.fail, "Thaw")
	f.fire()
	f.runs("tried again")
}

// A pause that is not as it was is ended by a seal, not sealed.
func TestSealRefusesWhatHasChanged(t *testing.T) {
	for name, code := range map[string]string{
		"somebody thaws it":        codeRunnerChanged,
		"the service restarts":     codeRunnerChanged,
		"another runner starts":    codeRunnerUnknown,
		"the account logs in":      codeAccountActive,
		"the start condition goes": codeCondition,
		"the log goes":             codeAccepted,
		"the log shows a job":      codeRunnerBusy,
	} {
		f := newFake(t)
		f.ask(doPause)
		if event := events[name]; event != nil {
			event(f)
		} else {
			f.logs[f.listener(serviceB).PID] += logTaken
		}
		f.want(f.ask(doSeal), stateIdle, code)
		if slices.Contains(f.steps, "Hold") {
			t.Fatalf("%s: a hold was written", name)
		}
		f.works(name)
	}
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
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	twin := f.listener(serviceA)
	f.reboot()
	twin.UIDs, twin.Exe, twin.Cgroup = []int{2000}, "/usr/bin/database", "/system.slice/db.service"
	f.procs[twin.PID] = twin
	n := len(f.steps)
	f.want(f.ask(doThaw, outcome(outcomeOff)), stateIdle, "")
	if !f.procs[twin.PID].Stopped || slices.Contains(f.steps[n:], "Pin") {
		t.Fatal("another process got a signal")
	}
}

func TestTimerAgainstSealAndThaw(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.timers[f.id] = f.up // one that was left over
	f.fire()
	f.want(f.status(), stateSealed, "")
	f.frozen("sealed")

	// It ends only its own pause.
	f = newFake(t)
	f.ask(doPause)
	other := strings.Repeat("d", 32)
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

	// It counts on after a seal, and is not known without a clock.
	f.id = strings.Repeat("b", 32)
	f.ask(doPause)
	f.ask(doSeal)
	f.pass(time.Hour)
	if a := f.status(); a.State != stateSealed || a.FrozenFor != 3601 {
		t.Fatalf("%+v", a)
	}
	f.fail["Uptime"] = errors.New("x")
	f.want(f.status(), stateSealed, codeSystem)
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
	f.frozen("still sealed")
	// While it can't be written down that it is settled, it is not.
	f.fail["Save"] = errors.New("disk full")
	f.want(f.ask(doRelease), stateSealed, codeState)
	f.frozen("not written down")
	if !f.hold {
		t.Fatal("the hold is gone")
	}
	delete(f.fail, "Save")
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
	f.runs("settled")
}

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
			if !slices.Contains([]string{"Lock", "Load", "Held", "Uptime", "Units", "Procs", "Frozen", "Condition", "Log"}, call) {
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
	for name, tc := range map[string]struct{ does, code string }{
		"its pid is reused":            {runnerOther, codeRunnerChanged},
		"the service stops":            {runnerHeld, codeRunnerChanged},
		"the service restarts":         {runnerHeld, codeRunnerChanged},
		"somebody thaws it":            {runnerRunning, codeRunnerChanged},
		"another runner starts":        {runnerFrozen, codeRunnerUnknown},
		"the account logs in":          {runnerFrozen, codeAccountActive},
		"a unit of the account starts": {runnerFrozen, codeAccountActive},
		"the start condition goes":     {runnerFrozen, codeCondition},
		"the log goes":                 {runnerFrozen, codeAccepted},
	} {
		f := newFake(t)
		f.ask(doPause)
		f.ask(doSeal)
		events[name](f)
		a := f.status()
		if a.State != stateSealed || a.Code != tc.code || a.Runners[0].State != runnerFrozen || a.Runners[1].State != tc.does {
			t.Errorf("%s: %+v", name, a)
		}
	}
	sealed := func(change func(*fake)) answer {
		f := newFake(t)
		f.ask(doPause)
		f.ask(doSeal)
		change(f)
		return f.status()
	}
	for name, tc := range map[string]struct {
		change     func(*fake)
		does, code string
	}{
		"its log shows a job":                             {func(f *fake) { f.logs[f.listener(serviceB).PID] += logTaken }, runnerFrozen, codeRunnerBusy},
		"systemd thaws it, the listener is still stopped": {func(f *fake) { delete(f.ice, "/system.slice/"+serviceB) }, runnerOther, codeRunnerChanged},
		"another listener with the same pid": {func(f *fake) {
			l := f.listener(serviceB)
			l.Start++
			f.procs[l.PID] = l
		}, runnerOther, codeRunnerChanged},
		"the listener goes on in the frozen service": {func(f *fake) {
			l := f.listener(serviceB)
			l.Stopped = false
			f.procs[l.PID] = l
		}, runnerOther, codeRunnerChanged},
		"the service has ended, its processes have not": {func(f *fake) {
			u := f.units[serviceB]
			u.Active = "failed"
			f.units[serviceB] = u
		}, runnerOther, codeRunnerChanged},
		"the hold is gone": {func(f *fake) { f.hold = false }, runnerFrozen, codeState},
		"the hold is gone after a restart": {func(f *fake) {
			f.reboot()
			f.hold = false
		}, runnerOther, codeState},
	} {
		if a := sealed(tc.change); a.State != stateSealed || a.Code != tc.code || a.Runners[1].State != tc.does {
			t.Errorf("%s: %+v", name, a)
		}
	}
	// What the log shows is said of each runner, as long as its listener is there.
	for want, change := range map[string]func(*fake){
		acceptedNo:      func(*fake) {},
		acceptedYes:     func(f *fake) { f.logs[f.listener(serviceB).PID] += logTaken },
		acceptedUnknown: events["the log goes"],
		"": func(f *fake) { // another listener has its pid
			l := f.listener(serviceB)
			l.Start++
			f.procs[l.PID] = l
		},
	} {
		if a := sealed(change); a.Runners[0].Accepted != acceptedNo || a.Runners[1].Accepted != want {
			t.Errorf("want %q: %+v", want, a)
		}
	}
	// After a crash there may be more to undo than the timer has done yet.
	f := newFake(t)
	f.hook = func(_ int, call string) {
		if call == "Freeze" {
			panic(crash{})
		}
	}
	f.crashes(func() { f.ask(doPause) })
	f.hook = nil
	f.want(f.status(), stateUndoing, codeUndoing)

	// After a restart, a runner that was started all the same.
	f = newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.reboot()
	f.run(serviceB)
	if a := f.status(); a.Code != codeRunnerChanged || a.Runner != 12 || a.Runners[1].State != runnerRunning {
		t.Fatalf("%+v", a)
	}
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
				f = newFake(t)
				f.ask(doPause)
				f.ask(doSeal)
				change(f)
				f.fire()
				f.want(f.status(), stateSealed, "")
				f.want(f.ask(doThaw), stateSealed, codeSealed)
				f.reboot()
				f.want(f.status(), stateSealed, "")
				if !f.hold {
					t.Fatal("the hold is gone")
				}
				f.want(f.ask(do, by), stateIdle, "")
				f.runs(do)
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
	f.ask(doSeal)
	f.fail["Thaw"] = errors.New("busy")
	f.want(f.ask(doRelease), stateUndoing, codeThaw)
}

func TestReleaseByAnOperator(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.ask(doSeal)
	f.fail["Audit"] = errors.New("not as written")
	f.want(f.ask(doRelease), stateSealed, codeAudit)
	f.frozen("not written down, not released")
	delete(f.fail, "Audit")
	f.hook = func(_ int, call string) {
		if len(f.audit) == 0 && (call == "Unhold" || call == "Thaw") {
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
	f.engine().expire(f.id)
	f.want(f.engine().serve(pause), stateIdle, codeRepeated)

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

func TestLostStateIsNotGuessed(t *testing.T) {
	for name, lose := range map[string]func(*fake){
		"no state, but a hold": func(f *fake) { f.state, f.hold = nil, true },
		"a broken state":       func(f *fake) { f.state = []byte(`{"v":1`) },
		"another version":      func(f *fake) { f.state = []byte(`{"v":2,"mark":{}}`) },
		"it can't be read":     func(f *fake) { f.fail["Load"] = errors.New("x") },
		"no boot id":           func(f *fake) { f.boot = "" },
	} {
		f := newFake(t)
		lose(f)
		before := fmt.Sprint(f.state, f.hold)
		for _, a := range []answer{f.status(), f.ask(doPause, func(r *request) { r.Boot = "b00000000001" }), f.ask(doThaw, func(r *request) { r.Boot = "b00000000001" })} {
			if a.State != "" || a.Code != codeState && a.Code != codeSystem {
				t.Errorf("%s: %+v", name, a)
			}
		}
		if fmt.Sprint(f.state, f.hold) != before {
			t.Errorf("%s: something was changed", name)
		}
	}
}
