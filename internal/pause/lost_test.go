package pause

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// faults are the ways in which the state can be lost.
var faults = map[string]func(*fake){
	"missing":      func(f *fake) { f.state = nil },
	"empty":        func(f *fake) { f.state = []byte{} },
	"half written": func(f *fake) { f.state = f.state[:len(f.state)/2] },
	"wrong rights": func(f *fake) { f.rights = errors.New("the state is not root's alone") },
	"not of this version": func(f *fake) {
		f.state = bytes.Replace(f.state, []byte(`"v":1`), []byte(`"v":2`), 1)
	},
	"a field too many": func(f *fake) {
		f.state = bytes.Replace(f.state, []byte(`{"v":1`), []byte(`{"v":1,"more":1`), 1)
	},
	// Only the hold says that a pause is sealed, so this is no state of ours.
	"it says sealed": func(f *fake) {
		f.state = []byte(`{"v":1,"mark":{},"open":{"id":"` + f.id + `","state":"sealed"}}`)
	},
}

// isLost tells whether the state has not been written again since the fault.
func (f *fake) isLost() bool {
	var st state
	return f.rights != nil || strict(f.state, &st) != nil || st.V != 1 || st.Open != nil && st.Open.State == stateSealed
}

// looked checks what a lost state has to end in once 10 minutes have passed,
// and that a person can put it in order.
//
// With a hold: no runner is awake, and that is said. Without one: the timer has
// ended the pause in time. Either way the state is as the fault left it and all
// requests are refused but a release, after which everything works again.
func (f *fake) looked(when string) {
	f.t.Helper()
	was := string(f.state)
	f.pass(10 * time.Minute)
	code, state := codeState, ""
	if f.hold {
		code, state = codeThaw, stateSealed
		f.asleep(when)
	} else {
		if f.longest >= 5*time.Minute || len(f.ice) > 0 || len(f.closed) > 0 || len(f.timers) > 0 {
			f.t.Fatalf("%s: still for %v, frozen %v, gate closed %v, timers %v", when, f.longest, f.ice, f.closed, f.timers)
		}
		for _, p := range f.procs {
			if p.Stopped {
				f.t.Fatalf("%s: still stopped: %+v", when, p)
			}
		}
	}
	id := f.id
	f.want(f.status(), state, code)
	f.want(f.ask(doSeal), state, code)
	f.want(f.ask(doThaw), state, code)
	f.want(f.ask(doThaw, outcome(outcomeFailed)), state, code)
	f.id = strings.Repeat("9", 32)
	f.want(f.ask(doPause), state, code)
	if string(f.state) != was {
		f.t.Fatalf("%s: the lost state was written over: %s", when, f.state)
	}
	f.id = id
	f.want(f.ask(doRelease), stateIdle, "")
	f.fire()
	f.runs(when + ", released")
	f.id = strings.Repeat("9", 32)
	f.pass(maxValid)
	f.want(f.ask(doPause), statePaused, "")
	f.fire()
	f.runs(when + ", paused again")
}

// The command crashes at any step of any call, and then the state is lost too.
// The timer ends the pause without it, unless the hold says that it is sealed.
func TestCrashAndThenNoState(t *testing.T) {
	calls := map[string]func(f *fake, arm func()){
		"pause": func(f *fake, arm func()) {
			arm()
			f.ask(doPause)
		},
		"seal": func(f *fake, arm func()) {
			f.ask(doPause)
			arm()
			f.ask(doSeal)
		},
		"thaw": func(f *fake, arm func()) {
			f.ask(doPause)
			arm()
			f.ask(doThaw)
		},
		"settled thaw": func(f *fake, arm func()) {
			f.ask(doPause)
			f.ask(doSeal)
			arm()
			f.ask(doThaw, outcome(outcomeFailed))
		},
		// The timer that is left is from before the seal, and knows nothing of it.
		"thaw after half a seal": func(f *fake, arm func()) {
			f.ask(doPause)
			at("StopTimer", func(*fake) { panic(crash{}) })(f)
			f.crashes(func() { f.ask(doSeal) })
			arm()
			f.ask(doThaw, outcome(outcomeNeverSent))
		},
		"timer": func(f *fake, arm func()) {
			f.ask(doPause)
			arm()
			f.expire(f.id)
		},
	}
	for fault, lose := range faults {
		for name, call := range calls {
			t.Run(fault+", "+name, func(t *testing.T) {
				atEveryStep(t, func(*fake) { panic(crash{}) }, func(f *fake, arm func(), when string) {
					f.crashes(func() { call(f, arm) })
					f.hook = nil
					lose(f)
					f.looked(when)
				})
			})
		}
	}
}

// A state can be in order as a file and still name no whole pause.
func TestAStateThatIsNotWhole(t *testing.T) {
	for name, change := range map[string]func(p *pause){
		"a runner without a record": func(p *pause) { p.Runners = p.Runners[:1] },
		"a pause without an id":     func(p *pause) { p.ID = "" },
		"a state that isn't known":  func(p *pause) { p.State = "frozen" },
	} {
		f := newFake(t)
		f.ask(doPause)
		var st state
		if err := json.Unmarshal(f.state, &st); err != nil {
			t.Fatal(err)
		}
		change(st.Open)
		f.state, _ = json.Marshal(st)
		f.looked(name)
	}
}

// Nothing but the state is lost, at any step of a call that then goes on. What
// it still writes is a state again; if it writes none, the timer needs none.
func TestNoStateFromAnyStepOn(t *testing.T) {
	for fault, lose := range faults {
		t.Run(fault, func(t *testing.T) {
			for _, seal := range []bool{false, true} {
				atEveryStep(t, lose, func(f *fake, arm func(), when string) {
					if !seal {
						arm()
					}
					f.ask(doPause)
					if seal {
						arm()
						f.ask(doSeal)
					}
					f.hook = nil
					if f.isLost() {
						f.looked(when)
						return
					}
					f.pass(10 * time.Minute)
					if f.status().State == stateSealed {
						f.asleep(when)
						f.ask(doThaw, outcome(outcomeFailed))
					}
					f.fire()
					f.runs(when)
				})
			}
		})
	}
}

// The timer crashes too, or the machine restarts, while the state is lost.
func TestTheTimerCrashesWithoutAState(t *testing.T) {
	atEveryStep(t, func(*fake) { panic(crash{}) }, func(f *fake, arm func(), when string) {
		f.ask(doPause)
		faults["missing"](f)
		arm()
		f.crashes(func() { f.expire(f.id) })
		f.hook = nil
		f.looked(when)
	})
	for _, seal := range []bool{false, true} {
		f := newFake(t)
		f.ask(doPause)
		if seal {
			f.ask(doSeal)
		}
		faults["empty"](f)
		f.reboot() // the hold is gone with it, and the runners are back
		f.want(f.status(), "", codeState)
		f.want(f.ask(doRelease, outcome(outcomeOff), func(r *request) { r.AzureID = "" }), stateIdle, "")
		f.fire()
		if f.runs("released after a restart"); len(f.started) > 0 {
			t.Fatalf("started %v", f.started)
		}
	}
}

// The timer is stopped only when the seal is complete. Whenever the command
// crashes between the hold and that, the timer fires all the same. It sees the
// hold, says why it does not thaw, and goes on saying so as long as the state is
// lost.
func TestTheTimerSeesTheSeal(t *testing.T) {
	sealed := func(until string) *fake {
		f := newFake(t)
		f.ask(doPause)
		f.hook = func(_ int, call string) {
			if f.hold && call == until {
				panic(crash{})
			}
		}
		if !f.crashes(func() { f.ask(doSeal) }) || len(f.timers) != 1 || !f.hold {
			t.Fatalf("no crash after the hold: %v", f.steps)
		}
		f.hook = nil
		return f
	}
	for until, code := range map[string]string{"Frozen": codeKill, "Kill": codeKill, "Alive": codeKill, "Off": codeKill, "StopTimer": ""} {
		f := sealed(until)
		if bytes.Contains(f.state, []byte(stateSealed)) {
			t.Fatalf("a second sign of the seal: %s", f.state)
		}
		f.want(f.status(), stateSealed, code)
		f.pass(10 * time.Minute)
		f.want(f.status(), stateSealed, code)
		f.asleep("the state is there")
		if len(f.timers) != 0 {
			t.Fatal("the timer goes on for nothing")
		}
		f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
		f.runs("settled")

		f = sealed(until)
		faults["half written"](f)
		f.pass(10 * time.Minute)
		f.asleep("the state is lost")
		said := regexp.MustCompile(`do=expire id=a{32} state=sealed (?:frozen_for=[0-9]+ )?code=thaw_failed runner=0 cause="sealed, and the state is lost: `)
		if n := len(said.FindAllString(f.out.String(), -1)); n < 60 {
			t.Fatalf("said %d times:\n%s", n, f.out.String())
		}
	}

	// A hold that is damaged says sealed too. It can be settled as always.
	f := sealed("StopTimer")
	f.fail["Held"] = errors.New("a link that leads nowhere")
	f.pass(10 * time.Minute)
	f.off("a damaged hold")
	f.want(f.status(), stateSealed, codeState)
	f.want(f.ask(doThaw), stateSealed, codeSealed)
	f.hook = func(_ int, call string) {
		if call == "Unhold" {
			delete(f.fail, "Held")
		}
	}
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
	f.runs("settled")

	// Whatever the state says, and whoever has put the hold there.
	f = newFake(t)
	f.ask(doPause)
	f.fail["Thaw"] = errors.New("busy")
	f.want(f.ask(doThaw), stateUndoing, codeThaw)
	delete(f.fail, "Thaw")
	f.hold = true
	f.want(f.expire(f.id), stateSealed, codeKill)
	if len(f.ice) != 2 || len(f.timers) != 0 {
		t.Fatalf("frozen %v, timers %v", f.ice, f.timers)
	}
	f.want(f.ask(doThaw), stateSealed, codeSealed)
	f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
	f.runs("settled")
}

// Without a state too, a thaw that fails is said and tried again.
func TestTheTimerFailsWithoutAState(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	faults["missing"](f)
	f.fail["Thaw"] = errors.New("busy")
	f.pass(pauseFor)
	a := f.expire(f.id)
	if f.want(a, stateUndoing, codeThaw); a.ID != f.id || a.FrozenFor < 240 || len(f.timers) != 1 {
		t.Fatalf("%+v, timers %v", a, f.timers)
	}
	delete(f.fail, "Thaw")
	f.want(f.expire(f.id), "", codeState)
	f.looked("tried again")
}

// Without a way to tell whether there is a hold, the timer keeps its promise.
func TestNobodyKnowsWhetherThereIsAHold(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.fail["Held"] = errors.New("the folder can't be read")
	f.want(f.ask(doSeal), "", codeState)
	f.pass(10 * time.Minute)
	if f.longest >= 5*time.Minute || len(f.ice) > 0 || len(f.timers) != 1 {
		t.Fatalf("frozen %v, for %v, timers %v", f.ice, f.longest, f.timers)
	}
	delete(f.fail, "Held")
	f.fire()
	f.runs("the folder can be read again")
}

// The folder of the state is gone, or others can write to it. No call gets the
// lock then. The timer needs neither.
func TestNoStateFolder(t *testing.T) {
	for _, seal := range []bool{false, true} {
		f := newFake(t)
		f.ask(doPause)
		left := f.timers[f.id]
		if seal {
			f.ask(doSeal)
			f.timers[f.id] = left // it could not be stopped
		}
		f.folder = errors.New("not root's alone")
		f.pass(10 * time.Minute)
		f.want(f.status(), "", codeState)
		f.want(f.ask(doRelease), "", codeState)
		if f.folder = nil; seal {
			f.off("sealed")
			f.want(f.status(), stateSealed, "")
			f.want(f.ask(doThaw, outcome(outcomeFailed)), stateIdle, "")
		} else {
			if f.longest >= 5*time.Minute || len(f.ice) > 0 || len(f.timers) > 0 {
				t.Fatalf("frozen %v, for %v, timers %v", f.ice, f.longest, f.timers)
			}
			// The state that is back knows nothing of what the timer did.
			f.want(f.status(), statePaused, codeRunnerChanged)
			f.want(f.ask(doThaw), stateIdle, "")
		}
		f.runs("with the folder back")
	}

	// A call that has the lock may be sealing. The timer waits for that.
	f := newFake(t)
	f.ask(doPause)
	f.locked = true
	f.want(f.expire(f.id), "", codeBusy)
	f.locked = false
	f.frozen("not touched")
}

// The disk is full from any step of any call on, and stays so for longer than
// a pause lasts. Nothing is left frozen for it, and nothing is sealed that has
// no hold.
func TestAFullDisk(t *testing.T) {
	full := func(f *fake) {
		for _, write := range []string{"Save", "Hold", "Audit"} {
			f.fail[write] = errors.New("no space left on device")
		}
	}
	for name, calls := range map[string][]string{
		"pause":        {doPause},
		"seal":         {doPause, doSeal},
		"thaw":         {doPause, doThaw},
		"settled thaw": {doPause, doSeal, "settle"},
		"release":      {doPause, doSeal, doRelease},
	} {
		t.Run(name, func(t *testing.T) {
			atEveryStep(t, full, func(f *fake, arm func(), when string) {
				var a answer
				for i, do := range calls {
					if i == len(calls)-1 {
						arm()
					}
					if do == "settle" {
						a = f.ask(doThaw, outcome(outcomeFailed))
					} else {
						a = f.ask(do)
					}
				}
				f.hook = nil
				if a.State == stateSealed != f.hold {
					t.Fatalf("%s: hold %v and %+v", when, f.hold, a)
				}
				f.pass(10 * time.Minute)
				if f.hold {
					f.off(when)
				} else if f.longest >= 5*time.Minute || len(f.ice) > 0 {
					t.Fatalf("%s: frozen %v, for %v", when, f.ice, f.longest)
				}
				clear(f.fail)
				if f.hold {
					f.want(f.status(), stateSealed, "")
					f.want(f.ask(doRelease), stateIdle, "")
				}
				f.fire()
				f.runs(when)
			})
		})
	}
}

// A seal whose hold may not be there to stay is refused before a runner is
// ended, and what is undone first is the hold. If that can't be removed, the
// pause is sealed all the same, and the code says that nothing may be sent.
func TestARefusedSeal(t *testing.T) {
	refused := func(remove error) (*fake, answer) {
		f := newFake(t)
		f.ask(doPause)
		f.hook = func(_ int, call string) {
			if call == "Hold" {
				f.hold, f.fail["Hold"], f.fail["Unhold"] = true, errors.New("the folder was not synced"), remove
			}
		}
		a := f.ask(doSeal)
		f.hook = nil
		return f, a
	}
	f, a := refused(nil)
	f.want(a, stateIdle, codeState)
	f.runs("undone")

	f, a = refused(errors.New("read-only"))
	f.want(a, stateSealed, codeStart)
	f.pass(10 * time.Minute)
	f.frozen("the timer has seen the hold")
	f.want(f.status(), stateSealed, codeKill)
	f.want(f.ask(doThaw), stateSealed, codeSealed)
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateSealed, codeStart)
	f.fire()
	f.frozen("the hold is still there")
	delete(f.fail, "Unhold")
	f.want(f.ask(doThaw, outcome(outcomeNeverSent)), stateIdle, "")
	if f.runs("settled"); slices.Contains(f.steps, "Kill") || len(f.started) > 0 {
		t.Fatalf("ended or started a runner: %v", f.steps)
	}
}

// What a person has to do about a lost state, and what it does not allow.
func TestReleaseWithoutAState(t *testing.T) {
	lost := func(seal bool) *fake {
		f := newFake(t)
		f.ask(doPause)
		if seal {
			f.ask(doSeal)
		}
		faults["missing"](f)
		return f
	}
	f := lost(true)
	f.fail["Audit"] = errors.New("not as written")
	f.want(f.ask(doRelease), stateSealed, codeAudit)
	f.off("not written down, not released")
	delete(f.fail, "Audit")
	f.fail["Unhold"] = errors.New("read-only")
	f.want(f.ask(doRelease), stateSealed, codeStart)
	f.off("the hold is there")
	delete(f.fail, "Unhold")
	f.fileErr = errors.New("broken")
	f.want(f.ask(doRelease), stateSealed, codeOwner)
	f.fileErr = nil
	f.audit = nil
	f.want(f.ask(doRelease), stateIdle, "")
	f.runs("released")
	var line map[string]string
	if len(f.audit) != 1 || json.Unmarshal([]byte(f.audit[0]), &line) != nil || line["was"] != "lost" || line["operator"] != "alice" {
		t.Fatalf("audit %q", f.audit)
	}

	// Without a hold the machine is as it is: a listener whose file was replaced
	// meanwhile goes on, a service that is off stays off, and the owner's program
	// may be gone.
	f = lost(false)
	l := f.listener(serviceA)
	l.Exe += " (deleted)"
	f.procs[l.PID] = l
	f.end(serviceB)
	f.fail["GateSum"] = errors.New("missing")
	f.want(f.ask(doRelease), stateIdle, codeGateOpen)
	delete(f.closed, f.id) // by hand
	f.works("as it is")
	if f.procs[l.PID].Stopped || len(f.started) > 0 {
		t.Fatalf("%+v, started %v", f.procs[l.PID], f.started)
	}

	// A listener that is no listed runner's stays as somebody has left it, also
	// when a listed service is off and has no cgroup.
	f = lost(false)
	f.end(serviceA)
	f.end(serviceB)
	other := f.add(proc{Parent: 1, UIDs: []int{1500}, Exe: "/srv/r/bin/Runner.Listener", Cgroup: "/user.slice", Stopped: true})
	if a := f.ask(doRelease); a.State != stateIdle || !f.procs[other.PID].Stopped {
		t.Fatalf("%+v, %+v", a, f.procs[other.PID])
	}

	// What does not work at once is tried again, by a timer of its own. That one
	// knows that the runners are to be started, also if the state is lost again.
	for _, again := range []bool{false, true} {
		f = lost(true)
		f.fail["Start"] = errors.New("exit status 1")
		f.want(f.ask(doRelease), stateUndoing, codeStart)
		if again {
			faults["missing"](f)
		}
		f.want(f.expire(f.id), stateUndoing, codeStart)
		delete(f.fail, "Start")
		if !again {
			f.fire()
			f.runs("tried again")
			continue
		}
		f.want(f.expire(f.id), "", codeState)
		f.looked("tried again without a state")
	}

	// Also when the first timer is over, and when only the kernel knows.
	f = lost(false)
	f.want(f.expire(f.id), "", codeState)
	f.hook = func(int, string) { f.ice["/system.slice/"+serviceB] = true }
	f.want(f.ask(doRelease), stateUndoing, codeThaw)
	f.hook = nil
	f.fire()
	f.runs("tried again")

	// Nothing was paused: a job that runs is left alone.
	f = newFake(t)
	f.spawn(serviceB, "Runner.Worker")
	faults["empty"](f)
	f.want(f.status(), "", codeState)
	f.want(f.ask(doPause), "", codeState)
	f.want(f.ask(doRelease), stateIdle, "")
	f.runs("in order again")

	// A hold that belongs to no pause may be a seal, but not of the last one.
	f = newFake(t)
	f.ask(doPause)
	f.ask(doThaw)
	f.hold = true
	a := f.status()
	if f.want(a, stateSealed, codeThaw); a.ID != "" {
		t.Fatalf("%+v", a)
	}
	f.want(f.ask(doPause), stateSealed, codeThaw)
	f.want(f.ask(doRelease), stateIdle, "")
	f.runs("no hold any more")

	// Without its boot nothing is known at all.
	f = newFake(t)
	f.boot = ""
	f.want(f.status(), "", codeSystem)
}

// The new state does not know which requests were taken before it. So none is
// taken that could be one of them.
func TestNoRequestFromBeforeALostState(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		f := newFake(t)
		longest := func(r *request) { r.Expires = f.now.Add(maxValid).Unix() }
		pause, seal := f.request(doPause, longest), f.request(doSeal, longest)
		f.engine().serve(pause)
		if sealed {
			f.engine().serve(seal)
		}
		faults["missing"](f)
		id := f.id
		f.id = strings.Repeat("9", 32) // what is lost can't be compared with it
		f.want(f.ask(doRelease), stateIdle, "")
		f.fire()
		for range maxValid / time.Second {
			if a := f.engine().serve(pause); a.State != stateIdle || a.Code != codeOld && a.Code != codeExpired {
				t.Fatalf("taken a second time: %+v", a)
			}
			f.pass(time.Second)
		}
		f.want(f.engine().serve(pause), stateIdle, codeExpired)

		// One that can only be from after it counts at once.
		f.id = id
		f.want(f.ask(doPause), statePaused, "")
		f.want(f.ask(doThaw), stateIdle, "")
		faults["missing"](f)
		f.want(f.ask(doRelease), stateIdle, "")
		f.id = strings.Repeat("8", 32)
		f.want(f.ask(doPause, longest), stateIdle, codeOld)
		f.pass(time.Second)
		pause = f.request(doPause, longest)
		f.want(f.engine().serve(pause), statePaused, "")
		f.want(f.engine().serve(pause), statePaused, "") // its answer was lost
		f.want(f.ask(doRelease), stateIdle, "")
		f.fire()
		f.runs("released again")
	}
}

// When systemd does not run the timer, nothing thaws. An answer says so half a
// minute later, in time for an alarm at 5 minutes.
func TestTheTimerDoesNotCome(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	delete(f.timers, f.id)
	f.pass(pauseFor + graceTime)
	f.want(f.status(), statePaused, "")
	f.pass(time.Second)
	a := f.status()
	f.want(a, statePaused, codeThaw)
	if a.FrozenFor != 272 {
		t.Fatalf("%+v", a)
	}
	f.want(f.ask(doThaw), stateIdle, "")
	f.runs("thawed all the same")

	// Nor does one come when somebody removes the hold of a sealed pause by hand.
	// That is said at once, and a thaw starts the runners.
	f.id = strings.Repeat("b", 32)
	f.ask(doPause)
	f.ask(doSeal)
	f.hold = false
	f.want(f.status(), statePaused, codeRunnerChanged)
	f.want(f.ask(doThaw), stateIdle, "")
	if f.runs("started all the same"); len(f.started) != 2 {
		t.Fatalf("started %v", f.started)
	}
}

// An answer on a full disk says what is so: the seal was refused, and nothing
// is frozen any more.
func TestTheAnswerOnAFullDisk(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	f.hook = func(_ int, call string) {
		if call == "Hold" {
			f.fail["Hold"], f.fail["Save"] = errors.New("no space left"), errors.New("no space left")
		}
	}
	a := f.ask(doSeal)
	f.want(a, stateUndoing, codeState)
	if does(a) != "11 running, 12 running" || a.FrozenFor != 0 || f.hold {
		t.Fatalf("%+v, hold %v", a, f.hold)
	}
	f.hook = nil
	clear(f.fail)
	f.fire()
	f.runs("with space again")

	// The hold is what counts, also when nothing else can be read any more.
	f.id = strings.Repeat("b", 32)
	f.ask(doPause)
	f.hook = func(_ int, call string) {
		if call == "StopTimer" {
			f.fail["Units"] = errors.New("no answer in time")
		}
	}
	f.want(f.ask(doSeal), stateSealed, codeSystem)
}

// What the timer carries is all that ends a pause, and no key. Any 64 runners
// fit into one argument of a program, which Linux limits to 128 KiB.
func TestWhatTheTimerCarries(t *testing.T) {
	f := newFake(t)
	f.ask(doPause)
	var st state
	if err := json.Unmarshal(f.state, &st); err != nil {
		t.Fatal(err)
	}
	p, err := fromTimer(f.timers[f.id].arg)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal(p)
	if p.ID != f.id || p.Boot != f.boot || p.GateSum != st.Open.GateSum || p.Owner.Gate != f.file.Gate || len(p.Runners) != 2 ||
		p.Runners[0] != st.Open.Runners[0] || p.Runners[1] != st.Open.Runners[1] || p.Since > st.Open.Since || p.Since < st.Open.Since-1 {
		t.Fatalf("%s\nstate %s", text, f.state)
	}
	if len(p.Owner.Scaler.Key) > 0 || len(p.Owner.Operators) > 0 || strings.Contains(string(text), "alice") {
		t.Fatalf("a key: %s", text)
	}
	if arg := p.forTimer(); !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(arg) || arg[0] == '-' {
		t.Fatalf("not a plain argument: %s", arg)
	}

	name := "actions.runner." + strings.Repeat(`\x2d`, 55) + ".service"
	if !serviceRE.MatchString(name) {
		t.Fatal("no name of a service")
	}
	many := p
	many.Owner.Runners, many.Runners = nil, nil
	for range maxRunners {
		id := identity{1 << 22, 1 << 50}
		many.Owner.Runners = append(many.Owner.Runners, listed{name, 1 << 50, strings.Repeat("a", 39) + "/" + strings.Repeat("b", 100)})
		many.Runners = append(many.Runners, record{name, 1 << 50, "/system.slice/" + name, "4294967294", [3]identity{id, id, id}})
	}
	if n := len(many.forTimer()); n >= 128<<10 {
		t.Fatalf("%d bytes", n)
	}

	fewer := p
	fewer.Runners = p.Runners[:1]
	for _, arg := range []string{"", "x", "e30", p.ID, "%", fewer.forTimer()} {
		if p, err := fromTimer(arg); err == nil {
			t.Errorf("%q: %+v", arg, p)
		}
	}
}
