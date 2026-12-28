package pause

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GitHub gives a job up 10 minutes after a runner accepted it, if the runner
// is frozen since. After about 5 it no longer shows that runner as busy. So
// before a seal, nothing stays frozen for 5 minutes.
const (
	pauseFor   = 4 * time.Minute                // then the timer ends a pause that is not sealed
	sealWithin = 3*time.Minute + 30*time.Second // of the first stop
	retryEvery = 5 * time.Second                // between two tries of the timer
	graceTime  = 30 * time.Second               // for the timer, before an answer says that it did not come
	settleTime = 5 * time.Second                // for a stop, a freeze, a thaw, an end or a start to show
	pollEvery  = 100 * time.Millisecond
)

// state is what is kept between calls, in one file, so that every step from
// one state to the next is one rename. The installation writes the first one: a
// state that is not there is lost, not new.
//
// It does not say whether a pause is sealed. That is what the hold is for: a
// file of its own, which only a seal writes, once every check was passed.
type state struct {
	V    int    `json:"v"`
	Mark mark   `json:"mark"`           // the newest request taken from the scaler
	Old  int64  `json:"old,omitempty"`  // Unix time: one that expires by then may be from before this state
	Last string `json:"last,omitempty"` // the last pause that ended
	Open *pause `json:"open,omitempty"`
}

type mark struct {
	Key        string `json:"key"` // SHA-256 of the scaler's key: a new key counts from the start
	Generation int64  `json:"generation"`
	Seq        int64  `json:"seq"`
	Payload    string `json:"payload"` // SHA-256
}

type pause struct {
	ID      string   `json:"id"`
	Boot    string   `json:"boot"`
	State   string   `json:"state"`    // paused or undoing
	Owner   owner    `json:"owner"`    // the owner's file as it was when the pause began
	GateSum string   `json:"gate_sum"` // of the owner's program, SHA-256
	Runners []record `json:"runners"`
	Until   int64    `json:"until"`            // when the timer ends it, in seconds since boot
	Since   int64    `json:"since,omitempty"`  // when the first listener was stopped, in the same seconds; 0 if none is
	Ended   bool     `json:"ended,omitempty"`  // a seal has ended the runners or was about to, so they are to be started
	Code    string   `json:"code,omitempty"`   // why the last try to end it failed
	Runner  int64    `json:"runner,omitempty"` // which one that was about
}

// record is what a listed runner's service held when the pause began.
type record struct {
	Service string      `json:"service"`
	ID      int64       `json:"id"`
	Cgroup  string      `json:"cgroup"`
	UID     string      `json:"uid"`   // of its account
	Procs   [3]identity `json:"procs"` // launcher, node, listener
}

type identity struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
}

// expireArg is the argument with which the timer runs this command. The other
// one is forTimer.
const expireArg = "expire"

// whole tells whether every runner has its record.
func (p pause) whole() bool { return idRE.MatchString(p.ID) && len(p.Runners) == len(p.Owner.Runners) }

// forTimer is the pause as its timer carries it: all that it takes to end it
// if the state is lost. Everybody can read a unit, so no key is in it.
func (p pause) forTimer() string {
	p.Owner = owner{Gate: p.Owner.Gate, Runners: p.Owner.Runners}
	data, _ := json.Marshal(p) // strings and numbers can always be written
	return base64.RawURLEncoding.EncodeToString(data)
}

func fromTimer(arg string) (pause, error) {
	var p pause
	data, err := base64.RawURLEncoding.DecodeString(arg)
	if err == nil {
		err = json.Unmarshal(data, &p)
	}
	if err == nil && !p.whole() {
		err = errors.New("no pause")
	}
	return p, err
}

type engine struct {
	sys  system
	log  *slog.Logger
	boot string
	st   state
	held bool  // the hold is there, so whatever is open is sealed
	lost error // why the state can't be used
}

// now is the state for an answer.
func (e *engine) now() string {
	switch p := e.st.Open; {
	case e.held:
		return stateSealed
	case p != nil:
		return p.State
	case e.lost != nil:
		return "" // nobody knows
	}
	return stateIdle
}

// serve answers one request.
func (e *engine) serve(input []byte) answer {
	env, err := readEnvelope(input)
	if err != nil {
		return e.finish("", answer{}, refuse(codeRequest))
	}
	if env.Do == doStatus {
		return e.locked(doStatus, func() error { return e.lost })
	}
	return e.locked("request", func() error { return e.act(env) })
}

// expire is what the timer runs, with the pause as it was when the timer was
// set. It ends that pause and no other, and never a sealed one, so a timer that
// is left over is harmless. If the state is lost, what the timer carries stands
// in for it.
func (e *engine) expire(p pause) answer {
	return e.locked(expireArg, func() error {
		if e.lost != nil {
			e.st.Open = &p
			if e.held {
				return e.lost
			}
			if err := e.end(false); err != nil {
				return err
			}
			e.log.Warn("ended without the state", "id", p.ID)
			return e.lost
		}
		if o := e.st.Open; o != nil && o.ID == p.ID && !e.held {
			return e.end(false)
		}
		e.stopTimer(p.ID)
		return nil
	})
}

func (e *engine) stopTimer(id string) {
	if err := e.sys.StopTimer(id); err != nil {
		e.log.Warn("timer not stopped", "id", id)
	}
}

// locked runs do under the one lock that every call takes, and describes how
// things are after it. While a pause is on, that is what a new look at the
// machine shows, never what was meant to be.
func (e *engine) locked(what string, do func() error) answer {
	unlock, err := e.sys.Lock()
	switch {
	case err == nil:
		defer unlock()
	case what != expireArg || codeOf(err) == codeBusy:
		return e.finish(what, answer{}, err)
	default:
		// The folder can't be used, so no call gets the lock. The timer goes on
		// without it, and without the state.
	}
	if e.boot = e.sys.Boot(); e.boot == "" {
		return e.finish(what, answer{}, refuse(codeSystem))
	}
	e.load()
	err = do()
	a := answer{Boot: e.boot}
	if p := e.st.Open; p == nil && e.lost == nil {
		a.ID = e.st.Last
		if what == doStatus {
			a.Needs = e.needed()
		}
	} else if p != nil {
		a.ID, a.PauseBoot = p.ID, p.Boot
		runners, needs, wrong := e.inspect(p)
		if a.Runners, a.Needs = runners, needs; err == nil {
			err = wrong
		}
		up, noTime := e.sys.Uptime()
		if noTime != nil && err == nil {
			err = refuse(codeSystem).because(noTime)
		}
		if noTime == nil && p.Boot == e.boot {
			ended := len(runners) > 0 && !slices.ContainsFunc(runners, func(r runnerAnswer) bool { return r.State != runnerHeld })
			if p.Since != 0 && !ended {
				a.FrozenFor = int64(p.age(up).Seconds()) + 1
			}
			if e.now() == statePaused {
				left := time.Duration(p.Until)*time.Second - up
				a.ThawIn = max(0, int64(left.Seconds()))
				if left < -graceTime && err == nil {
					err = refuse(codeThaw).because(errors.New("the timer has not come"))
				}
			}
		}
	}
	a.State = e.now()
	return e.finish(what, a, err)
}

// age is how long ago the first listener was stopped, or up to a second more.
func (p pause) age(up time.Duration) time.Duration { return up - time.Duration(p.Since)*time.Second }

func (e *engine) finish(what string, a answer, err error) answer {
	a.V, a.At = 1, e.sys.Now().UTC().Truncate(time.Second)
	var r *refusal
	if err != nil && !errors.As(err, &r) {
		r = refuse(codeSystem).because(err)
	}
	line := []any{"do", what, "id", a.ID, "state", a.State}
	if a.FrozenFor != 0 {
		line = append(line, "frozen_for", a.FrozenFor)
	}
	if r != nil {
		a.Code, a.Runner, a.Unit = r.code, r.runner, r.unit
		line = append(line, "code", r.code, "runner", r.runner)
		if r.unit != "" {
			line = append(line, "unit", r.unit)
		}
		if r.cause != nil {
			line = append(line, "cause", r.cause.Error())
		}
	}
	e.log.Info("pause", line...)
	return a
}

// load reads the state and looks for the hold. A state that is missing,
// damaged or not root's alone is lost. Nothing is guessed from it and nothing
// is written over it: until an operator has looked, all else is refused.
func (e *engine) load() {
	data, err := e.sys.Load()
	if err == nil {
		err = strict(data, &e.st)
	}
	if p := e.st.Open; err == nil && (e.st.V != 1 || p != nil && (!p.whole() || p.State != statePaused && p.State != stateUndoing)) {
		err = errors.New("the state is not one that this version writes")
	}
	held, unseen := e.sys.Held()
	if e.held = held; !held && unseen != nil {
		err = unseen // also if there is no state: this must not pass for a machine without a pause
	}
	if err != nil {
		e.st = state{V: 1}
	} else if held && e.st.Open == nil {
		err = errors.New("there is a hold and no pause")
	}
	switch {
	case err != nil && held:
		e.lost = refuse(codeThaw).because(fmt.Errorf("sealed, and the state is lost: %w", err))
	case err != nil:
		e.lost = refuse(codeState).because(err)
	}
}

func (e *engine) save(next state) error {
	if e.lost == nil {
		data, err := json.Marshal(next)
		if err == nil {
			err = e.sys.Save(data)
		}
		if err != nil {
			return refuse(codeState).because(err)
		}
	}
	e.st = next
	return nil
}

// put saves p as the open pause.
func (e *engine) put(p pause) error {
	next := e.st
	next.Open = &p
	return e.save(next)
}

// act does what a signed request asks for, if the right one asks, this
// machine is meant, in this boot and now, and the request is a new one.
func (e *engine) act(env envelope) error {
	// An open pause is ended with the keys it began with, whatever has become
	// of the owner's file since.
	o, err := owner{}, error(nil)
	if p := e.st.Open; p != nil {
		o = p.Owner
	} else if o, err = e.sys.Owner(); err != nil {
		return refuse(codeOwner)
	}
	payload, by, err := o.verify(env)
	if err != nil {
		return err
	}
	operator := by.Name != o.Scaler.Name
	req, err := readRequest(payload, by, operator)
	if err != nil {
		return err
	}
	left := time.Unix(req.Expires, 0).Sub(e.sys.Now())
	switch {
	case req.Host != o.Host:
		return refuse(codeHost)
	case left <= 0 || left > maxValid:
		return refuse(codeExpired)
	case req.Boot != e.boot:
		return refuse(codeBoot)
	}
	e.log.Info("request", "do", req.Do, "id", req.ID, "generation", req.Generation, "seq", req.Seq,
		"outcome", req.Outcome, "azure_request_id", req.AzureID)
	switch {
	case e.lost != nil && operator:
		return e.salvage(o, req)
	case e.lost != nil:
		return e.lost
	}
	if !operator {
		m := mark{Key: hash(by.Key), Generation: req.Generation, Seq: req.Seq, Payload: hash(payload)}
		if m == e.st.Mark {
			return e.again(req)
		}
		if req.Expires <= e.st.Old || m.Key == e.st.Mark.Key && !m.after(e.st.Mark) {
			return refuse(codeOld)
		}
		next := e.st
		next.Mark = m
		if err := e.save(next); err != nil {
			return err
		}
	}
	switch req.Do {
	case doPause:
		return e.pause(o, req.ID)
	case doSeal:
		return e.seal(req.ID, time.Unix(req.Expires, 0))
	default:
		return e.thaw(req)
	}
}

func hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (m mark) after(o mark) bool {
	return m.Generation > o.Generation || m.Generation == o.Generation && m.Seq > o.Seq
}

// again answers the very request that was taken last, whose answer may have
// been lost. It does nothing: the answer shows how things are now.
func (e *engine) again(req request) error {
	now := stateIdle
	if p := e.st.Open; p != nil && p.ID == req.ID {
		now = e.now()
	}
	switch {
	case req.Do == doPause && now == statePaused,
		req.Do == doSeal && now == stateSealed,
		req.Do == doThaw && now == stateIdle && e.st.Last == req.ID:
		return nil
	}
	return refuse(codeRepeated)
}

// pause is the only thing that begins one. Up to the timer it only looks.
func (e *engine) pause(o owner, id string) error {
	if e.st.Open != nil {
		return refuse(codeOpen)
	}
	if e.st.Last == id {
		return refuse(codeOver)
	}
	if v, err := e.sys.Version(); err != nil || v < minSystemd || v > maxSystemd {
		return refuse(codeSystemd).because(err)
	}
	seen, err := e.look(o, nil)
	if err != nil {
		return err
	}
	agent, err := e.sys.Account(o.AgentUser, nil)
	if err != nil {
		return refuse(codeOwner) // it names an account that isn't there
	}
	p := pause{ID: id, Boot: e.boot, State: stateUndoing, Owner: o}
	for i, r := range o.Runners {
		s := seen.runners[i]
		procs, err := s.idle()
		if err != nil {
			return err.of(r.ID)
		}
		if s.frozen || procs[2].Stopped { // by somebody else, who may count on it
			return refuse(codeRunnerNotIdle).of(r.ID)
		}
		if path.Base(s.unit.Cgroup) != r.Service { // a seal ends all that is in it
			return refuse(codeRunnerNotIdle).of(r.ID)
		}
		if err := e.harmless(s.unit.User, agent, procs); err != nil {
			return err.of(r.ID)
		}
		rec := record{Service: r.Service, ID: r.ID, Cgroup: s.unit.Cgroup, UID: strconv.Itoa(procs[2].UIDs[0])}
		for j, q := range procs {
			rec.Procs[j] = identity{q.PID, q.Start}
		}
		p.Runners = append(p.Runners, rec)
	}
	if seen.wrong != nil {
		return seen.wrong
	}
	if p.GateSum, err = e.sys.GateSum(o.Gate); err != nil {
		return refuse(codeGate).because(err)
	}
	up, err := e.sys.Uptime()
	if err != nil {
		return refuse(codeSystem).because(err)
	}
	p.Until = int64((up + pauseFor).Seconds())

	// First the timer, then the state, then the first effect. After a crash in
	// between there is always a timer that undoes what the state names, and if
	// the state does not name its pause, nothing was done yet. The first stop is
	// still to come, so for the timer it counts from now.
	timed := p
	timed.Since = int64(up.Seconds())
	if err := e.sys.SetTimer(timed, pauseFor); err != nil {
		return refuse(codeTimer).because(err)
	}
	if err := e.put(p); err != nil {
		return err
	}
	if err := e.apply(p); err != nil {
		return e.undo(err)
	}
	return nil
}

// apply blocks new local work, stops every listener and freezes its service.
// A stopped listener takes and starts no job, so what is seen after the stop
// is still so when the freeze takes effect, and after the freeze it is looked
// at again.
func (e *engine) apply(p pause) error {
	if err := e.ask(p, "close"); err != nil {
		return err
	}
	// The time comes before the first stop: whatever happens from here on, the
	// state never says that a runner has been frozen for less than it was.
	up, err := e.sys.Uptime()
	if err != nil {
		return refuse(codeSystem).because(err)
	}
	p.Since = int64(up.Seconds())
	if err := e.put(p); err != nil {
		return err
	}
	for _, r := range p.Runners {
		if err := e.signal(r, true); errors.Is(err, errGone) {
			return refuse(codeRunnerChanged).of(r.ID)
		} else if err != nil {
			return refuse(codeSystem).of(r.ID).because(err)
		}
	}
	if err := e.await(p, false); err != nil {
		return err
	}
	for _, r := range p.Runners {
		if err := e.sys.Freeze(r.Service); err != nil {
			return refuse(codeFreeze).of(r.ID).because(err)
		}
	}
	if err := e.await(p, true); err != nil {
		return err
	}
	p.State = statePaused
	return e.put(p)
}

// seal ends the frozen runners, and keeps their services from starting until a
// power-off of the machine is settled. The request is good until expires, for
// its last step as well.
func (e *engine) seal(id string, expires time.Time) error {
	p := e.st.Open
	switch {
	case p == nil && e.st.Last == id:
		return refuse(codeOver)
	case p == nil:
		return refuse(codeNotPaused)
	case p.ID != id:
		return refuse(codeOpen)
	case e.held:
		return nil
	case p.State != statePaused || p.Boot != e.boot:
		return refuse(codeNotPaused)
	}
	if o, err := e.sys.Owner(); err != nil || !reflect.DeepEqual(o, p.Owner) {
		return refuse(codeOwner)
	}
	err := e.confirm(*p, expires)
	if err == nil {
		err = e.kill(*p)
	}
	if err != nil {
		return e.undo(err)
	}
	e.stopTimer(id)
	return nil
}

// confirm makes all checks once more and then writes the hold. That is the one
// step from paused to sealed: before it the timer ends the pause, after it the
// timer sees the hold.
func (e *engine) confirm(p pause, expires time.Time) error {
	if err := e.ask(p, "check"); err != nil {
		return err
	}
	if _, _, err := e.inspect(&p); err != nil {
		return err
	}
	if err := e.late(p, expires); err != nil {
		return err
	}
	// First it is on disk that the runners may be ended: whatever happens from
	// here on, the end of the pause starts them.
	p.Ended = true
	if err := e.put(p); err != nil {
		return err
	}
	if err := e.sys.Hold(p.ID); err != nil {
		return refuse(codeState).because(err) // if it is there all the same, the end removes it
	}
	e.held = true
	// systemd starts none of these services any more. So what is frozen now is
	// what was looked at: no new listener can have taken its place since.
	for _, r := range p.Runners {
		if frozen, err := e.sys.Frozen(r.Cgroup); err != nil || !frozen {
			return refuse(codeRunnerChanged).of(r.ID).because(err)
		}
	}
	return e.late(p, expires)
}

// late is an error if the scaler's last look is too old by its own word, or if
// the runners have been frozen for too long.
func (e *engine) late(p pause, expires time.Time) error {
	up, err := e.sys.Uptime()
	switch {
	case err != nil:
		return refuse(codeSystem).because(err)
	case p.age(up) > sealWithin:
		return refuse(codeTooLate)
	case !e.sys.Now().Before(expires):
		return refuse(codeExpired)
	}
	return nil
}

// kill ends the runners as they are, stopped and frozen. One that woke up for
// it could begin to accept a job. A stop by systemd does wake it, so that comes
// only when nothing is left; it is there for a restart that systemd still means
// to make. What counts is the look at the end.
func (e *engine) kill(p pause) error {
	e.log.Info("ending the runners", "id", p.ID)
	for _, r := range p.Runners {
		if err := e.sys.Kill(r.Cgroup); err != nil {
			return refuse(codeKill).of(r.ID).because(err)
		}
	}
	for end := e.sys.Now().Add(settleTime); ; e.sys.Sleep(pollEvery) {
		left := (*refusal)(nil)
		for _, r := range p.Runners {
			if alive, err := e.sys.Alive(r.Cgroup); alive || err != nil {
				left = refuse(codeKill).of(r.ID).because(err)
			}
		}
		if left == nil {
			break
		}
		if e.sys.Now().After(end) {
			return left
		}
	}
	for _, r := range p.Runners {
		e.off(r)
	}
	_, _, err := e.inspect(&p)
	return err
}

func (e *engine) off(r record) {
	if err := e.sys.Off(r.Service); err != nil {
		e.log.Warn("service not stopped", "runner", r.ID, "cause", err.Error())
	}
}

// thaw ends a pause, for the scaler or for an operator.
func (e *engine) thaw(req request) error {
	p := e.st.Open
	switch {
	case p == nil:
		// The id is over all the same: a pause with it that comes later is refused.
		next := e.st
		next.Last = req.ID
		return e.save(next)
	case p.ID != req.ID:
		return refuse(codeOpen)
	case e.held && req.Outcome == "":
		return refuse(codeSealed)
	case req.Outcome == outcomeOff && p.Boot == e.boot:
		return refuse(codeNotOff)
	}
	if req.Do != doRelease {
		return e.end(false)
	}
	if err := e.note(req, e.now()); err != nil {
		return err
	}
	return e.end(true)
}

// salvage ends whatever a pause has left when the state is lost, and begins a
// new state. It goes by the machine and the owner's file as they are now. The
// pause can't be compared with the one in the request, which only a person who
// has looked can answer for.
func (e *engine) salvage(o owner, req request) error {
	p, err := e.found(o, req.ID)
	if err != nil {
		return err
	}
	if err := e.note(req, "lost"); err != nil {
		return err
	}
	// The new state does not know which requests were taken. So none counts that
	// could have been until now.
	e.st.Old = e.sys.Now().Add(maxValid).Unix()
	e.st.Open, e.lost = &p, nil
	return e.end(true)
}

// note writes down who releases a pause and why, before anything is done.
func (e *engine) note(req request, was string) error {
	line, err := json.Marshal(map[string]string{
		"at": e.sys.Now().UTC().Format(time.RFC3339), "do": req.Do, "id": req.ID, "boot": e.boot,
		"was": was, "operator": req.Operator, "outcome": req.Outcome, "reason": req.Reason,
	})
	if err == nil {
		err = e.sys.Audit(line)
	}
	if err != nil {
		return refuse(codeAudit).because(err)
	}
	return nil
}

// undo ends a pause that did not come about, and says why it did not, or what
// is still not undone, which matters more.
func (e *engine) undo(cause error) error {
	e.log.Warn("undoing", "id", e.st.Open.ID, "cause", cause.Error())
	if err := e.end(false); err != nil {
		return err
	}
	return cause
}

// end takes back all that a pause did: the hold, the freeze, the stop, the end
// of the runners and the block on local work. Each of these may have been taken
// back before, or never done. A hold that can't be removed ends nothing, as the
// pause is still sealed. After that, a step that fails keeps none of the others
// from being tried, and only when nothing has failed is the pause over. Until
// then the timer tries again.
//
// A release by an operator is over even if the gate does not open. That is
// the way out when the program is gone for good.
func (e *engine) end(byOperator bool) error {
	p := *e.st.Open
	here := p.Boot == e.boot // a restart has taken back all but the block on local work
	if e.held {
		// Without the hold, a restart that systemd still means to make would come
		// by itself, whenever that is. So none is left. What still lives is not
		// stopped, as that would wake it before its time.
		for _, r := range p.Runners {
			if alive, err := e.sys.Alive(r.Cgroup); err == nil && !alive {
				e.off(r)
			}
		}
		e.stopTimer(p.ID) // one from before the seal doesn't know that the runners have ended
	}
	if e.held || !here || byOperator {
		// The timer that tries again may be gone. As in pause, a new one comes
		// first: as long as the hold is there, it does nothing.
		if err := e.sys.SetTimer(p, retryEvery); err != nil {
			e.log.Warn("timer not set", "id", p.ID)
		}
	}
	// With the hold goes the seal. Whatever happens from there on, the timer can
	// end the rest.
	remove := e.sys.Unhold()
	held, unseen := e.sys.Held()
	if held || unseen != nil && e.held {
		return refuse(codeStart).because(errors.Join(errors.New("the hold is still there"), remove, unseen))
	}
	e.held = false
	next := e.st
	next.Last = p.ID // from here on the id is worth nothing
	p.State, p.Code, p.Runner = stateUndoing, "", 0
	next.Open = &p
	if err := e.save(next); err != nil {
		e.st = next // a full disk keeps nothing frozen; the timer writes it down later
	}

	var failed *refusal
	try := func(r *refusal) {
		if r != nil {
			e.log.Warn("not undone", "id", p.ID, "code", r.Error(), "runner", r.runner)
			if failed == nil {
				failed = r
			}
		}
	}
	if unseen != nil { // nobody can tell whether there is a hold
		try(refuse(codeState).because(unseen))
	}
	if here { // the recorded processes are of this boot
		if no := e.unfreeze(p); no != nil {
			try(no)
		} else {
			p.Since = 0
		}
		if p.Ended {
			try(e.start(p))
		}
	}
	if _, err := e.sys.Gate(p.Owner.Gate, p.GateSum, "open", p.ID); err != nil {
		try(refuse(codeGateOpen).because(err))
	}
	if failed != nil && !(byOperator && failed.code == codeGateOpen) {
		p.Code, p.Runner = failed.code, failed.runner
		if err := e.put(p); err != nil {
			e.log.Warn("reason not saved", "id", p.ID)
		}
		return failed
	}
	next.Open = nil
	if err := e.save(next); err != nil {
		return err
	}
	e.stopTimer(p.ID)
	if failed != nil {
		return failed
	}
	return nil
}

// unfreeze lets the recorded listeners go on and thaws every service, until a
// look at the machine confirms it. The listeners come first, as that needs no
// systemd: one that is only stopped need not wait while systemd hangs.
func (e *engine) unfreeze(p pause) *refusal {
	for end := e.sys.Now().Add(settleTime); ; e.sys.Sleep(pollEvery) {
		for _, r := range p.Runners {
			_ = e.signal(r, false) // whether it goes on is seen below
		}
		stuck := map[string]error{}
		for _, r := range p.Runners {
			stuck[r.Service] = e.sys.Thaw(r.Service)
		}
		units, err := e.sys.Units(p.services()...)
		procs, err2 := e.sys.Procs()
		if err = errors.Join(err, err2); err != nil {
			return refuse(codeThaw).because(err)
		}
		bad := (*refusal)(nil)
		for _, r := range p.Runners {
			frozen, err := e.sys.Frozen(r.Cgroup)
			if frozen || err != nil || stopped(procs, r.Procs[2]) ||
				// A freeze that systemd has not finished could still come. Only
				// its word that it thawed, or a service that has ended, rules that out.
				stuck[r.Service] != nil && units[r.Service].Active == "active" {
				bad = refuse(codeThaw).of(r.ID).because(errors.Join(err, stuck[r.Service]))
				break
			}
		}
		if bad == nil || e.sys.Now().After(end) {
			return bad
		}
	}
}

func stopped(procs []proc, id identity) bool {
	return slices.ContainsFunc(procs, func(q proc) bool {
		return q.PID == id.PID && q.Start == id.Start && q.Stopped
	})
}

// start starts the runners that a seal has ended, until a look at the machine
// shows every service active. That a start was no error says nothing: systemd
// says so too when the condition has kept the service back.
func (e *engine) start(p pause) *refusal {
	asked := false
	for end := e.sys.Now().Add(settleTime); ; e.sys.Sleep(pollEvery) {
		units, err := e.sys.Units(p.services()...)
		if err != nil {
			return refuse(codeStart).because(err)
		}
		bad := (*refusal)(nil)
		for _, r := range p.Runners {
			if units[r.Service].Active == "active" {
				continue
			}
			bad = refuse(codeStart).of(r.ID)
			if !asked {
				if err := e.sys.Start(r.Service); err != nil {
					e.log.Warn("service not started", "runner", r.ID, "cause", err.Error())
				}
			}
		}
		if bad == nil || e.sys.Now().After(end) {
			return bad
		}
		asked = true
	}
}

func (p pause) services() []string {
	var all []string
	for _, r := range p.Runners {
		all = append(all, r.Service)
	}
	return all
}

var errGone = errors.New("the process has ended")

// signal stops the listener of r or lets it go on, that very process and no
// other: it is pinned first and compared with the record after that.
func (e *engine) signal(r record, stop bool) error {
	id := r.Procs[2]
	p, err := e.sys.Pin(id.PID)
	if err != nil {
		return err
	}
	defer p.Close()
	start, err := p.Start()
	if err != nil {
		return err
	}
	if start != id.Start {
		return errGone
	}
	if stop {
		return p.Stop()
	}
	return p.Continue()
}

// ask puts the gate's question. Only the exact answer lets a pause go on.
func (e *engine) ask(p pause, verb string) error {
	out, err := e.sys.Gate(p.Owner.Gate, p.GateSum, verb, p.ID)
	if err != nil || strings.TrimSuffix(out, "\n") != "clear "+p.ID {
		return refuse(codeGate).because(err)
	}
	return nil
}

// await waits until every listener is stopped, and frozen if asked for. It
// ends at once when anything else on the machine is not as recorded.
func (e *engine) await(p pause, frozen bool) error {
	for end := e.sys.Now().Add(settleTime); ; e.sys.Sleep(pollEvery) {
		seen, err := e.look(p.Owner, p.Runners)
		if err != nil {
			return err
		}
		if seen.wrong != nil {
			return seen.wrong
		}
		late := int64(0)
		for i, r := range p.Runners {
			procs, err := seen.runners[i].idle()
			if err != nil {
				return err.of(r.ID)
			}
			if !r.same(procs) {
				return refuse(codeRunnerChanged).of(r.ID)
			}
			if !procs[2].Stopped || seen.runners[i].frozen != frozen {
				late = r.ID
			}
		}
		if late == 0 {
			return nil
		}
		if e.sys.Now().After(end) {
			return refuse(codeFreeze).of(late)
		}
	}
}
