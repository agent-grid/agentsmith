package runner

// Drain on the machine (SPEC.md §3.4). While the stored instruction is drain
// the keeper starts nothing, and the agent sends one SIGINT to a managed
// runner that looked idle at two ticks and at a fresh check under its lock.
// It never sends SIGKILL, never signals a runner that shows a job, and never
// signals anything that is not ours: observed runners, listeners the pid
// record does not vouch for, removing runners, a root agent's runners, or
// roots that fail the ownership check.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
)

// Drain timing.
const (
	// QuietMinute: "drained" needs every scan of this span to be clean.
	QuietMinute = 60 * time.Second
	// StuckAfter: a group still there this long after its SIGINT is stuck.
	StuckAfter = 60 * time.Second
	// logTail is how much of agentsmith-run.log is read.
	logTail = 64 << 10
)

// The wrapper log is matched on line structure, never on substrings: the
// listener prints "<time>: Running job: <name>" and, after the job,
// "<time>: Job <name> completed with result: <Result>" on a line of its own.
// A job controls its own name, so a name that contains the completion phrase
// only ever sits inside its announcement line. No text from the log is
// stored or sent, and the log can only hold a stop back; the process list
// still has to agree.
var (
	logTimestamp  = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}Z: `)
	completedLine = regexp.MustCompile(`^Job (.*) completed with result: [A-Za-z]+$`)
)

const runningPrefix = "Running job: "

// LogState is what the wrapper log says.
type LogState struct {
	Size        int64 // file size
	InFlight    bool  // the last Running job: line has no completed line after it
	LastRunning int64 // absolute offset of the last Running job: line; -1 without one
}

// ReadRunLog reads at most the last 64 KiB of root/agentsmith-run.log. A
// missing log is an empty one.
func ReadRunLog(root string) (LogState, error) {
	state := LogState{LastRunning: -1}
	file, err := platform.OpenNoFollow(filepath.Join(root, "agentsmith-run.log"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return state, errors.New("managed runner log is not a regular file")
	}
	state.Size = info.Size()
	start := max(state.Size-logTail, 0)
	buf := make([]byte, state.Size-start)
	if _, err := file.ReadAt(buf, start); err != nil && !errors.Is(err, io.EOF) {
		return state, err
	}
	return parseRunLog(buf, start, state.Size), nil
}

func parseRunLog(buf []byte, start, size int64) LogState {
	state := LogState{Size: size, LastRunning: -1}
	offset := 0
	if start > 0 {
		// The tail starts inside a line: skip that partial line.
		nl := bytes.IndexByte(buf, '\n')
		if nl < 0 {
			return state
		}
		offset = nl + 1
	}
	var announced string
	var stamped bool
	for offset < len(buf) {
		end := bytes.IndexByte(buf[offset:], '\n')
		lineEnd := len(buf)
		if end >= 0 {
			lineEnd = offset + end
		}
		line := strings.TrimRight(string(buf[offset:lineEnd]), "\r")
		at := offset
		offset = lineEnd + 1
		body := line
		ts := logTimestamp.FindString(line)
		if ts != "" {
			body = line[len(ts):]
		}
		if name, ok := strings.CutPrefix(body, runningPrefix); ok {
			state.LastRunning, state.InFlight = start+int64(at), true
			announced, stamped = name, ts != ""
			continue
		}
		// Only a separate line that completes the announced job, in the
		// same form, ends it.
		if state.InFlight && (ts != "") == stamped {
			if m := completedLine.FindStringSubmatch(body); m != nil && m[1] == announced {
				state.InFlight = false
			}
		}
	}
	return state
}

// Drainer holds the in-memory part of a drain: idle counts, the quiet
// minute and the roots seen. Restarting the agent starts all of them again.
type Drainer struct {
	list func(context.Context) ([]Process, error) // the fresh check under the lock
	log  func(root string) (LogState, error)
	// verify returns the wrapper record when the pid record vouches for a
	// live group of exactly this root (pid and start time, own session and
	// group, run.sh of this root; on Linux also its cwd).
	verify func(ctx context.Context, root string) (wrapperPID, bool)
	// signal sends SIGINT to a verified process group. Drain sends nothing
	// else.
	signal func(pgid int) error
	// groupLive reports whether a reserved group still runs.
	groupLive func(rec wrapperPID, root string, scan Scan) bool
	// wrapperAlive is the keeper's liveness check of a managed wrapper.
	wrapperAlive func(ctx context.Context, root string) (bool, error)
	euid         func() int
	trust        func(string) error
	me           map[string]bool
	procHidden   func() (bool, error)
	isRunnerDir  func(string) bool

	// seenObserved: roots seen as observed (a listener, not managed) during
	// this drain, kept across an observed runner's update gap so its
	// wrappers don't restart the quiet minute (#122). Managed roots win.
	seenObserved map[string]bool
	idle         map[string]idleCount
	quietSince   time.Time
	known        map[string]bool
	limited      bool
	// rev is the drain the idle counts belong to.
	rev int64
}

type idleCount struct {
	n           int
	lastRunning int64
}

// NewDrainer returns a drainer on the real process table.
func NewDrainer() *Drainer {
	return &Drainer{
		list: ListProcesses, log: ReadRunLog,
		verify: verifyForStop, signal: func(pgid int) error { return signalVerifiedGroup(pgid, syscall.SIGINT) },
		groupLive: groupLive, wrapperAlive: wrapperAlive, euid: os.Geteuid,
		trust:      func(path string) error { return config.SystemTrust().CheckPath(path) },
		me:         CurrentUserNames(),
		procHidden: ProcHidden, isRunnerDir: HoldsListener,
	}
}

func verifyForStop(ctx context.Context, root string) (wrapperPID, bool) {
	rec, err := readWrapper(root)
	if err != nil {
		return wrapperPID{}, false
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ok, err := verifyWrapper(probe, root, rec)
	if err != nil || !ok || !cwdIs(rec.PID, root) {
		return wrapperPID{}, false
	}
	return rec, true
}

// groupLive: the reserved leader still runs with its start time, or the
// group exists and a listener for the root is still in the list.
func groupLive(rec wrapperPID, root string, scan Scan) bool {
	if cur, err := kernelProcess(rec.PID); err == nil && cur.start == rec.Start {
		return true
	}
	if alive, err := groupAlive(rec.PID); err != nil || !alive {
		return err != nil
	}
	key := physicalRoot(root)
	for _, p := range scan.Processes {
		if physicalRoot(p.Root) == key {
			return true
		}
	}
	return false
}

// DrainResult is the drainer's view of one tick.
type DrainResult struct {
	State       string // api.ReportDraining | ReportIdle | ReportDrained
	LimitedView bool
	// Launchers counts launchers that belong to no runner on the machine:
	// they hold "safe" back with no runner row to name them.
	Launchers int
}

// Tick handles one tick while the stored instruction holds the machine:
// it annotates local with each runner's drain state, may stop idle managed
// runners, and returns the machine's state. runnersOK is the heartbeat's
// runners_ok. cfg is agent.json as read at the start of the tick.
func (d *Drainer) Tick(ctx context.Context, now time.Time, home string, cfg config.Config, scan Scan, local []Local, runnersOK bool) DrainResult {
	if d.idle == nil {
		d.idle, d.known = map[string]idleCount{}, map[string]bool{}
	}
	held, _, err := cfg.DrainState()
	if err != nil || !held.Holds() {
		d.reset()
		d.seenObserved = nil
		return DrainResult{State: api.ReportServing}
	}
	if scan.Incomplete {
		d.ScanFailed()
		return DrainResult{State: api.ReportDraining, LimitedView: true}
	}
	if d.seenObserved == nil {
		d.seenObserved = map[string]bool{}
	}
	if held.Rev != d.rev {
		clear(d.idle)
		d.quietSince, d.rev = time.Time{}, held.Rev
	}
	for _, p := range scan.Processes {
		d.known[physicalRoot(p.Root)] = true
	}
	for _, m := range cfg.Managed {
		if root := ManagedRoot(home, m.Name); root != "" {
			d.known[physicalRoot(root)] = true
		}
	}
	for _, o := range cfg.Observe {
		if filepath.IsAbs(o.Root) {
			d.known[physicalRoot(o.Root)] = true
		}
	}
	launchers := FindLaunchers(scan.Lines, d.known, d.isRunnerDir)
	visible := runnersOK && Visible(scan, d.me, d.procHidden)
	d.limited = runnersOK && !visible

	// Observed runners (not created or adopted by this agent) never hold the
	// machine back: their listeners, workers and launchers are left out of
	// draining and the quiet minute. They are still listed, and never
	// signalled.
	observed := map[string]bool{}
	for _, r := range local {
		if !r.Managed {
			observed[physicalRoot(r.Root)] = true
			if r.Listener {
				d.seenObserved[physicalRoot(r.Root)] = true
			}
		}
	}
	for root := range d.seenObserved {
		observed[root] = true
	}
	for _, o := range cfg.Observe {
		if filepath.IsAbs(o.Root) {
			observed[physicalRoot(o.Root)] = true
		}
	}
	managedRoots := map[string]bool{}
	for _, r := range local {
		if r.Managed {
			delete(observed, physicalRoot(r.Root))
			managedRoots[physicalRoot(r.Root)] = true
		}
	}

	draining := false
	managedLive := false
	for i := range local {
		r := &local[i]
		key := physicalRoot(r.Root)
		launcher := launchers.Roots[key]
		ours := r.Managed && !r.Removing && d.euid() != 0 && ManagedRoot(home, filepath.Base(r.Root)) != "" &&
			physicalRoot(ManagedRoot(home, filepath.Base(r.Root))) == key && d.trust(r.Root) == nil
		if r.Managed {
			if alive, err := d.wrapperAlive(ctx, r.Root); err != nil || alive {
				managedLive = true
				launcher = true
			}
		}
		if !ours {
			r.Drain = notOurs(r, launcher)
			if (r.Drain == api.RunnerJob && r.Managed) || (r.Root == "" && r.Listener) {
				draining = true
			}
			continue
		}
		name := filepath.Base(r.Root)
		if res := held.Reservation(held.Rev, name); res != nil {
			d.reserved(ctx, now, home, cfg, held, res, r, scan)
			if r.Drain != api.RunnerStopped {
				draining = true
			}
			continue
		}
		logState, logErr := d.log(r.Root)
		prev, seen := d.idle[key]
		jobBetween := seen && logErr == nil && logState.LastRunning != prev.lastRunning
		switch {
		case r.Busy:
			r.Drain = api.RunnerJob
			delete(d.idle, key)
			draining = true
		case !r.Listener && !launcher:
			// Nothing of it runs: an old unfinished log entry cannot hold
			// it as a job.
			r.Drain = api.RunnerStopped
			delete(d.idle, key)
		case logErr != nil || logState.InFlight:
			r.Drain = api.RunnerJob
			delete(d.idle, key)
			draining = true
		case r.Listener:
			if _, vouched := d.verify(ctx, r.Root); !vouched {
				// A listener the pid record does not vouch for is not ours
				// to stop.
				r.Drain = api.RunnerListening
				delete(d.idle, key)
				continue
			}
			r.Drain = api.RunnerStopping
			draining = true
			next := idleCount{n: prev.n + 1, lastRunning: logState.LastRunning}
			if jobBetween {
				next.n = 0
			}
			d.idle[key] = next
			if next.n >= 2 {
				if d.stop(ctx, now, home, cfg, held, r, next.lastRunning) {
					delete(d.idle, key)
				}
			}
		case launcher:
			r.Drain = api.RunnerWrapper
			draining = true
			delete(d.idle, key)
		default:
			r.Drain = api.RunnerStopped
			delete(d.idle, key)
		}
	}

	// The quiet minute: every scan of the last 60 s clean.
	// Any Runner.Listener or Runner.Worker anywhere, counted from the raw
	// list (a worker without a listener too), any wrapper or launcher, or a
	// managed runner with a live wrapper, removing ones included.
	// Observed runners' processes and launchers are left out.
	clean := visible && !managedLive
	for _, p := range scan.Processes {
		if !observed[physicalRoot(p.Root)] {
			clean = false
		}
	}
	for i := range launchers.Procs {
		if !launchers.Observed(i, observed, managedRoots) {
			clean = false
		}
	}
	for _, r := range local {
		if (r.Managed && r.Drain != api.RunnerStopped) || (r.Root == "" && r.Listener) {
			clean = false
		}
	}
	if !clean {
		d.quietSince = time.Time{}
	} else if d.quietSince.IsZero() {
		d.quietSince = now
	}
	// Launcher processes that belong to no runner on the machine.
	roots := map[string]bool{}
	for _, r := range local {
		roots[physicalRoot(r.Root)] = true
	}
	orphans := 0
	for i, candidates := range launchers.Procs {
		owned := launchers.Observed(i, observed, managedRoots)
		for _, root := range candidates {
			owned = owned || roots[root]
		}
		if !owned {
			orphans++
		}
	}
	switch {
	case draining:
		return DrainResult{State: api.ReportDraining, LimitedView: d.limited, Launchers: orphans}
	case clean && now.Sub(d.quietSince) >= QuietMinute:
		return DrainResult{State: api.ReportDrained}
	}
	return DrainResult{State: api.ReportIdle, LimitedView: d.limited, Launchers: orphans}
}

// ScanFailed is a tick whose process list failed: the quiet minute and every
// idle count start again.
func (d *Drainer) ScanFailed() { d.reset() }

func (d *Drainer) reset() {
	clear(d.idle)
	d.quietSince, d.limited = time.Time{}, false
}

// notOurs is the state of a runner drain never signals.
func notOurs(r *Local, launcher bool) string {
	switch {
	case r.Busy:
		return api.RunnerJob
	case r.Listener:
		return api.RunnerListening
	case launcher:
		return api.RunnerWrapper
	}
	return api.RunnerStopped
}

// reserved reads the outcome of a stop on later ticks. It never signals.
func (d *Drainer) reserved(ctx context.Context, now time.Time, home string, cfg config.Config, held config.DrainState, res *config.StopReservation, r *Local, scan Scan) {
	at := res.At.UTC()
	r.SignalledAt = &at
	live := d.groupLive(wrapperPID{PID: res.PID, Start: res.Start}, r.Root, scan)
	switch {
	case !live && !r.Listener && !r.Busy:
		r.Drain = api.RunnerStopped
	case !res.Sent:
		r.Drain = api.RunnerUncertain
	case now.Sub(res.At) >= StuckAfter:
		r.Drain = api.RunnerStuck
	default:
		r.Drain = api.RunnerStopping
	}
	if r.Busy && r.Drain != api.RunnerStopped {
		// A job after the stop: shown as a job, and the stop as interrupted.
		r.Drain = api.RunnerJob
	}
	// Evidence of an interruption: a Running job: line since the reserved
	// log size, or a worker under that listener.
	interrupted := res.Interrupted || r.Busy
	if !interrupted {
		if st, err := d.log(r.Root); err == nil && st.LastRunning >= res.LogSize {
			interrupted = true
		}
	}
	r.Interrupted = interrupted
	if interrupted && !res.Interrupted {
		name := filepath.Base(r.Root)
		err := config.Locked(home, func(tx *config.Tx) error {
			cur, err := tx.Load()
			if err != nil || cur.MachineID != cfg.MachineID {
				return err
			}
			state, ok, err := cur.DrainState()
			if err != nil || !ok {
				return err
			}
			if stored := state.Reservation(res.Rev, name); stored != nil && !stored.Interrupted {
				stored.Interrupted = true
				// The server may already have acknowledged this stop without
				// the flag: report it again so the interruption is not lost.
				stored.Recorded = false
				if err := cur.SetDrainState(state); err != nil {
					return err
				}
				return tx.Save(cur)
			}
			return nil
		})
		if err != nil {
			log.Printf("could not record a possible interruption for managed runner %s", r.RootHash)
		}
	}
}

// stop is steps 5 and 6 of "Managed runners": under the per-root lock a
// fresh check, then under the config lock the reservation, one SIGINT, and
// the sent mark. It returns true when a reservation was written.
func (d *Drainer) stop(ctx context.Context, now time.Time, home string, cfg config.Config, held config.DrainState, r *Local, lastRunning int64) bool {
	name := filepath.Base(r.Root)
	lock, err := lockRunner(home, name)
	if err != nil {
		return false
	}
	defer lock.Close()

	key := physicalRoot(r.Root)
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	processes, err := d.list(probe)
	cancel()
	if err != nil {
		return false
	}
	listener := false
	for _, p := range processes {
		if physicalRoot(p.Root) != key {
			continue
		}
		if p.Worker {
			delete(d.idle, key)
			return false
		}
		listener = true
	}
	if !listener {
		return false
	}
	logState, err := d.log(r.Root)
	if err != nil || logState.InFlight || logState.LastRunning != lastRunning {
		delete(d.idle, key)
		return false
	}
	rec, ok := d.verify(ctx, r.Root)
	if !ok {
		return false
	}

	reserved := false
	err = config.Locked(home, func(tx *config.Tx) error {
		cur, err := tx.Load()
		if err != nil {
			return err
		}
		state, ok, err := cur.DrainState()
		if err != nil || !ok || cur.MachineID != cfg.MachineID || !state.Holds() || state.Rev != held.Rev ||
			state.Reservation(held.Rev, name) != nil {
			return err
		}
		managed := false
		for _, m := range cur.Managed {
			if m.Name == name && m.State != config.Removing {
				managed = true
			}
		}
		if !managed {
			return nil
		}
		state.Stops = append(state.Stops, config.StopReservation{
			Rev: held.Rev, Runner: name, PID: rec.PID, Start: rec.Start, At: now.UTC(), LogSize: logState.Size, RootHash: r.RootHash,
		})
		if err := cur.SetDrainState(state); err != nil {
			return err
		}
		if err := tx.Save(cur); err != nil {
			return err // no reservation, no signal; the next tick may try again
		}
		reserved = true
		if err := d.signal(rec.PID); err != nil {
			// Whether it went out is unknown: the stop stays uncertain and
			// is never retried.
			log.Printf("drain: signal to managed runner %s failed", r.RootHash)
			return nil
		}
		state.Stops[len(state.Stops)-1].Sent = true
		if err := cur.SetDrainState(state); err != nil {
			return err
		}
		return tx.Save(cur)
	})
	if err != nil {
		log.Printf("drain: could not record the stop of managed runner %s", r.RootHash)
	}
	if reserved {
		log.Printf("drain: stopped idle managed runner %s with one SIGINT", r.RootHash)
		at := now.UTC()
		r.SignalledAt = &at
	}
	return reserved
}
