package burst_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

const jitSecret = "fake-jit-config"

var errDown = errors.New("connection reset")

// world is a simulated cloud and GitHub, and the clock. A hook runs inside a
// call, where another part of the server can act at the same moment.
type world struct {
	t     *testing.T
	st    *store.Store
	e     *burst.Engine
	ctl   burst.Control
	clock time.Time

	vms        map[string]burst.VM
	createErr  error
	createLost bool // the create works and its answer is lost
	cloudDown  bool
	deleteErr  error
	getVMErr   error // only the read of one VM
	stuck      bool  // a delete is accepted and nothing happens
	hideVMs    bool  // the list lags; Get does not
	onCreate   func()
	onListVMs  func()            // after the list was made
	parts      map[string]string // leftover network parts and disks, and the VM each was made for
	sweepErr   error
	partErr    error  // with what was found: one part could not be deleted
	partsStuck bool   // a part's delete is accepted and nothing happens
	hangDelete bool   // a VM's delete is never answered
	deleteLost bool   // a VM's delete works and its answer is lost
	onSweep    func() // after its lists were made
	onDelete   func() // before a VM or a runner is deleted

	runners     map[int64]burst.Runner
	nextID      int64
	registerErr error
	registered  bool // with registerErr: GitHub made the runner all the same
	githubDown  bool
	reserve     bool           // GitHub's count is down to the reserve; requests still work
	getErr      error          // only the read of one runner
	dropErr     error          // only the delete of a runner
	dropLost    bool           // a runner's delete works and its answer is lost
	ghosts      []burst.Runner // the list lags: it still names these, by acme
	countErr    error          // GitHub's count can't be read
	noAccess    bool           // the token lost its access: every read is a 404
	hideRunners bool           // the list lags; Get does not
	groupErr    error          // the check of the runner group refuses
	groupChecks int
	freeDelete  bool // deletes work even while busy, unlike GitHub's
	onRegister  func()
	onGet       func(id int64)
	orgOf       map[int64]string // a runner's organization, when it is not acme
	orgDown     string           // the one organization whose list fails
	onListOrg   func(org string) // after the list was made

	calls []string // everything that changes something, in order
}

// deleteAll is both halves of Delete all.
func (w *world) deleteAll(by string) error {
	rows, err := w.e.EndAll(w.t.Context(), by)
	return errors.Join(err, w.e.DeleteEnded(w.t.Context(), rows))
}

func newWorld(t *testing.T) *world {
	t.Helper()
	st, err := store.Open(store.Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w := &world{t: t, st: st, vms: map[string]burst.VM{}, runners: map[int64]burst.Runner{}, nextID: 100, parts: map[string]string{}, orgOf: map[int64]string{},
		clock: time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC), ctl: burst.Control{On: true, IdleTimeout: 10 * time.Minute, MaxVMs: 10, MaxVMHoursPerDay: 100, MaxUSDPerDay: 100}}
	st.Clock = func() time.Time { return w.clock }
	w.restart()
	return w
}

// restart is a new process on the same database.
func (w *world) restart() {
	w.e = &burst.Engine{Ledger: w.st, Cloud: cloud{w}, Runners: github{w}, Install: "0123456789",
		Now:     func() time.Time { return w.clock },
		Control: func(context.Context) (burst.Control, error) { return w.ctl, nil }, CheckGroup: w.checkGroup}
}

func (w *world) did(format string, a ...any) { w.calls = append(w.calls, fmt.Sprintf(format, a...)) }

// groupID is what the check of the runner group before a start returns.
const groupID = 7

func (w *world) checkGroup(ctx context.Context, spec burst.StartSpec) (int64, error) {
	w.groupChecks++
	if len(spec.PoolRepos) == 0 {
		w.t.Error("the group was checked without the pool's repositories")
	}
	if err := w.bounded(ctx); err != nil {
		return 0, err
	}
	if w.groupErr != nil {
		return 0, w.groupErr
	}
	return groupID, nil
}

func (w *world) start() (burst.Row, error) {
	return w.e.Start(w.t.Context(), burst.StartSpec{Org: "acme", Repo: "acme/web", Group: "ci", PoolRepos: []string{"acme/web"}, Labels: []string{"linux", "big"}, Size: "size-1", Lifetime: 3 * time.Hour, USDPerHour: 0.5})
}

// pause is a pause that something else caused.
func (w *world) pause() {
	if err := w.st.PauseBurst(w.t.Context(), burst.Pause{At: w.clock, Reason: burst.PauseQuota}); err != nil {
		w.t.Error(err)
	}
}

func (w *world) mustStart() burst.Row {
	w.t.Helper()
	r, err := w.start()
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

// pass advances the clock and runs one pass, whose error is the test's to
// expect.
func (w *world) pass(d time.Duration) error {
	w.clock = w.clock.Add(d)
	return w.e.Pass(w.t.Context())
}

func (w *world) mustPass(d time.Duration) {
	w.t.Helper()
	if err := w.pass(d); err != nil {
		w.t.Fatal(err)
	}
}

// row is the only VM's row, deleted or not.
func (w *world) row() burst.Row {
	w.t.Helper()
	live, err := w.st.LiveBurstVMs(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	if len(live) == 1 {
		return live[0]
	}
	var r burst.Row
	var state string
	if err := w.st.DB.QueryRow(`SELECT id, state, end_reason, ran_job FROM burst_vms ORDER BY created_at DESC, id LIMIT 1`).Scan(&r.ID, &state, &r.EndReason, &r.RanJob); err != nil {
		w.t.Fatal(err)
	}
	r.State = burst.State(state)
	return r
}

func (w *world) want(state burst.State, reason string) {
	w.t.Helper()
	if r := w.row(); r.State != state || r.EndReason != reason {
		w.t.Fatalf("row is %s (%q), want %s (%q); calls %v", r.State, r.EndReason, state, reason, w.calls)
	}
}

// clean: nothing is left that costs money or could take a job.
func (w *world) clean() {
	w.t.Helper()
	if len(w.vms) != 0 || len(w.runners) != 0 {
		w.t.Fatalf("left behind: VMs %v, runners %v; calls %v", w.vms, w.runners, w.calls)
	}
}

func (w *world) runner(online, busy bool) {
	for id, r := range w.runners {
		r.Online, r.Busy = online, busy
		w.runners[id] = r
	}
}

// jobDone: GitHub removes a single-use runner after its job.
func (w *world) jobDone() { clear(w.runners) }

type cloud struct{ w *world }

func (c cloud) down() error {
	if c.w.cloudDown {
		return &burst.CloudError{Code: burst.CloudUnavailable}
	}
	return nil
}

// bounded: the engine gives every outside call a deadline, well before a row
// is settled without its answer.
func (w *world) bounded(ctx context.Context) error {
	w.t.Helper()
	if d, ok := ctx.Deadline(); !ok || time.Until(d) > 5*time.Minute {
		w.t.Error("an outside call has no deadline, or a long one")
	}
	return ctx.Err() // no client sends anything after that
}

func (c cloud) Create(ctx context.Context, vm burst.VMSpec) error {
	if err := c.w.bounded(ctx); err != nil {
		return err
	}
	c.w.did("create")
	if got := vm.JITConfig.Reveal(); got != jitSecret {
		c.w.t.Errorf("the VM got the config %q", got)
	}
	if c.w.onCreate != nil {
		c.w.onCreate()
	}
	if c.w.createErr != nil && !c.w.createLost {
		return c.w.createErr
	}
	c.w.vms[vm.Name] = burst.VM{Name: vm.Name, State: burst.VMRunning, Expires: vm.Expires}
	return c.w.createErr
}

func (c cloud) Get(ctx context.Context, name string) (burst.VM, error) {
	if err := c.w.bounded(ctx); err != nil {
		return burst.VM{}, err
	}
	if c.w.getVMErr != nil {
		return burst.VM{}, c.w.getVMErr
	}
	if err := c.down(); err != nil {
		return burst.VM{}, err
	}
	vm, ok := c.w.vms[name]
	if !ok {
		return burst.VM{}, &burst.CloudError{Code: burst.CloudNotFound, Definite: true}
	}
	return vm, nil
}

func (c cloud) Delete(ctx context.Context, name string) error {
	if err := c.w.bounded(ctx); err != nil {
		return err
	}
	if c.w.onDelete != nil {
		c.w.onDelete()
	}
	c.w.did("delete vm")
	if err := c.down(); err != nil {
		return err
	}
	if c.w.hangDelete {
		<-ctx.Done()
		return ctx.Err()
	}
	if c.w.deleteErr == nil && !c.w.stuck {
		delete(c.w.vms, name)
	}
	if c.w.deleteLost {
		return &burst.CloudError{Code: burst.CloudUnavailable}
	}
	return c.w.deleteErr
}

func (c cloud) List(ctx context.Context) ([]burst.VM, error) {
	if err := c.w.bounded(ctx); err != nil {
		return nil, err
	}
	if err := c.down(); err != nil {
		return nil, err
	}
	var out []burst.VM
	for _, vm := range c.w.vms {
		if !c.w.hideVMs {
			out = append(out, vm)
		}
	}
	if c.w.onListVMs != nil {
		c.w.onListVMs()
	}
	return out, nil
}

// Sweep lists first and asks for the live rows after, as the interface says.
func (c cloud) Sweep(ctx context.Context, live func(context.Context) (map[string]bool, error)) ([]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if d, ok := ctx.Deadline(); !ok || time.Until(d) < 5*time.Minute || time.Until(d) > time.Hour {
		c.w.t.Error("a sweep has no deadline, or that of a single call")
	}
	if c.w.sweepErr != nil {
		return nil, false, c.w.sweepErr
	}
	found := maps.Clone(c.w.parts)
	if c.w.onSweep != nil {
		c.w.onSweep()
	}
	alive, err := live(ctx)
	if err != nil {
		return nil, false, &burst.CloudError{Code: burst.CloudUnavailable}
	}
	var left []string
	for part, vm := range found {
		if alive[vm] {
			continue
		}
		left = append(left, part)
		if !c.w.partsStuck {
			delete(c.w.parts, part)
		}
	}
	return left, true, c.w.partErr
}
func (c cloud) Check(context.Context) error { return c.down() }

type github struct{ w *world }

func (g github) MayStart(ctx context.Context, org string) error {
	if org != "acme" {
		g.w.t.Errorf("asked for the count of %q", org)
	}
	if err := g.w.bounded(ctx); err != nil {
		return err
	}
	if g.w.reserve {
		return burst.ErrGitHubReserve
	}
	return g.w.countErr
}

func (g github) Register(ctx context.Context, spec burst.RunnerSpec) (int64, string, error) {
	if err := g.w.bounded(ctx); err != nil {
		return 0, "", err
	}
	g.w.did("register")
	if spec.GroupID != groupID {
		g.w.t.Errorf("registered in group %d, not in the one that was checked", spec.GroupID)
	}
	if g.w.onRegister != nil {
		g.w.onRegister()
	}
	if g.w.registerErr != nil && !g.w.registered {
		return 0, "", g.w.registerErr
	}
	g.w.nextID++
	g.w.runners[g.w.nextID] = burst.Runner{ID: g.w.nextID, Name: spec.Name}
	if g.w.registerErr != nil {
		return 0, "", g.w.registerErr
	}
	return g.w.nextID, jitSecret, nil
}

func (g github) List(ctx context.Context, org string) ([]burst.Runner, error) {
	if err := g.w.bounded(ctx); err != nil {
		return nil, err
	}
	if g.w.githubDown || g.w.noAccess || g.w.orgDown == org {
		return nil, errDown
	}
	var out []burst.Runner
	for id, r := range g.w.runners {
		if !g.w.hideRunners && cmp.Or(g.w.orgOf[id], "acme") == org {
			out = append(out, r)
		}
	}
	if org == "acme" {
		out = append(out, g.w.ghosts...)
	}
	if g.w.onListOrg != nil {
		g.w.onListOrg(org)
	}
	return out, nil
}

func (g github) Get(ctx context.Context, org string, id int64) (burst.Runner, error) {
	if err := g.w.bounded(ctx); err != nil {
		return burst.Runner{}, err
	}
	if g.w.getErr != nil {
		return burst.Runner{}, g.w.getErr
	}
	if g.w.onGet != nil {
		g.w.onGet(id)
	}
	if g.w.githubDown {
		return burst.Runner{}, errDown
	}
	r, ok := g.w.runners[id]
	if !ok || g.w.noAccess || cmp.Or(g.w.orgOf[id], "acme") != org {
		return burst.Runner{}, burst.ErrRunnerNotFound
	}
	return r, nil
}

func (g github) Delete(ctx context.Context, _ string, id int64) error {
	if err := g.w.bounded(ctx); err != nil {
		return err
	}
	if g.w.dropErr != nil {
		return g.w.dropErr
	}
	if g.w.onDelete != nil {
		g.w.onDelete()
	}
	g.w.did("delete runner")
	r, ok := g.w.runners[id]
	switch {
	case g.w.githubDown:
		return errDown
	case !ok:
		return burst.ErrRunnerNotFound
	case r.Busy && !g.w.freeDelete:
		return burst.ErrRunnerBusy
	}
	delete(g.w.runners, id)
	if g.w.dropLost {
		return errDown
	}
	return nil
}

const minute = time.Minute

// One job: the whole life, with the runner idle in between or not.
func TestLifeOfOneJob(t *testing.T) {
	for _, seenIdle := range []bool{true, false} {
		w := newWorld(t)
		r := w.mustStart()
		w.want(burst.Booting, "")
		if !strings.HasPrefix(r.Name, "asb-0123456789-") || r.RunnerID == 0 || r.CreatingAt.IsZero() || !r.ExpiresAt.Equal(w.clock.Add(3*time.Hour)) || !w.vms[r.Name].Expires.Equal(r.ExpiresAt) {
			t.Fatalf("row %+v, VM %+v", r, w.vms[r.Name])
		}
		w.mustPass(minute)
		w.want(burst.Booting, "")
		if seenIdle {
			w.runner(true, false)
			w.mustPass(minute)
			w.want(burst.Idle, "")
		}
		w.runner(true, true)
		w.mustPass(minute)
		w.want(burst.Busy, "")
		w.mustPass(2 * time.Hour)
		w.want(burst.Busy, "")
		w.jobDone()
		w.mustPass(minute)
		w.want(burst.Deleting, burst.EndDone)
		w.mustPass(minute)
		w.want(burst.Deleted, burst.EndDone)
		if !w.row().RanJob {
			t.Error("the job was not recorded")
		}
		w.clean()
		if got := strings.Join(w.calls, ", "); got != "register, create, delete vm" {
			t.Errorf("calls: %s", got)
		}
	}
}

// No start while burst is off or paused.
func TestStartNeedsOn(t *testing.T) {
	for name, stop := range map[string]func(*world){"off": func(w *world) { w.ctl.On = false }, "paused": (*world).pause} {
		w := newWorld(t)
		stop(w)
		if _, err := w.start(); !errors.Is(err, burst.ErrNotStarted) || len(w.calls) != 0 {
			t.Errorf("%s: %v, calls %v", name, err, w.calls)
		}
	}
}

// A start that fails at any point, or whose answer is lost, ends with nothing
// left behind and never creates twice.
func TestStartFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(*world)
		reason string
		waits  bool // for 10 minutes, because the VM may still turn up
	}{
		{name: "GitHub refuses", set: func(w *world) { w.registerErr = burst.ErrRunnerRefused }, reason: burst.EndRegisterRefused},
		{name: "GitHub does not answer", set: func(w *world) { w.registerErr = errDown }, reason: burst.EndRegisterFailed},
		{name: "GitHub's answer is lost", set: func(w *world) { w.registerErr, w.registered = errDown, true }, reason: burst.EndRegisterFailed},
		{name: "no quota", set: func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudQuota, Definite: true} }, reason: "cloud_quota"},
		{name: "credential refused", set: func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudCredential, Definite: true} }, reason: "cloud_credential"},
		{name: "the cloud does not answer", set: func(w *world) { w.createErr = &burst.CloudError{Code: burst.CloudUnavailable} }, reason: burst.EndCreateTimeout, waits: true},
	} {
		w := newWorld(t)
		tc.set(w)
		if _, err := w.start(); err == nil || strings.Contains(err.Error(), jitSecret) {
			t.Fatalf("%s: error %v", tc.name, err)
		}
		if tc.waits {
			w.mustPass(9 * minute)
			w.want(burst.Creating, "")
			w.mustPass(minute)
		} else {
			w.mustPass(minute)
		}
		w.mustPass(minute)
		w.want(burst.Deleted, tc.reason)
		// The reaper removes the runner of a VM the cloud refused.
		if w.createErr != nil && !tc.waits {
			w.jobDone()
		}
		w.clean()
		if n := strings.Count(strings.Join(w.calls, ","), "create"); n > 1 {
			t.Errorf("%s: %d creates", tc.name, n)
		}
	}
}

// A create that worked but whose answer was lost is found by name.
func TestCreateAnswerLost(t *testing.T) {
	w := newWorld(t)
	w.createErr, w.createLost, w.hideVMs = &burst.CloudError{Code: burst.CloudUnavailable}, true, true
	if _, err := w.start(); err == nil {
		t.Fatal("no error")
	}
	w.want(burst.Creating, "")
	w.mustPass(minute)
	w.want(burst.Booting, "")
	w.runner(true, true)
	w.mustPass(minute)
	w.want(burst.Busy, "")
}

// A restart in every state: the new process finishes what it finds.
func TestRestart(t *testing.T) {
	t.Run("planned", func(t *testing.T) {
		w := newWorld(t)
		w.onRegister = func() {
			w.restart() // the old process never hears the answer
			w.mustPass(0)
			w.want(burst.Deleting, burst.EndRestart)
		}
		_, _ = w.start()
		w.mustPass(minute)
		w.want(burst.Deleted, burst.EndRestart)
		w.clean()
	})
	t.Run("creating, the VM came", func(t *testing.T) {
		w := newWorld(t)
		w.createErr, w.createLost = errDown, true
		_, _ = w.start()
		w.restart()
		w.mustPass(minute)
		w.want(burst.Booting, "")
	})
	t.Run("creating, no VM came", func(t *testing.T) {
		w := newWorld(t)
		w.createErr = errDown
		_, _ = w.start()
		w.restart()
		w.mustPass(10 * minute)
		w.mustPass(minute)
		w.want(burst.Deleted, burst.EndCreateTimeout)
		w.clean()
	})
	for _, tc := range []struct {
		state        burst.State
		online, busy bool
	}{{burst.Booting, false, false}, {burst.Idle, true, false}, {burst.Busy, true, true}} {
		t.Run(string(tc.state), func(t *testing.T) {
			w := newWorld(t)
			w.mustStart()
			w.runner(tc.online, tc.busy)
			w.mustPass(minute)
			w.restart()
			w.mustPass(minute)
			w.want(tc.state, "")
		})
	}
	t.Run("deleting", func(t *testing.T) {
		w := newWorld(t)
		w.mustStart()
		w.stuck = true
		w.jobDone()
		w.mustPass(minute)
		w.restart()
		w.mustPass(minute)
		w.want(burst.Deleting, burst.EndRunnerGone)
		w.stuck = false
		w.mustPass(minute)
		w.mustPass(minute)
		w.want(burst.Deleted, burst.EndRunnerGone)
		w.clean()
	})
}

// A setting that can't be read right before the create stops the start, even
// when what came with the error says on.
func TestUnreadableSettingBeforeTheCreate(t *testing.T) {
	w := newWorld(t)
	read := w.e.Control
	w.onRegister = func() {
		w.e.Control = func(context.Context) (burst.Control, error) { return w.ctl, errDown }
	}
	if _, err := w.start(); !errors.Is(err, burst.ErrNotStarted) || !errors.Is(err, errDown) {
		t.Fatalf("error %v", err)
	}
	w.e.Control = read
	w.mustPass(minute)
	w.mustPass(minute)
	w.clean()
	equal(t, "calls", w.calls, "register", "delete runner")
	equal(t, "audit rows", w.audit(), started, "server burst_vm_deleted restart (no VM)")
}

// Turned off, paused or deleted while GitHub or the cloud answers.
func TestChangedDuringStart(t *testing.T) {
	stop := map[string]func(*world){
		"off":        func(w *world) { w.ctl.On = false },
		"paused":     (*world).pause,
		"off, seen":  func(w *world) { w.ctl.On = false; w.mustPass(0) },
		"delete all": func(w *world) { _ = w.deleteAll("dashboard") },
	}
	for name, change := range stop {
		t.Run("registering, "+name, func(t *testing.T) {
			w := newWorld(t)
			w.onRegister = func() { change(w) }
			if _, err := w.start(); !errors.Is(err, burst.ErrNotStarted) {
				t.Fatalf("error %v", err)
			}
			w.mustPass(minute)
			w.mustPass(minute)
			if r := w.row(); r.State != burst.Deleted {
				t.Fatalf("row %+v", r)
			}
			w.clean()
			if strings.Contains(strings.Join(w.calls, ","), "create") {
				t.Errorf("a VM was asked for: %v", w.calls)
			}
		})
		t.Run("creating, "+name, func(t *testing.T) {
			w := newWorld(t)
			w.onCreate = func() { change(w) }
			_, _ = w.start()
			w.mustPass(minute)
			if name == "paused" { // a pause leaves what exists
				w.want(burst.Booting, "")
				return
			}
			w.mustPass(minute)
			if len(w.vms) != 0 {
				t.Fatalf("a VM is left: %v", w.calls)
			}
			w.mustPass(10 * minute) // the late create would have shown by now
			w.mustPass(minute)
			if r := w.row(); r.State != burst.Deleted {
				t.Fatalf("row %+v", r)
			}
		})
	}
}

// A pass that read the rows before a start went on does not take the runner
// the new VM needs.
func TestPassBehindAStart(t *testing.T) {
	w := newWorld(t)
	rows := make(chan []burst.Row, 1)
	w.onRegister = func() {
		r, err := w.st.LiveBurstVMs(t.Context())
		if err != nil {
			t.Error(err)
		}
		rows <- r
	}
	w.mustStart()
	w.e.Ledger = staleLedger{w.st, <-rows}
	w.mustPass(minute)
	w.want(burst.Booting, "")
	if len(w.runners) != 1 {
		t.Fatalf("the runner was deleted: %v", w.calls)
	}
}

type staleLedger struct {
	*store.Store
	rows []burst.Row
}

func (l staleLedger) LiveBurstVMs(context.Context) ([]burst.Row, error) { return l.rows, nil }

// Turning burst off removes every VM without a job and lets a busy one
// finish; Delete all removes both.
func TestOffAndDeleteAll(t *testing.T) {
	for _, tc := range []struct {
		name         string
		online, busy bool
		off, all     bool // the VM is removed by turning off, by Delete all
	}{{"booting", false, false, true, true}, {"idle", true, false, true, true}, {"busy", true, true, false, true}} {
		w := newWorld(t)
		w.mustStart()
		w.runner(tc.online, tc.busy)
		w.mustPass(minute)
		w.ctl.On = false
		w.mustPass(minute)
		if removed := len(w.vms) == 0; removed != tc.off {
			t.Errorf("%s, off: removed %v", tc.name, removed)
		}
		w = newWorld(t)
		w.mustStart()
		w.runner(tc.online, tc.busy)
		w.mustPass(minute)
		if err := w.deleteAll("dashboard"); err != nil {
			t.Fatal(err)
		}
		if removed := len(w.vms) == 0; removed != tc.all {
			t.Errorf("%s, Delete all: removed %v", tc.name, removed)
		}
		w.want(burst.Deleting, burst.EndDeleteAll)
	}
}

// Delete all reaches every VM even when the cloud fails, and passes repeat it.
func TestDeleteAllDuringAnOutage(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	w.mustStart()
	w.cloudDown = true
	if err := w.deleteAll("dashboard"); burst.CloudCode(err) != burst.CloudUnavailable {
		t.Fatalf("error %v", err)
	}
	rows, err := w.st.LiveBurstVMs(t.Context())
	if err != nil || len(rows) != 2 || rows[0].State != burst.Deleting || rows[1].State != burst.Deleting {
		t.Fatalf("%+v, %v", rows, err)
	}
	if w.pass(minute) == nil {
		t.Error("a pass that could not read the cloud says nothing")
	}
	w.cloudDown = false
	w.mustPass(minute)
	if len(w.vms) != 0 {
		t.Fatalf("left: %v", w.vms)
	}
}

// Delete all reads again what moved while it worked: no VM is skipped.
func TestDeleteAllBehindAPass(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	old, err := w.st.LiveBurstVMs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w.runner(true, false)
	w.mustPass(minute)
	w.want(burst.Idle, "")
	w.e.Ledger = &staleOnce{w.st, old}
	if err := w.deleteAll("dashboard"); err != nil {
		t.Fatal(err)
	}
	w.want(burst.Deleting, burst.EndDeleteAll)
	if len(w.vms) != 0 {
		t.Fatal("the VM is left")
	}
}

type staleOnce struct {
	*store.Store
	rows []burst.Row
}

func (l *staleOnce) LiveBurstVMs(ctx context.Context) ([]burst.Row, error) {
	if rows := l.rows; rows != nil {
		l.rows = nil
		return rows, nil
	}
	return l.Store.LiveBurstVMs(ctx)
}

// A runner that takes a job between the pass's read and its delete keeps its
// VM, whether the last read or only GitHub's refusal shows it.
func TestJobJustBeforeDelete(t *testing.T) {
	for _, late := range []bool{false, true} {
		w := newWorld(t)
		w.mustStart()
		w.runner(true, false)
		w.mustPass(minute)
		w.want(burst.Idle, "")
		w.freeDelete = !late // then only the read can save the job
		w.onGet = func(int64) {
			if !late {
				w.runner(true, true)
			}
		}
		if late { // busy only once the read has answered
			w.e.Runners = busyOnDelete{github{w}}
		}
		w.mustPass(10 * minute)
		if len(w.vms) != 1 || len(w.runners) != 1 {
			t.Fatalf("late %v: the job was killed: %v", late, w.calls)
		}
		if !late {
			w.want(burst.Busy, "") // the read that saved it is written down
		}
		w.mustPass(minute)
		w.want(burst.Busy, "")
	}
}

type busyOnDelete struct{ github }

func (g busyOnDelete) Delete(ctx context.Context, org string, id int64) error {
	g.w.runner(true, true)
	return g.github.Delete(ctx, org, id)
}

// While GitHub can't be read, a VM that exists moves only at its end time,
// however long it lasts.
func TestOutages(t *testing.T) {
	for name, set := range map[string]func(*world, bool){
		"GitHub is down":            func(w *world, v bool) { w.githubDown = v },
		"the token lost its access": func(w *world, v bool) { w.noAccess = v },
		"both are down":             func(w *world, v bool) { w.githubDown, w.cloudDown = v, v },
	} {
		for _, st := range []struct {
			state        burst.State
			online, busy bool
		}{{burst.Booting, false, false}, {burst.Idle, true, false}, {burst.Busy, true, true}} {
			w := newWorld(t)
			w.mustStart()
			w.runner(st.online, st.busy)
			w.mustPass(minute)
			set(w, true)
			for range 5 {
				if w.pass(20*minute) == nil {
					t.Errorf("%s, %s: the pass says nothing", name, st.state)
				}
			}
			w.want(st.state, "")
			_ = w.pass(2 * time.Hour)
			w.want(burst.Deleting, burst.EndExpired)
			set(w, false)
			w.mustPass(minute)
			w.mustPass(minute)
			w.want(burst.Deleted, burst.EndExpired)
			if len(w.vms) != 0 {
				t.Errorf("%s, %s: a VM is left", name, st.state)
			}
		}
	}
}

// At GitHub's reserve no VM starts, and every clean-up goes on.
func TestGitHubReserve(t *testing.T) {
	t.Run("no start", func(t *testing.T) {
		w := newWorld(t)
		w.reserve = true
		_, err := w.start()
		if !errors.Is(err, burst.ErrGitHubReserve) || !errors.Is(err, burst.ErrNotStarted) {
			t.Fatalf("error %v", err)
		}
		if rows, err := w.st.LiveBurstVMs(t.Context()); err != nil || len(rows) != 0 || len(w.calls) != 0 {
			t.Fatalf("rows %v, %v, calls %v", rows, err, w.calls)
		}
	})
	t.Run("no start when the count is not known", func(t *testing.T) {
		w := newWorld(t)
		w.countErr = errDown
		if _, err := w.start(); !errors.Is(err, burst.ErrNotStarted) || len(w.calls) != 0 {
			t.Fatalf("error %v, calls %v", err, w.calls)
		}
	})
	t.Run("a start under way is finished", func(t *testing.T) {
		w := newWorld(t)
		w.onRegister = func() { w.reserve = true }
		w.mustStart()
		w.want(burst.Booting, "")
	})
	for _, tc := range []struct {
		name   string
		online bool
		end    func(*world)
		wait   time.Duration
		reason string
	}{
		{"never online", false, func(*world) {}, 10 * minute, burst.EndBootTimeout},
		{"idle", true, func(*world) {}, 10 * minute, burst.EndIdle},
		{"job done", true, func(w *world) { w.runner(true, true); w.mustPass(minute); w.jobDone() }, minute, burst.EndDone},
		{"turned off", true, func(w *world) { w.ctl.On = false }, minute, burst.EndCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.mustStart()
			w.runner(tc.online, false)
			w.mustPass(minute)
			w.reserve = true
			tc.end(w)
			w.mustPass(tc.wait)
			w.mustPass(minute)
			w.want(burst.Deleted, tc.reason)
			w.clean()
		})
	}
	// With nothing left at all, what needs no GitHub answer still works
	// (TestOutages has the end time).
	t.Run("used up, Delete all", func(t *testing.T) {
		w := newWorld(t)
		w.mustStart()
		w.runner(true, true)
		w.mustPass(minute)
		w.reserve, w.githubDown = true, true
		if err := w.deleteAll("dashboard"); err != nil || len(w.vms) != 0 {
			t.Fatalf("%v, VMs %v", err, w.vms)
		}
		w.mustPass(minute)
		w.want(burst.Deleted, burst.EndDeleteAll)
	})
}

// While only the cloud can't be read, GitHub still answers: a busy VM stays,
// the others time out, and their VMs go when the cloud is back.
func TestCloudOutage(t *testing.T) {
	for _, tc := range []struct {
		state        burst.State
		online, busy bool
		then         burst.State
		reason       string
	}{
		{burst.Booting, false, false, burst.Deleting, burst.EndBootTimeout},
		{burst.Idle, true, false, burst.Deleting, burst.EndIdle},
		{burst.Busy, true, true, burst.Busy, ""},
	} {
		w := newWorld(t)
		w.mustStart()
		w.runner(tc.online, tc.busy)
		w.mustPass(minute)
		w.want(tc.state, "")
		w.cloudDown = true
		for range 5 {
			if w.pass(20*minute) == nil {
				t.Errorf("%s: the pass says nothing", tc.state)
			}
		}
		w.want(tc.then, tc.reason)
		if len(w.vms) != 1 {
			t.Fatalf("%s: VMs %v", tc.state, w.vms)
		}
		w.cloudDown = false
		w.mustPass(minute)
		w.mustPass(minute)
		if tc.then == burst.Busy {
			w.want(burst.Busy, "")
			continue
		}
		w.want(burst.Deleted, tc.reason)
		w.clean()
	}
}

// The list works and one read or delete by itself fails: that is no answer,
// so the VM and its job stay, and the next pass that gets one goes on.
func TestOneCallFails(t *testing.T) {
	down := &burst.CloudError{Code: burst.CloudUnavailable}
	for _, tc := range []struct {
		name string
		busy bool // else idle, and past its idle time
		set  func(*world, bool)
	}{
		{"the read of a VM the list lacks", true, func(w *world, v bool) { w.hideVMs, w.getVMErr = v, when(v, down) }},
		{"the read of a runner the list lacks", true, func(w *world, v bool) { w.hideRunners, w.getErr = v, when(v, errDown) }},
		{"the read just before a runner's delete", false, func(w *world, v bool) { w.getErr = when(v, errDown) }},
		{"the delete of a runner", false, func(w *world, v bool) { w.dropErr = when(v, errDown) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.mustStart()
			w.runner(true, tc.busy)
			w.mustPass(minute)
			state := w.row().State
			tc.set(w, true)
			for range 3 {
				if w.pass(10*minute) == nil {
					t.Error("the pass says nothing")
				}
				w.want(state, "")
			}
			if len(w.vms) != 1 || len(w.runners) != 1 {
				t.Fatalf("deleted without an answer: %v", w.calls)
			}
			tc.set(w, false)
			w.mustPass(minute)
			if tc.busy {
				w.want(burst.Busy, "")
				return
			}
			w.mustPass(minute)
			w.want(burst.Deleted, burst.EndIdle)
			w.clean()
		})
	}
}

func when(v bool, err error) error {
	if v {
		return err
	}
	return nil
}

// A create that is answered after its row ended: the start says so, and the
// VM goes at once, because a deleted row is in no later pass.
func TestCreateAnswersTooLate(t *testing.T) {
	for _, settled := range []bool{false, true} {
		w := newWorld(t)
		w.onCreate = func() {
			if err := w.deleteAll("dashboard"); err != nil {
				t.Error(err)
			}
			if settled {
				w.mustPass(11 * minute)
				w.want(burst.Deleted, burst.EndDeleteAll)
			}
		}
		r, err := w.start()
		if !errors.Is(err, burst.ErrNotStarted) || r.State == burst.Booting {
			t.Errorf("settled %v: %s, %v", settled, r.State, err)
		}
		if len(w.vms) != 0 {
			t.Errorf("settled %v: a VM is left: %v", settled, w.calls)
		}
	}
	// Refused, and its row deleted by then: Start says deleted too.
	for want, wait := range map[burst.State]time.Duration{burst.Deleting: 0, burst.Deleted: 11 * minute} {
		w := newWorld(t)
		w.createErr = &burst.CloudError{Code: burst.CloudQuota, Definite: true}
		w.onCreate = func() {
			if err := w.deleteAll("dashboard"); err != nil {
				t.Error(err)
			}
			if wait > 0 {
				w.mustPass(wait)
			}
			w.want(want, burst.EndDeleteAll)
		}
		if r, err := w.start(); r.State != want || burst.CloudCode(err) != burst.CloudQuota {
			t.Errorf("start says %s, %v, want %s", r.State, err, want)
		}
	}
	// A pass that only saw the VM first is no reason to end it.
	w := newWorld(t)
	w.e.Cloud = seenFirst{cloud{w}}
	if r, err := w.start(); err != nil || r.State != burst.Booting || len(w.vms) != 1 {
		t.Errorf("%s, %v, VMs %v", r.State, err, w.vms)
	}
	w.want(burst.Booting, "")
}

type seenFirst struct{ cloud }

func (c seenFirst) Create(ctx context.Context, vm burst.VMSpec) error {
	err := c.cloud.Create(ctx, vm)
	c.w.mustPass(0)
	return err
}

// What the server stops in the middle of is still written down.
func TestStopDuringStart(t *testing.T) {
	w := newWorld(t)
	ctx, stop := context.WithCancel(t.Context())
	w.onCreate = stop
	r, err := w.e.Start(ctx, burst.StartSpec{Org: "acme", Repo: "acme/web", Group: "ci", PoolRepos: []string{"acme/web"}, Labels: []string{"linux"}, Lifetime: time.Hour, USDPerHour: 0.5})
	if err != nil || r.State != burst.Booting {
		t.Fatalf("%s, %v", r.State, err)
	}
	w.want(burst.Booting, "")
}

// A Resume between the two halves of Delete all stays.
func TestResumeBeforeTheDeletes(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	rows, err := w.e.EndAll(t.Context(), "dashboard")
	if err != nil {
		t.Fatal(err)
	}
	w.wantPaused(burst.PauseDeleteAll)
	w.resume()
	if err := w.e.DeleteEnded(t.Context(), rows); err != nil || len(w.vms) != 0 {
		t.Errorf("%v, %d VMs left", err, len(w.vms))
	}
	w.wantPaused("")
}

// Delete all goes on when one row can't be written, and that VM goes as well.
func TestDeleteAllWithAWriteError(t *testing.T) {
	w := newWorld(t)
	first := w.mustStart()
	w.clock = w.clock.Add(minute)
	w.mustStart()
	w.e.Ledger = badRow{w.st, first.ID}
	if err := w.deleteAll("dashboard"); !errors.Is(err, errDown) {
		t.Fatalf("error %v", err)
	}
	rows, err := w.st.LiveBurstVMs(t.Context())
	if err != nil || len(w.vms) != 0 || rows[0].State != burst.Booting || rows[1].State != burst.Deleting {
		t.Fatalf("VMs %v, rows %v, %v", w.vms, rows, err)
	}
}

type badRow struct {
	*store.Store
	id string
}

func (l badRow) UpdateBurstVM(ctx context.Context, r burst.Row) (bool, error) {
	if r.ID == l.id {
		return false, errDown
	}
	return l.Store.UpdateBurstVM(ctx, r)
}

// A list that lags does not make a runner or a VM "gone".
func TestLaggingLists(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	w.hideRunners, w.hideVMs = true, true
	w.runner(true, true)
	w.mustPass(minute)
	w.want(burst.Busy, "")
}

// An end time does not wait for anything to be read, not even the settings.
func TestEndTimeComesBeforeEveryRead(t *testing.T) {
	w := newWorld(t)
	old := w.mustStart()
	w.runner(true, true)
	w.clock = w.clock.Add(2 * time.Hour)
	young := w.mustStart()
	w.runner(true, true)
	reads := 0
	gone := func() {
		reads++
		if _, left := w.vms[old.Name]; left {
			t.Error("something was read before the VM was deleted")
		}
	}
	w.onListOrg = func(string) { gone() }
	w.onListVMs = gone
	w.e.Control = func(context.Context) (burst.Control, error) { gone(); return w.ctl, nil }
	w.mustPass(time.Hour)
	if _, left := w.vms[young.Name]; !left || len(w.vms) != 1 || reads != 3 {
		t.Fatalf("%d reads, VMs %v", reads, w.vms)
	}
	// Nor does it need them to work.
	w.e.Control = func(context.Context) (burst.Control, error) { return burst.Control{}, errDown }
	if err := w.pass(2 * time.Hour); !errors.Is(err, errDown) || len(w.vms) != 0 {
		t.Fatalf("%v, VMs %v", err, w.vms)
	}
}

// A pass that read the row before the create was sent, and acts on it only when
// the start is over, changes nothing.
func TestPassWithARowFromBeforeTheCreate(t *testing.T) {
	w := newWorld(t)
	listed, started, passed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var pass sync.WaitGroup
	over := sync.OnceFunc(func() { close(started) })
	defer func() { over(); pass.Wait() }() // also when a check stops the test
	reading := false
	w.onListOrg = func(string) { close(listed); <-started }
	w.e.Control = func(context.Context) (burst.Control, error) {
		// Start asks once more between the registration and the create.
		if !reading && len(w.runners) == 1 {
			reading = true
			if r := w.row(); r.State != burst.Creating || !r.SentAt.IsZero() {
				t.Errorf("the pass would read %+v", r)
			}
			pass.Go(func() { passed <- w.e.Pass(t.Context()) })
			<-listed
		}
		return w.ctl, nil
	}
	w.mustStart()
	over()
	if err := <-passed; err != nil {
		t.Error(err)
	}
	w.want(burst.Booting, "")
	if len(w.vms) != 1 || len(w.runners) != 1 {
		t.Errorf("VMs %v, runners %v; calls %v", w.vms, w.runners, w.calls)
	}
}

// An end time that could not be written down deletes nothing yet.
func TestEndTimeIsWrittenFirst(t *testing.T) {
	w := newWorld(t)
	w.e.Ledger = badRow{w.st, w.mustStart().ID}
	if err := w.pass(4 * time.Hour); !errors.Is(err, errDown) || len(w.vms) != 1 {
		t.Fatalf("%v, VMs %v", err, w.vms)
	}
	w.e.Ledger = w.st
	w.mustPass(minute)
	w.want(burst.Deleting, burst.EndExpired)
	if len(w.vms) != 0 {
		t.Fatal("the VM is left")
	}
}

// A VM is deleted only when the cloud says it is gone, and until then every
// pass asks again.
func TestDeleteIsRepeated(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	w.deleteErr = &burst.CloudError{Code: burst.CloudRateLimited, Definite: true}
	w.jobDone()
	for range 3 {
		if w.pass(minute) == nil {
			t.Error("a failed delete says nothing")
		}
		w.want(burst.Deleting, burst.EndRunnerGone)
	}
	w.deleteErr = nil
	w.mustPass(minute)
	w.want(burst.Deleting, burst.EndRunnerGone) // accepted is not gone
	w.mustPass(minute)
	w.want(burst.Deleted, burst.EndRunnerGone)
}

// The runner config is a secret: it is in no row.
func TestConfigIsNeverStored(t *testing.T) {
	w := newWorld(t)
	w.mustStart()
	rows, err := w.st.DB.Query(`SELECT * FROM burst_vms`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		for i := range vals {
			vals[i] = new(any)
		}
		if err := rows.Scan(vals...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if strings.Contains(fmt.Sprint(*v.(*any)), jitSecret) {
				t.Errorf("column %s holds the config", cols[i])
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
