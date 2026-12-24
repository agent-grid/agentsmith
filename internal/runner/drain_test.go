//go:build !windows

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

// drainFixture is a machine with managed runners, a fake process table, a
// fake wrapper log per root and a fake clock. Signals are recorded, never
// sent.
type drainFixture struct {
	t        *testing.T
	home     string
	roots    map[string]string // managed name → root
	procs    []Process
	lines    []PSLine
	logs     map[string]LogState
	vouched  map[string]bool // root → the pid record vouches for it
	live     map[int]bool    // process groups that still run
	wrappers map[string]bool // root → managed wrapper alive
	signals  []int
	now      time.Time
	// onList runs inside the fresh check under the per-root lock.
	onList func()
	d      *Drainer
	rev    int64
}

const testMachine = "m_test"

func newDrainFixture(t *testing.T, names ...string) *drainFixture {
	t.Helper()
	f := &drainFixture{
		t: t, home: filepath.Join(trustedTempDir(t), "agent home"), roots: map[string]string{},
		logs: map[string]LogState{}, vouched: map[string]bool{}, live: map[int]bool{}, wrappers: map[string]bool{},
		now: time.Unix(1_800_000_000, 0).UTC(),
	}
	var managed []config.Managed
	for _, name := range names {
		root := ManagedRoot(f.home, name)
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		f.roots[name] = root
		managed = append(managed, config.Managed{Name: name})
	}
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.MachineID, cfg.Managed = testMachine, managed
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// pid 1 and another user's process: the view is complete.
	f.lines = []PSLine{{PID: 1, User: "root", Args: "/sbin/launchd"}, {PID: 50, User: "someone", Args: "/usr/bin/sshd"}}
	f.d = &Drainer{
		list: func(context.Context) ([]Process, error) {
			if f.onList != nil {
				f.onList()
			}
			return f.procs, nil
		},
		log: func(root string) (LogState, error) {
			if st, ok := f.logs[root]; ok {
				return st, nil
			}
			return LogState{LastRunning: -1}, nil
		},
		verify: func(_ context.Context, root string) (wrapperPID, bool) {
			return wrapperPID{PID: f.pid(root), Start: 7}, f.vouched[root]
		},
		signal:    func(pgid int) error { f.signals = append(f.signals, pgid); return nil },
		groupLive: func(rec wrapperPID, _ string, _ Scan) bool { return f.live[rec.PID] },
		wrapperAlive: func(_ context.Context, root string) (bool, error) {
			return f.wrappers[root], nil
		},
		euid: func() int { return 501 }, trust: func(string) error { return nil },
		me: map[string]bool{"runner": true}, isRunnerDir: func(string) bool { return false },
	}
	return f
}

// pid is the wrapper group of a root (stable per root).
func (f *drainFixture) pid(root string) int {
	for i, name := range []string{"build-1-abcd", "build-2-abcd", "build-10-abcd"} {
		if f.roots[name] == root {
			return 4000 + i
		}
	}
	return 4999
}

func (f *drainFixture) drain(rev int64) {
	f.t.Helper()
	f.rev = rev
	if err := config.Update(f.home, func(cfg *config.Config) error {
		return cfg.SetDrainState(config.DrainState{Desired: config.DesiredDrain, Rev: rev, MachineID: testMachine})
	}); err != nil {
		f.t.Fatal(err)
	}
}

// idleListener puts an idle, vouched-for listener in a managed root.
func (f *drainFixture) idleListener(name string) {
	root := f.roots[name]
	f.procs = append(f.procs, Process{PID: f.pid(root) + 100, PPID: f.pid(root), Root: root})
	f.vouched[root], f.live[f.pid(root)], f.wrappers[root] = true, true, true
}

func (f *drainFixture) worker(root string) {
	f.procs = append(f.procs, Process{PID: f.pid(root) + 200, PPID: f.pid(root) + 100, Root: root, Worker: true})
}

func (f *drainFixture) stopped(name string) {
	root := f.roots[name]
	f.procs = nil
	f.live[f.pid(root)], f.wrappers[root] = false, false
}

func (f *drainFixture) tick() (DrainResult, map[string]Local) {
	f.t.Helper()
	cfg, err := config.Load(f.home)
	if err != nil {
		f.t.Fatal(err)
	}
	local := Snapshot(f.home, cfg, f.procs)
	scan := Scan{Processes: f.procs, Lines: append(append([]PSLine{}, f.lines...), procLines(f.procs)...)}
	res := f.d.Tick(f.t.Context(), f.now, f.home, cfg, scan, local, true)
	byName := map[string]Local{}
	for _, l := range local {
		byName[l.Name] = l
		byName[l.Root] = l
	}
	f.now = f.now.Add(10 * time.Second)
	return res, byName
}

func procLines(procs []Process) []PSLine {
	var out []PSLine
	for _, p := range procs {
		bin := "Runner.Listener"
		if p.Worker {
			bin = "Runner.Worker"
		}
		out = append(out, PSLine{PID: p.PID, PPID: p.PPID, User: "runner", Args: p.Root + "/bin/" + bin + " run"})
	}
	return out
}

func (f *drainFixture) held() *config.DrainState {
	f.t.Helper()
	cfg, err := config.Load(f.home)
	if err != nil {
		f.t.Fatal(err)
	}
	d, _, err := cfg.DrainState()
	if err != nil {
		f.t.Fatal(err)
	}
	return &d
}

func TestDrainStopsAnIdleRunnerWithOneSIGINTAfterTwoTicks(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	root := f.roots["build-1-abcd"]

	res, local := f.tick()
	if len(f.signals) != 0 || local[root].Drain != api.RunnerStopping || res.State != api.ReportDraining {
		t.Fatalf("first idle tick: signals=%v state=%s/%s", f.signals, local[root].Drain, res.State)
	}
	_, local = f.tick()
	if len(f.signals) != 1 || f.signals[0] != f.pid(root) {
		t.Fatalf("second idle tick: signals=%v", f.signals)
	}
	res2 := f.held().Reservation(100, "build-1-abcd")
	if res2 == nil || !res2.Sent || res2.PID != f.pid(root) || res2.Start != 7 {
		t.Fatalf("reservation = %+v", res2)
	}
	if local[root].SignalledAt == nil {
		t.Fatal("the stop has no time")
	}
	// The group ignores SIGINT: stopping, then stuck after 60 s, never a
	// second signal and never SIGKILL (the seam only ever sends SIGINT).
	for i := 0; i < 8; i++ {
		_, local = f.tick()
	}
	if len(f.signals) != 1 || local[root].Drain != api.RunnerStuck {
		t.Fatalf("after 80 s: signals=%v state=%s", f.signals, local[root].Drain)
	}
	f.stopped("build-1-abcd")
	_, local = f.tick()
	if local[root].Drain != api.RunnerStopped || local[root].SignalledAt == nil || local[root].Interrupted {
		t.Fatalf("after exit: %+v", local[root].RunnerState)
	}
}

func TestDrainNeverSignalsARunnerThatShowsAJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(f *drainFixture, root string)
	}{
		{"worker", func(f *drainFixture, root string) { f.worker(root) }},
		// A dispatch held before the first renewal: Running job: without a
		// worker and without its completed line.
		{"held dispatch", func(f *drainFixture, root string) {
			f.logs[root] = LogState{Size: 900, InFlight: true, LastRunning: 800}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t, "build-1-abcd")
			f.drain(100)
			f.idleListener("build-1-abcd")
			root := f.roots["build-1-abcd"]
			tc.set(f, root)
			for i := 0; i < 10; i++ {
				res, local := f.tick()
				if local[root].Drain != api.RunnerJob || res.State != api.ReportDraining {
					t.Fatalf("tick %d: %s/%s", i, local[root].Drain, res.State)
				}
			}
			if len(f.signals) != 0 {
				t.Fatalf("a runner showing a job was signalled: %v", f.signals)
			}
		})
	}
}

func TestDrainAJobBetweenTicksResetsTheIdleCount(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	root := f.roots["build-1-abcd"]
	f.tick()
	// A whole job ran between the ticks: a new Running job: line, completed.
	f.logs[root] = LogState{Size: 2000, LastRunning: 1500}
	f.tick()
	f.tick()
	if len(f.signals) != 0 {
		t.Fatalf("signalled with a job between the idle ticks: %v", f.signals)
	}
	f.tick()
	if len(f.signals) != 1 {
		t.Fatalf("not signalled after two clean idle ticks: %v", f.signals)
	}
}

func TestDrainAWorkerAtTheLockedCheckMeansNoSignal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *drainFixture, root string)
	}{
		{"worker", func(f *drainFixture, root string) { f.worker(root) }},
		{"running line", func(f *drainFixture, root string) { f.logs[root] = LogState{Size: 50, InFlight: true, LastRunning: 10} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t, "build-1-abcd")
			f.drain(100)
			f.idleListener("build-1-abcd")
			root := f.roots["build-1-abcd"]
			f.tick()
			f.onList = func() { tc.change(f, root); f.onList = nil }
			f.tick()
			if len(f.signals) != 0 || f.held().Reservation(100, "build-1-abcd") != nil {
				t.Fatalf("signalled after the fresh check saw a job: %v", f.signals)
			}
		})
	}
}

func TestDrainAJoinOrLocalUndrainThatLandsFirstMeansNoSignal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(cfg *config.Config)
	}{
		{"join", func(cfg *config.Config) { cfg.MachineID, cfg.Drain = "m_other", nil }},
		{"undrain", func(cfg *config.Config) {
			d, _, _ := cfg.DrainState()
			d.Override = true
			_ = cfg.SetDrainState(d)
		}},
		{"new rev", func(cfg *config.Config) {
			_ = cfg.SetDrainState(config.DrainState{Desired: config.DesiredServe, Rev: 200, MachineID: testMachine})
		}},
		{"runner remove", func(cfg *config.Config) { cfg.Managed[0].State = config.Removing }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t, "build-1-abcd")
			f.drain(100)
			f.idleListener("build-1-abcd")
			f.tick()
			// Lands while the per-root lock is held, before the config lock.
			f.onList = func() {
				if err := config.Update(f.home, func(cfg *config.Config) error { tc.change(cfg); return nil }); err != nil {
					t.Error(err)
				}
				f.onList = nil
			}
			f.tick()
			if len(f.signals) != 0 {
				t.Fatalf("signalled after %s: %v", tc.name, f.signals)
			}
			cfg, _ := config.Load(f.home)
			if d, ok, _ := cfg.DrainState(); ok && len(d.Stops) != 0 {
				t.Fatalf("a reservation was written: %+v", d.Stops)
			}
		})
	}
}

func TestDrainFailedReservationWriteMeansNoSignalAndARetry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	f.tick()
	f.onList = func() { _ = os.Chmod(f.home, 0500) }
	f.tick()
	_ = os.Chmod(f.home, 0700)
	f.onList = nil
	if len(f.signals) != 0 || f.held().Reservation(100, "build-1-abcd") != nil {
		t.Fatalf("signal without a reservation: %v", f.signals)
	}
	f.tick()
	if len(f.signals) != 1 || f.held().Reservation(100, "build-1-abcd") == nil {
		t.Fatalf("the next tick did not try again: %v", f.signals)
	}
}

// The agent died after the reservation, before or after the signal, and
// before the sent mark: both leave an unsent reservation. After the restart
// nothing is signalled and the runner is uncertain while its group lives.
func TestDrainUnsentReservationAfterARestartIsUncertainAndNeverRetried(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.idleListener("build-1-abcd")
	root := f.roots["build-1-abcd"]
	at := f.now.Add(-5 * time.Second)
	if err := config.Update(f.home, func(cfg *config.Config) error {
		return cfg.SetDrainState(config.DrainState{Desired: config.DesiredDrain, Rev: 100, MachineID: testMachine,
			Stops: []config.StopReservation{{Rev: 100, Runner: "build-1-abcd", PID: f.pid(root), Start: 7, At: at, LogSize: 40}}})
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		res, local := f.tick()
		if local[root].Drain != api.RunnerUncertain || res.State != api.ReportDraining {
			t.Fatalf("tick %d: %s", i, local[root].Drain)
		}
		if !local[root].SignalledAt.Equal(at) {
			t.Fatal("the stop shows another time")
		}
	}
	if len(f.signals) != 0 {
		t.Fatalf("an uncertain stop was retried: %v", f.signals)
	}
	f.stopped("build-1-abcd")
	_, local := f.tick()
	if local[root].Drain != api.RunnerStopped || !local[root].SignalledAt.Equal(at) {
		t.Fatalf("after the group ended: %+v", local[root].RunnerState)
	}
}

func TestDrainSentReservationSurvivesARestartWithoutASecondSignal(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	root := f.roots["build-1-abcd"]
	f.tick()
	f.tick()
	if len(f.signals) != 1 {
		t.Fatal("no stop")
	}
	// A new agent process: fresh drainer, same agent.json. The group ignored
	// the SIGINT.
	// Only memory goes: idle counts, the quiet minute, the roots seen.
	f.d.idle, f.d.known, f.d.quietSince, f.d.rev = nil, nil, time.Time{}, 0
	var local map[string]Local
	for i := 0; i < 8; i++ {
		_, local = f.tick()
	}
	if len(f.signals) != 1 || local[root].Drain != api.RunnerStuck {
		t.Fatalf("after restart: signals=%v state=%s", f.signals, local[root].Drain)
	}
}

func TestDrainEvidenceOfAJobAfterTheSignalMarksInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(f *drainFixture, root string)
	}{
		{"running line", func(f *drainFixture, root string) { f.logs[root] = LogState{Size: 600, LastRunning: 550} }},
		{"worker", func(f *drainFixture, root string) { f.worker(root) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t, "build-1-abcd")
			f.drain(100)
			f.idleListener("build-1-abcd")
			root := f.roots["build-1-abcd"]
			f.logs[root] = LogState{Size: 500, LastRunning: 100}
			f.tick()
			f.tick()
			if len(f.signals) != 1 {
				t.Fatal("no stop")
			}
			// The server has already acknowledged the stop (without the flag).
			if err := config.Update(f.home, func(cfg *config.Config) error {
				state, ok, err := cfg.DrainState()
				if err != nil || !ok {
					t.Fatalf("drain state: ok=%v err=%v", ok, err)
				}
				state.Reservation(100, "build-1-abcd").Recorded = true
				return cfg.SetDrainState(state)
			}); err != nil {
				t.Fatal(err)
			}
			tc.set(f, root)
			_, local := f.tick()
			if !local[root].Interrupted || !f.held().Reservation(100, "build-1-abcd").Interrupted {
				t.Fatal("possible interruption not recorded")
			}
			if f.held().Reservation(100, "build-1-abcd").Recorded {
				t.Fatal("a newly learned interruption must be reported again, not left as already recorded")
			}
			if local[root].Drain == api.RunnerStopped {
				t.Fatal("a stop with evidence of a job is claimed as confirmed")
			}
			if len(f.signals) != 1 {
				t.Fatalf("signalled again: %v", f.signals)
			}
		})
	}
}

func TestDrainSignalsNothingThatIsNotOurs(t *testing.T) {
	observedRoot := filepath.Join(trustedTempDir(t), "other", "actions-runner")
	for _, tc := range []struct {
		name string
		set  func(f *drainFixture)
		want string
	}{
		{"observed idle", func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9000, Root: observedRoot})
		}, api.RunnerListening},
		{"observed busy", func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9000, Root: observedRoot}, Process{PID: 9001, PPID: 9000, Root: observedRoot, Worker: true})
		}, api.RunnerJob},
		{"observed wrapper", func(f *drainFixture) {
			f.lines = append(f.lines, PSLine{PID: 9002, User: "ci", Args: "/bin/bash " + observedRoot + "/run-helper.sh"})
		}, api.RunnerWrapper},
		{"observed stopped", func(f *drainFixture) {}, api.RunnerStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t)
			if err := config.Update(f.home, func(cfg *config.Config) error {
				cfg.Observe = []config.Observed{{Root: observedRoot, Name: "ci-1"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.drain(100)
			tc.set(f)
			var local map[string]Local
			for i := 0; i < 6; i++ {
				_, local = f.tick()
			}
			if len(f.signals) != 0 || local["ci-1"].Drain != tc.want {
				t.Fatalf("signals=%v state=%s, want %s", f.signals, local["ci-1"].Drain, tc.want)
			}
		})
	}
	t.Run("unverified listener in a managed root", func(t *testing.T) {
		f := newDrainFixture(t, "build-1-abcd")
		f.drain(100)
		f.idleListener("build-1-abcd")
		root := f.roots["build-1-abcd"]
		f.vouched[root] = false // started by hand: the pid record does not vouch
		var res DrainResult
		var local map[string]Local
		for i := 0; i < 6; i++ {
			res, local = f.tick()
		}
		if len(f.signals) != 0 || local[root].Drain != api.RunnerListening || res.State != api.ReportIdle {
			t.Fatalf("signals=%v state=%s/%s", f.signals, local[root].Drain, res.State)
		}
	})
	for _, tc := range []struct {
		name  string
		setup func(f *drainFixture)
	}{
		{"root agent", func(f *drainFixture) { f.d.euid = func() int { return 0 } }},
		{"root fails the ownership check", func(f *drainFixture) { f.d.trust = func(string) error { return errors.New("untrusted") } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t, "build-1-abcd")
			f.drain(100)
			f.idleListener("build-1-abcd")
			tc.setup(f)
			for i := 0; i < 6; i++ {
				f.tick()
			}
			if len(f.signals) != 0 {
				t.Fatalf("signalled: %v", f.signals)
			}
		})
	}
}

func TestDrainRemovingRunnerIsNotSignalledAndBlocksDrained(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.Managed[0].State = config.Removing
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.drain(100)
	root := f.roots["build-1-abcd"]
	f.wrappers[root] = true // its wrapper still lives, no listener
	var res DrainResult
	for i := 0; i < 10; i++ {
		res, _ = f.tick()
	}
	if len(f.signals) != 0 || res.State == api.ReportDrained {
		t.Fatalf("signals=%v state=%s", f.signals, res.State)
	}
}

func TestDrainTwoRootsStopInOneTickWithoutDeadlock(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd", "build-2-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	f.idleListener("build-2-abcd")
	f.tick()
	done := make(chan struct{})
	go func() { f.tick(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock")
	}
	if len(f.signals) != 2 {
		t.Fatalf("signals = %v", f.signals)
	}
}

func TestDrainKeepsTicksShortWithSeveralStuckRoots(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd", "build-2-abcd", "build-10-abcd")
	f.drain(100)
	for name := range f.roots {
		f.idleListener(name)
	}
	f.tick()
	f.tick()
	start := time.Now()
	for i := 0; i < 10; i++ {
		f.tick()
	}
	if time.Since(start) > 5*time.Second || len(f.signals) != 3 {
		t.Fatalf("ticks waited on stuck stops: %s, signals %v", time.Since(start), f.signals)
	}
}

func TestDrainQuietMinuteAndVisibility(t *testing.T) {
	type step struct {
		at    int // seconds since the first tick
		lines []PSLine
		procs []Process
		ok    bool // runners_ok
		want  string
	}
	launcher := func(args string) []PSLine { return []PSLine{{PID: 777, User: "ci", Args: args}} }
	runnerDir := filepath.Join(trustedTempDir(t), "gap", "actions-runner")
	for _, tc := range []struct {
		name    string
		hidden  bool
		noOther bool
		noPID1  bool
		steps   []step
		limited bool
	}{
		{name: "no runners", steps: []step{{0, nil, nil, true, api.ReportIdle}, {50, nil, nil, true, api.ReportIdle}, {60, nil, nil, true, api.ReportDrained}}},
		{name: "a sighting restarts the minute", steps: []step{
			{0, nil, nil, true, api.ReportIdle},
			{30, launcher("/bin/bash " + runnerDir + "/run-helper.sh"), nil, true, api.ReportIdle},
			{80, nil, nil, true, api.ReportIdle},
			{130, nil, nil, true, api.ReportIdle},
			{140, nil, nil, true, api.ReportDrained},
		}},
		{name: "a failed scan restarts the minute", steps: []step{
			{0, nil, nil, true, api.ReportIdle}, {30, nil, nil, false, api.ReportIdle},
			{80, nil, nil, true, api.ReportIdle}, {130, nil, nil, true, api.ReportIdle}, {140, nil, nil, true, api.ReportDrained},
		}},
		{name: "worker without a listener", steps: []step{
			{0, nil, []Process{{PID: 5, PPID: 1, Root: runnerDir, Worker: true}}, true, api.ReportIdle},
			{70, nil, []Process{{PID: 5, PPID: 1, Root: runnerDir, Worker: true}}, true, api.ReportIdle},
		}},
		{name: "service host alone", steps: []step{{0, launcher("/usr/bin/bash " + runnerDir + "/runsvc.sh"), nil, true, api.ReportIdle}, {70, launcher("/usr/bin/bash " + runnerDir + "/runsvc.sh"), nil, true, api.ReportIdle}}},
		{name: "RunnerService.js alone", steps: []step{{0, launcher("node " + runnerDir + "/bin.2.338.0/RunnerService.js"), nil, true, api.ReportIdle}, {70, launcher("node " + runnerDir + "/bin/RunnerService.js"), nil, true, api.ReportIdle}}},
		{name: "update script alone", steps: []step{{0, launcher("/bin/bash " + runnerDir + "/_update.sh"), nil, true, api.ReportIdle}, {70, launcher("/bin/bash " + runnerDir + "/_update.sh"), nil, true, api.ReportIdle}}},
		{name: "run.sh outside any runner root does not count", steps: []step{{0, launcher("/bin/bash /srv/app/run.sh"), nil, true, api.ReportIdle}, {60, launcher("/bin/bash /srv/app/run.sh"), nil, true, api.ReportDrained}}},
		{name: "hidepid", hidden: true, limited: true, steps: []step{{0, nil, nil, true, api.ReportIdle}, {120, nil, nil, true, api.ReportIdle}}},
		{name: "no other user", noOther: true, limited: true, steps: []step{{0, nil, nil, true, api.ReportIdle}, {120, nil, nil, true, api.ReportIdle}}},
		{name: "no pid 1", noPID1: true, limited: true, steps: []step{{0, nil, nil, true, api.ReportIdle}, {120, nil, nil, true, api.ReportIdle}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t)
			f.drain(100)
			if tc.hidden {
				f.d.procHidden = func() (bool, error) { return true, nil }
			}
			base := f.lines
			if tc.noOther {
				base = []PSLine{{PID: 1, User: "runner", Args: "/sbin/init"}}
			}
			if tc.noPID1 {
				base = []PSLine{{PID: 50, User: "someone", Args: "/usr/bin/sshd"}}
			}
			start := f.now
			for _, st := range tc.steps {
				f.now = start.Add(time.Duration(st.at) * time.Second)
				cfg, _ := config.Load(f.home)
				scan := Scan{Processes: st.procs, Lines: append(append([]PSLine{}, base...), st.lines...)}
				res := f.d.Tick(t.Context(), f.now, f.home, cfg, scan, Snapshot(f.home, cfg, st.procs), st.ok)
				if res.State != st.want {
					t.Fatalf("at %d s: %s, want %s", st.at, res.State, st.want)
				}
				if st.ok && res.LimitedView != tc.limited {
					t.Fatalf("at %d s: limited_view %t", st.at, res.LimitedView)
				}
			}
		})
	}
}

// An observed runner in its update gap: no listener for 30 s while run.sh
// and run-helper.sh live, then a new listener. It is listed as "wrapper",
// never signalled, and never holds the machine back (#122): drained once the
// quiet minute passes, listener or not.
func TestDrainObservedRunnerInItsUpdateGap(t *testing.T) {
	f := newDrainFixture(t)
	root := filepath.Join(trustedTempDir(t), "ci runner")
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.Observe = []config.Observed{{Root: root, Name: "ci-1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.drain(100)
	wrappers := []PSLine{
		{PID: 300, User: "ci", Args: "/bin/bash " + root + "/run.sh"},
		{PID: 301, PPID: 300, User: "ci", Args: "/bin/bash " + root + "/run-helper.sh"},
	}
	f.procs = []Process{{PID: 302, PPID: 301, Root: root}}
	f.lines = append(f.lines, wrappers...)
	_, local := f.tick() // listener seen: the root is known
	if local["ci-1"].Drain != api.RunnerListening {
		t.Fatalf("before the gap: %s", local["ci-1"].Drain)
	}
	f.procs = nil
	for i := 0; i < 3; i++ {
		res, local := f.tick()
		if res.State != api.ReportIdle || local["ci-1"].Drain != api.RunnerWrapper {
			t.Fatalf("in the gap: %s/%s", res.State, local["ci-1"].Drain)
		}
	}
	f.procs = []Process{{PID: 303, PPID: 301, Root: root}}
	var res DrainResult
	for i := 0; i < 4; i++ {
		res, local = f.tick()
	}
	if res.State != api.ReportDrained || local["ci-1"].Drain != api.RunnerListening || len(f.signals) != 0 {
		t.Fatalf("after the gap: %s/%s signals %v", res.State, local["ci-1"].Drain, f.signals)
	}
}

// #122: runners this agent only watches never keep a machine from drained,
// whatever they do, and are never signalled. Anything not known to be
// observed still holds it back.
func TestDrainObservedRunnersNeverHoldDrained(t *testing.T) {
	observedRoot := filepath.Join(trustedTempDir(t), "other", "actions-runner")
	unknownRoot := filepath.Join(trustedTempDir(t), "unknown", "actions-runner")
	for _, tc := range []struct {
		name      string
		observe   bool // listed in agent.json's observe entries
		set       func(f *drainFixture)
		want      string
		wantLocal string
	}{
		{"observed listening", true, func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9000, Root: observedRoot})
		}, api.ReportDrained, api.RunnerListening},
		{"observed busy", true, func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9000, Root: observedRoot}, Process{PID: 9001, PPID: 9000, Root: observedRoot, Worker: true})
		}, api.ReportDrained, api.RunnerJob},
		{"discovered listener, not in agent.json", false, func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9000, Root: observedRoot})
		}, api.ReportDrained, api.RunnerListening},
		{"observed service host, node started by a relative path", true, func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9010, PPID: 9003, Root: observedRoot})
			f.lines = append(f.lines,
				PSLine{PID: 9002, User: "ci", Args: "/usr/bin/bash " + observedRoot + "/runsvc.sh"},
				PSLine{PID: 9003, PPID: 9002, User: "ci", Args: "./externals/node24/bin/node ./bin/RunnerService.js"})
		}, api.ReportDrained, api.RunnerListening},
		{"a worker of no known runner still holds", false, func(f *drainFixture) {
			f.procs = append(f.procs, Process{PID: 9020, PPID: 1, Root: unknownRoot, Worker: true})
		}, api.ReportIdle, ""},
		{"a relative launcher of no known runner still holds", true, func(f *drainFixture) {
			f.lines = append(f.lines, PSLine{PID: 9030, PPID: 1, User: "ci", Args: "./externals/node24/bin/node ./bin/RunnerService.js"})
		}, api.ReportIdle, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t)
			if tc.observe {
				if err := config.Update(f.home, func(cfg *config.Config) error {
					cfg.Observe = []config.Observed{{Root: observedRoot, Name: "ci-1"}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.drain(100)
			tc.set(f)
			var res DrainResult
			var local map[string]Local
			for i := 0; i < 9; i++ {
				res, local = f.tick()
			}
			if len(f.signals) != 0 || res.State != tc.want {
				t.Fatalf("signals=%v state=%s, want %s", f.signals, res.State, tc.want)
			}
			if tc.wantLocal != "" {
				got := local["ci-1"].Drain
				if !tc.observe {
					got = local[observedRoot].Drain
				}
				if got != tc.wantLocal {
					t.Fatalf("runner state %s, want %s", got, tc.wantLocal)
				}
			}
		})
	}
}

// #122: the root -> agentsmith migration. A root agent that only observes
// reaches drained while its observed runners listen, and signals nothing;
// a managed runner on the same machine still holds it back.
func TestDrainRootObserveOnlyAgentReachesDrained(t *testing.T) {
	observedRoot := filepath.Join(trustedTempDir(t), "other", "actions-runner")
	f := newDrainFixture(t)
	f.d.euid = func() int { return 0 }
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.Observe = []config.Observed{{Root: observedRoot, Name: "ci-1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.drain(100)
	f.procs = []Process{{PID: 9000, Root: observedRoot}}
	var res DrainResult
	for i := 0; i < 9; i++ {
		res, _ = f.tick()
	}
	if res.State != api.ReportDrained || len(f.signals) != 0 {
		t.Fatalf("root observe-only: %s, signals %v", res.State, f.signals)
	}

	g := newDrainFixture(t, "build-1-abcd")
	g.d.euid = func() int { return 0 }
	g.drain(100)
	g.idleListener("build-1-abcd")
	for i := 0; i < 9; i++ {
		res, _ = g.tick()
	}
	if res.State == api.ReportDrained || len(g.signals) != 0 {
		t.Fatalf("root agent with a managed listener: %s, signals %v", res.State, g.signals)
	}
}

// A managed wrapper in a retry gap (run.sh alive, no listener) is waited
// for, never signalled, and never drained.
func TestDrainManagedWrapperInARetryGap(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	root := f.roots["build-1-abcd"]
	f.wrappers[root] = true
	for i := 0; i < 8; i++ {
		res, local := f.tick()
		if res.State != api.ReportDraining || local[root].Drain != api.RunnerWrapper {
			t.Fatalf("tick %d: %s/%s", i, res.State, local[root].Drain)
		}
	}
	if len(f.signals) != 0 {
		t.Fatal("signalled a wrapper without a listener")
	}
}

func TestDrainServingDoesNothing(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.idleListener("build-1-abcd")
	for i := 0; i < 5; i++ {
		if res, _ := f.tick(); res.State != api.ReportServing {
			t.Fatal(res.State)
		}
	}
	if err := config.Update(f.home, func(cfg *config.Config) error {
		return cfg.SetDrainState(config.DrainState{Desired: config.DesiredDrain, Rev: 1, Override: true})
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		f.tick()
	}
	if len(f.signals) != 0 {
		t.Fatal("a serving or overridden machine signalled a runner")
	}
}

func TestDrainWrapperCommandMatchesExactlyItsRoot(t *testing.T) {
	home := trustedTempDir(t)
	one, ten := filepath.Join(home, "runners", "build-1"), filepath.Join(home, "runners", "build-10")
	if !isWrapperCommand(one, "/bin/bash "+one+"/run.sh") || isWrapperCommand(one, "/bin/bash "+ten+"/run.sh") {
		t.Fatal("runners/build-1 must not match runners/build-10")
	}
}

func TestDrainVerifyRefusesAMissingCorruptOrReusedPidRecord(t *testing.T) {
	root := filepath.Join(trustedTempDir(t), "runners", "build-1-abcd")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyForStop(t.Context(), root); ok {
		t.Fatal("no pid record vouched")
	}
	if err := os.WriteFile(filepath.Join(root, pidFile), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyForStop(t.Context(), root); ok {
		t.Fatal("a corrupt pid record vouched")
	}
	// A record of a live process that is not this root's wrapper (our own
	// test process: wrong start time, group and command).
	if err := os.WriteFile(filepath.Join(root, pidFile), []byte(`{"pid":`+itoa(os.Getpid())+`,"start":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := verifyForStop(t.Context(), root); ok {
		t.Fatal("a reused pid vouched")
	}
}

func TestDrainSignalIsOneSIGINTToTheGroup(t *testing.T) {
	out := filepath.Join(t.TempDir(), "got")
	ready := out + ".ready"
	cmd := exec.Command("/bin/sh", "-c", `trap 'echo INT > "$0"; exit 0' INT; trap 'echo TERM > "$0"; exit 0' TERM; : > "$0.ready"; while :; do sleep 0.05; done`, out)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A signal before the traps are set kills the shell without a record.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal("the shell never set its traps")
		}
	}
	if err := NewDrainer().signal(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	got, _ := os.ReadFile(out)
	if strings.TrimSpace(string(got)) != "INT" {
		t.Fatalf("signal = %q, want INT", got)
	}
}

func TestDrainParseRunLog(t *testing.T) {
	for _, tc := range []struct {
		log      string
		inFlight bool
		last     int64
	}{
		{"", false, -1},
		{"x\nRunning job: build\n", true, 2},
		{"Running job: build\nJob build completed with result: Succeeded\n", false, 0},
		{"Running job: a\nJob a completed with result: Failed\nRunning job: b\n", true, 51},
	} {
		got := parseRunLog([]byte(tc.log), 0, int64(len(tc.log)))
		if got.InFlight != tc.inFlight || got.LastRunning != tc.last {
			t.Errorf("%q: %+v", tc.log, got)
		}
	}
}

func TestDrainFindLaunchersWithSpacesInPaths(t *testing.T) {
	root := "/home/ci/my runner"
	got := FindLaunchers([]PSLine{{Args: "/bin/bash " + root + "/run-helper.sh"}}, nil, nil)
	if !got.Any || !got.Roots[physicalRoot(root)] {
		t.Fatalf("%+v", got)
	}
	known := map[string]bool{physicalRoot(root): true}
	if got := FindLaunchers([]PSLine{{Args: "/bin/bash " + root + "/run.sh"}}, known, nil); !got.Any {
		t.Fatal("run.sh of a known root not counted")
	}
	if got := FindLaunchers([]PSLine{{Args: "/bin/bash /opt/app/run.sh"}}, known, nil); got.Any {
		t.Fatal("an unrelated run.sh counted")
	}
}

func TestProcMountsHidepid(t *testing.T) {
	for in, want := range map[string]bool{
		"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\n":            false,
		"proc /proc proc rw,relatime,hidepid=2 0 0\n":                      true,
		"proc /proc proc rw,relatime,hidepid=invisible 0 0\n":              true,
		"proc /proc proc rw,relatime,hidepid=0 0 0\n":                      false,
		"sysfs /sys sysfs rw 0 0\nproc /proc proc rw,hidepid=noaccess 0 0": true,
	} {
		if got, ok := ParseProcMounts([]byte(in)); !ok || got != want {
			t.Errorf("%q: hidden=%t ok=%t", in, got, ok)
		}
	}
	if _, ok := ParseProcMounts([]byte("sysfs /sys sysfs rw 0 0\n")); ok {
		t.Error("no proc mount read as known")
	}
}

func TestKeeperStartsNothingWhileDraining(t *testing.T) {
	home, root := keeperFixture(t)
	keeper := testKeeper()
	keeper.list = emptyProcessList
	keeper.alive = func(context.Context, string) (bool, error) { return false, nil }
	keeper.wrappers = func(context.Context, string) (bool, error) { return false, nil }
	starts := 0
	keeper.start = func(string) error { starts++; return nil }
	setDrain := func(desired string, override bool) {
		if err := config.Update(home, func(cfg *config.Config) error {
			return cfg.SetDrainState(config.DrainState{Desired: desired, Rev: 5, Override: override})
		}); err != nil {
			t.Fatal(err)
		}
	}
	setDrain(config.DesiredDrain, false)
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 0 {
		t.Fatal("the keeper started a runner while draining")
	}
	// The drain lands between the pass's first check and the locked one.
	setDrain(config.DesiredServe, false)
	keeper.trust = func(string) error { setDrain(config.DesiredDrain, false); return nil }
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 0 {
		t.Fatal("the locked pre-start check missed the drain")
	}
	// A local undrain lets it start again.
	keeper.trust = func(string) error { return nil }
	setDrain(config.DesiredDrain, true)
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 1 {
		t.Fatalf("starts after a local undrain = %d", starts)
	}
	// An unreadable drain fails closed.
	if err := config.Update(home, func(cfg *config.Config) error { cfg.Drain = []byte(`"garbage"`); return nil }); err != nil {
		t.Fatal(err)
	}
	keeper.Reconcile(t.Context(), home, []Local{{Root: root, RunnerState: api.RunnerState{Managed: true}}})
	if starts != 1 {
		t.Fatal("an unreadable drain started a runner")
	}
}

func TestDrainConcurrentConfigWritesLoseNothing(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if err := config.Update(f.home, func(cfg *config.Config) error {
				cfg.Observe = append(cfg.Observe, config.Observed{Root: "/srv/r" + itoa(i), Name: "o" + itoa(i)})
				return nil
			}); err != nil {
				t.Error(err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if err := config.Locked(f.home, func(tx *config.Tx) error {
				cfg, err := tx.Load()
				if err != nil {
					return err
				}
				d, _, _ := cfg.DrainState()
				d.Stops = append(d.Stops, config.StopReservation{Rev: 100, Runner: "r" + itoa(i)})
				_ = cfg.SetDrainState(d)
				return tx.Save(cfg)
			}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	cfg, _ := config.Load(f.home)
	d, _, _ := cfg.DrainState()
	if len(cfg.Observe) != 10 || len(d.Stops) != 10 {
		t.Fatalf("lost writes: observe %d stops %d", len(cfg.Observe), len(d.Stops))
	}
}

// Round 1, finding 1: a job named after the completion phrase must not make
// its own announcement look finished. Only a separate completion line of the
// announced job ends it.
func TestDrainLogCompletionIsMatchedOnLineStructure(t *testing.T) {
	ts := "2026-11-21 14:02:03Z: "
	for _, tc := range []struct {
		name     string
		log      string
		inFlight bool
	}{
		{"spoofed name", ts + "Running job: build completed with result: Succeeded\n", true},
		{"spoofed name with its own suffix", ts + "Running job: x\n" + ts + "Running job: Job x completed with result: Succeeded\n", true},
		{"completion of another job", ts + "Running job: build\n" + ts + "Job test completed with result: Succeeded\n", true},
		{"completion without the announcement's timestamp", ts + "Running job: build\nJob build completed with result: Succeeded\n", true},
		{"real completion", ts + "Running job: build\n" + ts + "Job build completed with result: Succeeded\n", false},
		{"real completion of a spoofing name", ts + "Running job: a completed with result: Failed\n" + ts + "Job a completed with result: Failed completed with result: Canceled\n", false},
		{"untimestamped pair", "Running job: build\nJob build completed with result: Failed\n", false},
	} {
		if got := parseRunLog([]byte(tc.log), 0, int64(len(tc.log))); got.InFlight != tc.inFlight {
			t.Errorf("%s: in flight %t, want %t", tc.name, got.InFlight, tc.inFlight)
		}
	}
	// A tail that starts inside a line ignores the partial line.
	tail := "job: build\n" + ts + "Job build completed with result: Succeeded\n"
	if got := parseRunLog([]byte(tail), 100, 100+int64(len(tail))); got.InFlight || got.LastRunning != -1 {
		t.Errorf("partial first line read as an announcement: %+v", got)
	}
}

// The same through the drainer, on a real log file: the dispatch held before
// the first lock renewal (no worker yet) is never signalled.
func TestDrainSpoofedCompletionInTheJobNameIsNotSignalled(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	root := f.roots["build-1-abcd"]
	f.d.log = ReadRunLog
	line := "2026-11-21 14:02:03Z: Running job: deploy completed with result: Succeeded\n"
	if err := os.WriteFile(filepath.Join(root, "agentsmith-run.log"), []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		_, local := f.tick()
		if local[root].Drain != api.RunnerJob {
			t.Fatalf("tick %d: %s", i, local[root].Drain)
		}
	}
	if len(f.signals) != 0 {
		t.Fatalf("signalled a runner whose log shows a job in flight: %v", f.signals)
	}
}

// Round 1, follow-up: a managed runner that no longer runs is stopped,
// whatever an old unfinished log entry says, so it cannot hold the quiet
// minute for ever.
func TestDrainOldLogEntryDoesNotHoldAStoppedRunner(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	root := f.roots["build-1-abcd"]
	f.logs[root] = LogState{Size: 300, InFlight: true, LastRunning: 200}
	var res DrainResult
	var local map[string]Local
	for i := 0; i < 8; i++ {
		res, local = f.tick()
	}
	if local[root].Drain != api.RunnerStopped || res.State != api.ReportDrained {
		t.Fatalf("stopped runner with an old log entry: %s/%s", local[root].Drain, res.State)
	}
	// While its wrapper lives, the log still holds it.
	f.wrappers[root] = true
	if _, local = f.tick(); local[root].Drain != api.RunnerJob {
		t.Fatalf("a live wrapper with a job in flight: %s", local[root].Drain)
	}
}

// Round 1, finding 2, at the drainer: a failed scan resets the quiet minute
// and the idle counts.
func TestDrainScanFailureResetsQuietMinuteAndIdleCounts(t *testing.T) {
	f := newDrainFixture(t, "build-1-abcd")
	f.drain(100)
	f.idleListener("build-1-abcd")
	f.tick()
	f.d.ScanFailed()
	f.tick()
	if len(f.signals) != 0 {
		t.Fatal("an idle count survived a failed scan")
	}
	f.tick()
	if len(f.signals) != 1 {
		t.Fatalf("signals = %v", f.signals)
	}
}

// Found by the local lifecycle run on a host with a real service-installed
// runner: the service host starts node with a relative ./bin/RunnerService.js.
// It counts wherever it runs.
func TestDrainServiceHostStartedByARelativePathCounts(t *testing.T) {
	for _, args := range []string{
		"./externals/node24/bin/node ./bin/RunnerService.js",
		"node bin.2.338.0/RunnerService.js",
		"/bin/bash ./run-helper.sh",
		"bash runsvc.sh",
	} {
		if got := FindLaunchers([]PSLine{{PID: 609, User: "ci", Args: args}}, nil, nil); !got.Any {
			t.Errorf("%q not counted as a launcher", args)
		}
	}
	for _, args := range []string{"node ./server.js", "/bin/bash ./run.sh", "vim notes/RunnerService.js.bak"} {
		if got := FindLaunchers([]PSLine{{PID: 7, User: "ci", Args: args}}, nil, nil); got.Any {
			t.Errorf("%q counted as a launcher", args)
		}
	}
}

// Round 2, follow-up: a launcher whose root is unknown is counted for the
// report, so the dashboard can say to stop it.
func TestDrainCountsLaunchersOfNoKnownRunner(t *testing.T) {
	f := newDrainFixture(t)
	f.drain(100)
	f.lines = append(f.lines, PSLine{PID: 609, User: "ci", Args: "./externals/node24/bin/node ./bin/RunnerService.js"},
		PSLine{PID: 610, User: "ci", Args: "/bin/bash /srv/other runner/run-helper.sh"})
	var res DrainResult
	for i := 0; i < 8; i++ {
		res, _ = f.tick()
	}
	if res.State != api.ReportIdle || res.Launchers != 2 {
		t.Fatalf("orphan launchers: %+v", res)
	}
}

// #122 review: an observed runner's service host, node started by a relative
// path, is never reported as a launcher to stop.
func TestDrainObservedServiceHostIsNotAnOrphanLauncher(t *testing.T) {
	observedRoot := filepath.Join(trustedTempDir(t), "other", "actions-runner")
	f := newDrainFixture(t)
	if err := config.Update(f.home, func(cfg *config.Config) error {
		cfg.Observe = []config.Observed{{Root: observedRoot, Name: "ci-1"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.drain(100)
	f.lines = append(f.lines,
		PSLine{PID: 9002, User: "ci", Args: "/usr/bin/bash " + observedRoot + "/runsvc.sh"},
		PSLine{PID: 9003, PPID: 9002, User: "ci", Args: "./externals/node24/bin/node ./bin/RunnerService.js"})
	for i := 0; i < 9; i++ {
		if res, _ := f.tick(); res.Launchers != 0 {
			t.Fatalf("tick %d: %d launchers to stop", i, res.Launchers)
		}
	}
}

// #122 review: an auto-discovered observed runner (no observe entry) in its
// update gap keeps counting as observed, so its wrappers never restart the
// quiet minute; a managed root still wins.
func TestDrainDiscoveredObservedRunnerKeepsItsRootThroughTheGap(t *testing.T) {
	root := filepath.Join(trustedTempDir(t), "found", "actions-runner")
	f := newDrainFixture(t)
	f.drain(100)
	f.lines = append(f.lines,
		PSLine{PID: 300, User: "ci", Args: "/bin/bash " + root + "/run.sh"},
		PSLine{PID: 301, PPID: 300, User: "ci", Args: "/bin/bash " + root + "/run-helper.sh"})
	f.procs = []Process{{PID: 302, PPID: 301, Root: root}}
	f.tick() // seen listening: observed
	f.procs = nil
	var res DrainResult
	for i := 0; i < 7; i++ { // a 70 s gap, wrappers alive
		res, _ = f.tick()
	}
	if res.State != api.ReportDrained || res.Launchers != 0 || len(f.signals) != 0 {
		t.Fatalf("in the gap: %+v signals %v", res, f.signals)
	}
}

func TestDrainFlaggedWindowsSightingsAreNeverOurs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		service   windowsRunnerService
		processes []windowsProcess
		listening bool
	}{
		{name: "running service", service: windowsRunnerService{name: "actions.runner.acme-web.odd", pid: 30}, processes: []windowsProcess{{pid: 30, image: runnerServiceImage, created: 10}}, listening: true},
		{name: "query denied", service: windowsRunnerService{name: "actions.runner.acme-web.odd", restricted: true}, listening: true},
		{name: "unlisted host", processes: []windowsProcess{{pid: 30, image: runnerServiceImage, created: 10}}, listening: true},
		{name: "stopped service", service: windowsRunnerService{name: "actions.runner.acme-web.odd"}},
		{name: "unknown listener", processes: []windowsProcess{{pid: 30, image: "Runner.Listener.exe", created: 10}}, listening: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrainFixture(t)
			f.drain(100)
			var services []windowsRunnerService
			if tc.service.name != "" {
				services = append(services, tc.service)
			}
			f.procs = matchWindowsRunners(tc.processes, services).Processes
			for i := 0; i < 9; i++ {
				result, local := f.tick()
				if len(f.signals) != 0 {
					t.Fatal("flagged runner signalled")
				}
				for _, r := range local {
					if r.Managed {
						t.Fatal("flagged runner managed")
					}
					if tc.listening && r.Drain != api.RunnerListening {
						t.Fatalf("drain state %s", r.Drain)
					}
				}
				if i >= 7 && result.State != api.ReportDrained {
					t.Fatalf("observed sighting held drain: %s", result.State)
				}
			}
		})
	}
}

// Empty roots also arrive through local API conversion. This must detect the
// old empty-root readiness guards even though discovery now uses NUL markers.
func TestDrainFlaggedEmptyRootDoesNotHoldReadiness(t *testing.T) {
	f := newDrainFixture(t)
	f.drain(100)
	cfg, err := config.Load(f.home)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		local := []Local{{RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa", Listener: true, Exposed: []string{api.ExposedUnknown}}}}
		scan := Scan{windowsVisible: true, Processes: []Process{{PID: 9000}}}
		result := f.d.Tick(t.Context(), f.now, f.home, cfg, scan, local, true)
		if i >= 7 && result.State != api.ReportDrained {
			t.Fatalf("empty-root observed runner held drain: %s", result.State)
		}
		if len(f.signals) != 0 {
			t.Fatal("observed runner signalled")
		}
		f.now = f.now.Add(10 * time.Second)
	}
}
