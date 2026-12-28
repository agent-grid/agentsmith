package pause

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

// fake is a machine with runner services, kept in memory. Every call of the
// logic is one step. Before a step, hook may change the machine, as other
// programs on a real one would, or crash the command.
type fake struct {
	t    *testing.T
	boot string
	now  time.Time
	up   time.Duration

	file     owner
	fileErr  error
	units    map[string]unit
	procs    map[int]proc
	ice      map[string]bool // cgroups that are frozen
	accounts map[string]account
	noCond   map[string]bool // services without the start condition

	state  []byte // nil without one
	rights error  // others can write to the state file; one that is saved is a new file
	folder error  // the state folder can't be used
	hold   bool
	audit  []string
	timers map[string]timer
	logs   map[int]string  // log_test.go
	out    strings.Builder // what the command logs

	still   time.Duration // since when anything is stopped or frozen without a seal
	longest time.Duration // that this has lasted

	gateSum string
	closed  map[string]bool // ids for which local work is blocked
	answers func(verb, id string) (string, error)

	meddled bool             // somebody else let a stopped listener go on
	fail    map[string]error // by call: it does nothing and returns this
	started []string         // services that Start was called for
	locked  bool
	steps   []string
	hook    func(step int, call string)
	sys     system // in place of this machine: one that wraps it

	scaler, operator ed25519.PrivateKey
	seq              int64
	id               string
	pid              int
}

// timer is one that systemd keeps, with the argument for expire.
type timer struct {
	due time.Duration
	arg string
}

const (
	serviceA = "actions.runner.acme-web.build-1.service"
	serviceB = "actions.runner.acme-web.build-2.service"
	runnerID = 1001 // the uid of the runners' account
)

func newFake(t *testing.T) *fake {
	f := &fake{
		t: t, boot: "b00000000001", now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), up: time.Hour,
		units: map[string]unit{}, procs: map[int]proc{}, ice: map[string]bool{}, noCond: map[string]bool{},
		accounts: map[string]account{
			"runner":     {UID: runnerID, Groups: []string{"runner", "systemd-journal"}},
			"agentsmith": {UID: 998, Groups: []string{"agentsmith"}, Sudo: true},
		},
		state: []byte(`{"v":1}`), timers: map[string]timer{}, closed: map[string]bool{}, gateSum: "sum-1",
		fail: map[string]error{}, id: strings.Repeat("a", 32), pid: 100,
	}
	key := func() ed25519.PrivateKey {
		_, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		return private
	}
	f.scaler, f.operator = key(), key()
	f.file = owner{
		V: 1, Host: "machine-1", AgentUser: "agentsmith", Gate: "/usr/local/sbin/local-work",
		Scaler:    signer{"fleet", f.scaler.Public().(ed25519.PublicKey)},
		Operators: []signer{{"alice", f.operator.Public().(ed25519.PublicKey)}},
		Runners:   []listed{{serviceA, 11, "acme/web"}, {serviceB, 12, "acme/web"}},
	}
	f.units["cron.service"] = unit{Active: "active", Sub: "running", Main: 50, Cgroup: "/system.slice/cron.service"}
	f.add(proc{PID: 50, Parent: 1, UIDs: []int{0, 0, 0, 0}, Exe: "/usr/sbin/cron", Cgroup: "/system.slice/cron.service"})
	f.run(serviceA)
	f.run(serviceB)
	return f
}

func (f *fake) add(p proc) proc {
	if p.PID == 0 {
		f.pid++
		p.PID = f.pid
	}
	f.pid++
	p.Start = uint64(f.pid)
	f.procs[p.PID] = p
	return p
}

// run starts a runner service as systemd does.
func (f *fake) run(service string) {
	cgroup := "/system.slice/" + service
	root := "/home/runner/" + strings.TrimSuffix(service, ".service")
	in := func(parent int, exe string) proc {
		return f.add(proc{Parent: parent, UIDs: []int{runnerID, runnerID, runnerID, runnerID},
			Groups: []int{runnerID}, Exe: exe, Cgroup: cgroup})
	}
	launcher := in(1, "/usr/bin/bash")
	node := in(launcher.PID, root+"/externals.2.330.0/node20/bin/node")
	in(node.PID, root+"/bin.2.330.0/Runner.Listener")
	f.units[service] = unit{Active: "active", Sub: "running", User: "runner", Main: launcher.PID, Cgroup: cgroup}
}

// end stops a service, as a person may do.
func (f *fake) end(service string) {
	u := f.units[service]
	for pid, p := range f.procs {
		if p.Cgroup == u.Cgroup {
			delete(f.procs, pid)
		}
	}
	delete(f.ice, u.Cgroup)
	f.units[service] = unit{Active: "inactive", Sub: "dead", User: u.User}
}

func (f *fake) listener(service string) proc {
	for _, p := range f.procs {
		if p.Cgroup == "/system.slice/"+service && strings.HasSuffix(p.Exe, "/Runner.Listener") {
			return p
		}
	}
	return proc{}
}

// awake tells whether the listener can do anything.
func (f *fake) awake(l proc) bool { return l.PID != 0 && !l.Stopped && !f.ice[l.Cgroup] }

// spawn lets the listener start a child.
func (f *fake) spawn(service, exe string) {
	l := f.listener(service)
	if !f.awake(l) {
		return
	}
	f.add(proc{Parent: l.PID, UIDs: l.UIDs, Groups: l.Groups, Exe: strings.TrimSuffix(l.Exe, "Runner.Listener") + exe, Cgroup: l.Cgroup})
}

// reboot restarts the machine: what was in memory is gone, and systemd starts
// the runner services unless the start condition keeps them back.
func (f *fake) reboot() {
	f.boot = fmt.Sprintf("b%011d", len(f.steps)+2)
	f.up, f.locked = time.Minute, false
	f.now = f.now.Add(10 * time.Minute)
	f.timers, f.ice = map[string]timer{}, map[string]bool{}
	for _, s := range []string{serviceA, serviceB} {
		was, ok := f.units[s]
		if !ok {
			continue
		}
		f.end(s)
		if f.hold && !f.noCond[s] {
			f.units[s] = unit{Active: "inactive", Sub: "dead", User: was.User, Kept: true}
		} else {
			f.run(s)
		}
	}
}

type crash struct{}

// crashes runs do and reports whether the command crashed in it. What a
// crashed command held or had not done yet is gone.
func (f *fake) crashes(do func()) (crashed bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(crash); !ok {
				panic(r)
			}
			crashed, f.locked = true, false
		}
	}()
	do()
	return false
}

func (f *fake) engine() *engine {
	sys := system(f)
	if f.sys != nil {
		sys = f.sys
	}
	return &engine{sys: sys, log: slog.New(slog.NewTextHandler(&f.out, nil))}
}

// pass lets time pass. The timers that are due meanwhile run.
func (f *fake) pass(d time.Duration) {
	f.t.Helper()
	for end := f.up + d; ; {
		next := ""
		for id, t := range f.timers {
			if t.due <= end && (next == "" || t.due < f.timers[next].due) {
				next = id
			}
		}
		if next == "" {
			left := max(0, end-f.up) // a try may have taken longer
			f.now, f.up = f.now.Add(left), f.up+left
			return
		}
		if due := f.timers[next].due; due > f.up {
			f.now, f.up = f.now.Add(due-f.up), due
		}
		f.expire(next)
		if t, ok := f.timers[next]; ok {
			f.timers[next] = timer{f.up + retryEvery, t.arg}
		}
	}
}

// expire runs a timer now.
func (f *fake) expire(id string) answer {
	f.t.Helper()
	p, err := fromTimer(f.timers[id].arg)
	if err != nil || p.ID != id {
		f.t.Fatalf("timer %q carries %+v, %v", id, p, err)
	}
	return f.engine().expire(p)
}

// fire lets the time pass until no timer is left.
func (f *fake) fire() {
	f.t.Helper()
	for n := 0; len(f.timers) > 0; n++ {
		if n > 20 {
			f.t.Fatalf("a timer never ends: %v", f.timers)
		}
		f.pass(pauseFor)
	}
}

func signed(key ed25519.PrivateKey, name string, payload []byte) []byte {
	out, err := json.Marshal(envelope{V: 1, Key: name,
		Payload: base64.StdEncoding.EncodeToString(payload),
		Sig:     base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(signPrefix), payload...)))})
	if err != nil {
		panic(err)
	}
	return out
}

// request makes the next request of the scaler, or with do release one of the
// operator, for this machine, boot and pause.
func (f *fake) request(do string, change ...func(*request)) []byte {
	r := request{Do: do, Host: "machine-1", Boot: f.boot, ID: f.id, Expires: f.now.Add(time.Minute).Unix()}
	key, name := f.scaler, "fleet"
	if do == doRelease {
		key, name = f.operator, "alice"
		r.Operator, r.Outcome, r.Reason = "alice", outcomeFailed, "the server is gone"
	} else {
		f.seq++
		r.Generation, r.Seq = 1, f.seq
	}
	for _, c := range change {
		c(&r)
	}
	payload, err := json.Marshal(r)
	if err != nil {
		f.t.Fatal(err)
	}
	return signed(key, name, payload)
}

func outcome(o string) func(*request) {
	return func(r *request) {
		if r.Outcome = o; o != outcomeNeverSent {
			r.AzureID = "0a1b-2c3d"
		}
	}
}

func (f *fake) ask(do string, change ...func(*request)) answer {
	return f.engine().serve(f.request(do, change...))
}

func (f *fake) status() answer { return f.engine().serve([]byte(`{"v":1,"do":"status"}`)) }

// want fails the test unless a has this state and code.
func (f *fake) want(a answer, state, code string) {
	f.t.Helper()
	if a.State != state || a.Code != code {
		f.t.Fatalf("answer %+v, want state %q and code %q", a, state, code)
	}
}

// works fails the test unless nothing is left of any pause, and nothing was
// still for 5 minutes without a seal.
func (f *fake) works(when string) {
	f.t.Helper()
	if f.longest >= 5*time.Minute {
		f.t.Fatalf("%s: stopped or frozen for %v without a seal", when, f.longest)
	}
	for _, p := range f.procs {
		if p.Stopped {
			f.t.Fatalf("%s: a process is still stopped: %+v", when, p)
		}
	}
	a := f.status()
	if len(f.ice) > 0 || f.hold || len(f.closed) > 0 || len(f.timers) > 0 || a.State != stateIdle || a.Code != "" {
		f.t.Fatalf("%s: something is left: frozen %v, hold %v, gate closed %v, timers %v, status %+v",
			when, f.ice, f.hold, f.closed, f.timers, a)
	}
}

// runs fails the test unless both runners wait for jobs.
func (f *fake) runs(when string) {
	f.t.Helper()
	f.works(when)
	for _, s := range []string{serviceA, serviceB} {
		if f.units[s].Active != "active" || f.listener(s).PID == 0 {
			f.t.Fatalf("%s: %s does not run", when, s)
		}
	}
}

// frozen fails the test unless both runners are frozen, idle and stopped.
func (f *fake) frozen(when string) {
	f.t.Helper()
	for _, s := range []string{serviceA, serviceB} {
		l := f.listener(s)
		if !l.Stopped || !f.ice[l.Cgroup] {
			f.t.Fatalf("%s: %s is not frozen", when, s)
		}
		if f.took(s) {
			f.t.Fatalf("%s: %s is frozen with a job that it took", when, s)
		}
	}
	for _, p := range f.procs {
		if strings.HasSuffix(p.Exe, "/Runner.Worker") {
			f.t.Fatalf("%s: a job is frozen", when)
		}
	}
}

// From here on: the machine as the logic uses it.

func (f *fake) step(call string) error {
	f.steps = append(f.steps, call)
	f.note()
	if f.hook != nil {
		f.hook(len(f.steps), call)
		f.note()
	}
	if !f.locked && call != "Lock" && f.folder == nil {
		f.t.Fatalf("%s without the lock", call)
	}
	return f.fail[call]
}

// onDisk is a step that needs the state folder.
func (f *fake) onDisk(call string) error { return errors.Join(f.step(call), f.folder) }

// note keeps the longest time that anything was still without a seal.
func (f *fake) note() {
	still := len(f.ice) > 0
	for _, p := range f.procs {
		still = still || p.Stopped
	}
	if !still || f.hold {
		f.still = f.up
	}
	f.longest = max(f.longest, f.up-f.still)
}

func (f *fake) Boot() string                   { return f.boot }
func (f *fake) Now() time.Time                 { return f.now }
func (f *fake) Uptime() (time.Duration, error) { return f.up, f.step("Uptime") }
func (f *fake) Sleep(d time.Duration) {
	_ = f.step("Sleep")
	f.up, f.now = f.up+d, f.now.Add(d)
}

func (f *fake) Lock() (func(), error) {
	if err := f.onDisk("Lock"); err != nil {
		return nil, refuse(codeState).because(err)
	}
	if f.locked {
		return nil, refuse(codeBusy)
	}
	f.locked = true
	return func() { f.locked = false }, nil
}

func (f *fake) Owner() (owner, error) { return f.file, errors.Join(f.step("Owner"), f.fileErr) }

func (f *fake) Units() (map[string]unit, error) {
	err := f.step("Units")
	out := map[string]unit{}
	for name, u := range f.units {
		out[name] = u
	}
	return out, err
}

func (f *fake) Procs() ([]proc, error) {
	err := f.step("Procs")
	var out []proc
	for _, p := range f.procs {
		out = append(out, p)
	}
	return out, err
}

func (f *fake) Frozen(cgroup string) (bool, error) {
	err := f.step("Frozen")
	return f.ice[cgroup], err
}

func (f *fake) Condition(service string) error {
	if err := f.step("Condition"); err != nil {
		return err
	}
	if f.noCond[service] {
		return errors.New("not there")
	}
	return nil
}

func (f *fake) Account(name string, gids []int) (account, error) {
	err := f.step("Account")
	a, ok := f.accounts[name]
	if !ok {
		return a, errors.New("no such account")
	}
	a.Groups = slices.Clone(a.Groups)
	if slices.Contains(gids, 999) {
		a.Groups = append(a.Groups, "docker")
	}
	return a, err
}

func (f *fake) Freeze(service string) error {
	if err := f.step("Freeze"); err != nil {
		return err
	}
	if f.took(service) {
		f.t.Fatal("a listener is frozen that has just taken a job")
	}
	u := f.units[service]
	if u.Active != "active" {
		return errors.New("not active")
	}
	for _, p := range f.procs {
		if p.Cgroup == u.Cgroup && strings.HasSuffix(p.Exe, "/Runner.Worker") && !f.meddled {
			f.t.Fatal("a job is frozen, if only for a moment")
		}
	}
	f.ice[u.Cgroup] = true
	return nil
}

func (f *fake) Thaw(service string) error {
	if err := f.step("Thaw"); err != nil {
		return err
	}
	u := f.units[service]
	if u.Active != "active" {
		return errors.New("not active")
	}
	delete(f.ice, u.Cgroup)
	return nil
}

func (f *fake) Start(service string) error {
	if err := f.step("Start"); err != nil {
		return err
	}
	f.started = append(f.started, service)
	if f.hold {
		f.t.Fatal("a start while the hold is there")
	}
	f.run(service)
	return nil
}

func (f *fake) SetTimer(p pause, after time.Duration) error {
	if err := f.step("SetTimer"); err != nil {
		return err
	}
	if _, ok := f.timers[p.ID]; ok {
		return errors.New("there is one")
	}
	f.timers[p.ID] = timer{f.up + after, p.forTimer()}
	return nil
}

func (f *fake) StopTimer(id string) error {
	if err := f.step("StopTimer"); err != nil {
		return err
	}
	delete(f.timers, id)
	return nil
}

func (f *fake) GateSum(string) (string, error) {
	if err := f.step("GateSum"); err != nil {
		return "", err
	}
	return f.gateSum, nil
}

func (f *fake) Gate(_, sum, verb, id string) (string, error) {
	if err := f.step("Gate " + verb); err != nil {
		return "", err
	}
	if sum != f.gateSum {
		return "", errors.New("another program")
	}
	if f.answers != nil {
		if out, err := f.answers(verb, id); out != "" || err != nil {
			return out, err
		}
	}
	switch verb {
	case "close":
		f.closed[id] = true
	case "open":
		delete(f.closed, id)
		return "", nil
	}
	return "clear " + id + "\n", nil
}

func (f *fake) Load() ([]byte, error) {
	if err := f.onDisk("Load"); err != nil {
		return nil, err
	}
	if f.state == nil {
		return nil, fs.ErrNotExist
	}
	return f.state, f.rights
}
func (f *fake) Save(data []byte) error {
	if err := f.onDisk("Save"); err != nil {
		return err
	}
	f.state, f.rights = data, nil
	return nil
}
func (f *fake) Held() (bool, error) { return f.hold, f.step("Held") }
func (f *fake) Hold(string) error {
	if err := f.onDisk("Hold"); err != nil {
		return err
	}
	f.hold = true
	return nil
}
func (f *fake) Unhold() error {
	if err := f.step("Unhold"); err != nil {
		return err
	}
	if !f.hold {
		return f.fail["Held"] // there may be one that nobody can see
	}
	f.hold = false
	return nil
}
func (f *fake) Audit(line []byte) error {
	if err := f.onDisk("Audit"); err != nil {
		return err
	}
	f.audit = append(f.audit, string(line))
	return nil
}

// fakePin is one process, held as by a pidfd.
type fakePin struct {
	f     *fake
	pid   int
	start uint64
}

func (f *fake) Pin(pid int) (pinned, error) {
	if err := f.step("Pin"); err != nil {
		return nil, err
	}
	p, ok := f.procs[pid]
	if !ok {
		return nil, errGone
	}
	return fakePin{f, pid, p.Start}, nil
}

func (p fakePin) Close() {}

// Start reads what has the pid now, as /proc does.
func (p fakePin) Start() (uint64, error) {
	if err := p.f.step("Start of pid"); err != nil {
		return 0, err
	}
	now, ok := p.f.procs[p.pid]
	if !ok {
		return 0, errGone
	}
	return now.Start, nil
}

func (p fakePin) signal(call string, stop bool) error {
	if err := p.f.step(call); err != nil {
		return err
	}
	now, ok := p.f.procs[p.pid]
	if !ok || now.Start != p.start {
		return errGone
	}
	if !isListener(now.Exe) {
		p.f.t.Fatalf("another process gets a signal: %+v", now)
	}
	now.Stopped = stop
	p.f.procs[p.pid] = now
	return nil
}

func (p fakePin) Stop() error     { return p.signal("Stop", true) }
func (p fakePin) Continue() error { return p.signal("Continue", false) }
