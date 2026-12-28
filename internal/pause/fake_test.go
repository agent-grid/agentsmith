package pause

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path"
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
	tied     map[string]bool // services that another unit would stop
	needs    map[string][]string
	systemd  int // its version

	restart map[string]time.Duration // how long after its end systemd starts a service again; one without does not
	again   map[string]time.Duration // when it will
	tough   string                   // a service whose processes don't end, as when a disk does not answer
	forgets bool                     // systemd drops a service from memory when it is off, as one that isn't enabled

	state  []byte // nil without one
	rights error  // others can write to the state file; one that is saved is a new file
	folder error  // the state folder can't be used
	hold   bool
	audit  []string
	timers map[string]timer
	out    strings.Builder // what the command logs

	still   time.Duration // since when anything is stopped or frozen without a seal
	longest time.Duration // that this has lasted

	gateSum string
	closed  map[string]bool // ids for which local work is blocked
	answers func(verb, id string) (string, error)

	meddled bool             // somebody else let a stopped listener go on
	skipped int              // starts that the condition kept back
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

	storage = "storage.service"
	disk    = "dev-data.device"
)

func newFake(t *testing.T) *fake {
	f := &fake{
		t: t, boot: "b00000000001", now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), up: time.Hour,
		units: map[string]unit{}, procs: map[int]proc{}, ice: map[string]bool{}, noCond: map[string]bool{}, tied: map[string]bool{},
		needs: map[string][]string{}, systemd: 255, restart: map[string]time.Duration{serviceB: 15 * time.Second}, again: map[string]time.Duration{},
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
	// Both runners need what systemd has every service need, and the second also
	// a storage service, which needs a mount, which is bound to a disk.
	for name, needs := range map[string][]string{"sysinit.target": nil, "system.slice": {"-.slice"}, "-.slice": nil, "-.mount": {"system.slice"},
		storage: {"sysinit.target", "system.slice", "srv-data.mount"}, "srv-data.mount": {disk, "-.mount"}, disk: nil} {
		f.units[name], f.needs[name] = unit{Active: "active"}, needs
	}
	f.needs[serviceA] = []string{"system.slice", "sysinit.target", "-.mount"}
	f.needs[serviceB] = append([]string{storage}, f.needs[serviceA]...)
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

// begin is a start by systemd, whoever asked for it. The start condition comes
// first each time.
func (f *fake) begin(service string) {
	if f.hold && !f.noCond[service] {
		f.skipped++
		f.units[service] = unit{Active: "inactive", Sub: "dead", User: "runner"}
		return
	}
	f.supply(service)
	f.run(service)
}

// supply starts what a unit needs, and what that needs, if it is off.
func (f *fake) supply(name string) {
	seen := map[string]bool{name: true}
	for next := []string{name}; len(next) > 0; next = next[1:] {
		for _, n := range f.needs[next[0]] {
			if !seen[n] {
				seen[n], f.units[n] = true, unit{Active: "active"}
				next = append(next, n)
			}
		}
	}
}

// tick lets d pass. What systemd starts again by itself meanwhile, it starts.
func (f *fake) tick(d time.Duration) {
	f.now, f.up = f.now.Add(d), f.up+d
	for service, due := range f.again {
		if due <= f.up {
			delete(f.again, service)
			f.begin(service)
		}
	}
}

// run lets a runner service run.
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
	delete(f.again, service)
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

// reboot restarts the machine: what was in memory is gone, with all that is
// under /run, and systemd starts the runner services.
func (f *fake) reboot() {
	f.boot = fmt.Sprintf("b%011d", len(f.steps)+2)
	f.up, f.locked, f.hold = time.Minute, false, false
	f.now = f.now.Add(10 * time.Minute)
	f.timers, f.ice = map[string]timer{}, map[string]bool{}
	for _, s := range []string{serviceA, serviceB} {
		if _, ok := f.units[s]; ok {
			f.end(s)
			f.begin(s)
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
			f.tick(max(0, end-f.up)) // a try may have taken longer
			return
		}
		f.tick(max(0, f.timers[next].due-f.up))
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

// off fails the test unless both runners have ended and stay so.
func (f *fake) off(when string) {
	f.t.Helper()
	for _, p := range f.procs {
		if strings.HasPrefix(path.Base(p.Cgroup), runnerService) {
			f.t.Fatalf("%s: still there: %+v", when, p)
		}
	}
	for _, s := range []string{serviceA, serviceB} {
		if u := f.units[s]; u.Active != "inactive" || !f.hold || len(f.again) > 0 {
			f.t.Fatalf("%s: %s is %+v, hold %v, to be started again %v", when, s, u, f.hold, f.again)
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
	}
	for _, p := range f.procs {
		if strings.HasSuffix(p.Exe, "/Runner.Worker") {
			f.t.Fatalf("%s: a job is frozen", when)
		}
	}
}

// asleep fails the test unless neither runner can take a job: each is frozen and
// stopped, or has ended and is not started.
func (f *fake) asleep(when string) {
	f.t.Helper()
	for _, s := range []string{serviceA, serviceB} {
		if l := f.listener(s); f.awake(l) || l.PID == 0 && f.units[s].Active == "active" {
			f.t.Fatalf("%s: %s may work: %+v", when, s, f.units[s])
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
	f.tick(d)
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

func (f *fake) Version() (int, error) { return f.systemd, f.step("Version") }

func (f *fake) Units(listed ...string) (map[string]unit, error) {
	if err := f.step("Units"); err != nil {
		return nil, err
	}
	out := map[string]unit{}
	for name := range f.units {
		u := f.unit(name)
		if f.forgets && u.Active == "inactive" && !slices.Contains(listed, name) {
			u = unit{Active: "inactive"} // all that is known of it is that it is installed
		}
		if strings.HasSuffix(name, ".service") {
			out[name] = u
		}
	}
	return out, nil
}

func (f *fake) unit(name string) unit {
	u := f.units[name]
	u.Guarded, u.Tied, u.Needs = !f.noCond[name], f.tied[name], f.needs[name]
	return u
}

func (f *fake) Show(names ...string) (map[string]unit, error) {
	if err := f.step("Show"); err != nil {
		return nil, err
	}
	out := map[string]unit{}
	for _, name := range names {
		if _, ok := f.units[name]; ok {
			out[name] = f.unit(name)
		}
	}
	return out, nil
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

func (f *fake) Alive(cgroup string) (bool, error) {
	if err := f.step("Alive"); err != nil {
		return false, err
	}
	return slices.ContainsFunc(slices.Collect(maps.Values(f.procs)), func(p proc) bool { return p.Cgroup == cgroup && !p.Dead }), nil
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

// Kill ends what is in the cgroup, frozen or not. systemd takes note, and may
// mean to start the service again later.
func (f *fake) Kill(cgroup string) error {
	if err := f.step("Kill"); err != nil {
		return err
	}
	service := path.Base(cgroup)
	if !f.hold {
		f.t.Fatalf("%s is ended while systemd would start it again", service)
	}
	left := false
	for pid, p := range f.procs {
		if p.Cgroup != cgroup {
			continue
		}
		if !f.meddled && (!f.ice[cgroup] || strings.HasSuffix(p.Exe, "/Runner.Worker")) {
			f.t.Fatalf("%+v is ended, frozen %v", p, f.ice[cgroup])
		}
		if left = service == f.tough; !left {
			delete(f.procs, pid)
		}
	}
	u := f.units[service]
	switch after, ok := f.restart[service]; {
	case left:
		u.Active, u.Sub = "deactivating", "final-sigkill"
	case ok:
		delete(f.ice, cgroup)
		f.again[service] = f.up + after
		u = unit{Active: "activating", Sub: "auto-restart", User: u.User}
	default:
		delete(f.ice, cgroup)
		u = unit{Active: "failed", Sub: "failed", User: u.User}
	}
	f.units[service] = u
	return nil
}

func (f *fake) Off(service string) error {
	if err := f.step("Off"); err != nil {
		return err
	}
	if _, ok := f.units[service]; !ok {
		return errors.New("no such unit")
	}
	for _, p := range f.procs {
		if path.Base(p.Cgroup) == service && !p.Dead {
			f.t.Fatalf("a stop wakes %+v", p)
		}
	}
	f.end(service)
	return nil
}

// Start is no error either when the condition has kept the service back.
func (f *fake) Start(service string) error {
	if err := f.step("Start"); err != nil {
		return err
	}
	f.started = append(f.started, service)
	switch u, ok := f.units[service]; {
	case !ok:
		return errors.New("no such unit")
	case u.Active == "deactivating":
		return errors.New("no answer in time")
	case u.Active != "active":
		delete(f.again, service)
		f.begin(service)
	}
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
	if err := f.step("Hold"); err != nil {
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
