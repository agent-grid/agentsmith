// Package jobusage measures what each CI job uses on a Linux runner that has
// its own systemd unit, from the unit's cgroup v2 files (SPEC.md §3.3 "Usage
// per job"). It only reads: nothing under /sys/fs/cgroup is written, and no
// runner directory is opened.
package jobusage

import (
	"bytes"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

const (
	// maxQueue bounds the records kept until the server stored them.
	maxQueue = 200
	// maxBaselineAge: counters read longer ago may hold another job's work.
	maxBaselineAge = time.Minute
	// unitRefresh is how often the unit files are read again when no new
	// runner appeared.
	unitRefresh = 5 * time.Minute
)

// Meter follows every runner's Runner.Worker and queues one record per busy
// interval. It is not safe for concurrent use; a nil Meter does nothing.
type Meter struct {
	cgroups string // the cgroup v2 mount
	units   func([]runner.Local) map[string]string
	started func(pid int) (time.Time, error)

	runners map[string]*tracked // by root hash
	unitsAt time.Time
	queue   []api.JobUsage
	seq     int64
	// unmeasured counts intervals given up, dropped records lost to a full
	// queue; both are logged as they happen.
	unmeasured, dropped int
}

type tracked struct {
	unit   string // "" without one: not measured
	last   counters
	lastAt time.Time // zero before the first good read
	cur    *interval
}

// interval is one Worker's life. lost: it can't be measured (the counters
// from before it are unknown), so nothing is reported for it.
type interval struct {
	pid  int
	lost bool
	rec  api.JobUsage

	usec, read, written  uint64
	base, last           counters // before the Worker, and the newest good read
	memMax, swapMax, sum uint64   // of the samples of memory.current
	samples              uint64
	noDisk, noSwap       bool
	memRose, swapRose    bool // the peak rose in the read shared with the next job
}

// counters is one read of a unit's cgroup files. Swap and disk are nil when
// the kernel does not count them for the unit, the peaks on kernels without
// them (memory.peak: 5.19, memory.swap.peak: 6.5).
type counters struct {
	usec, mem      uint64
	memPeak        *uint64
	swap, swapPeak *uint64
	read, written  uint64
	hasDisk        bool
}

// NewAt is a Meter over the cgroup v2 mount at cgroups. units maps runners to
// their systemd units by root hash; started is when a process started.
func NewAt(cgroups string, units func([]runner.Local) map[string]string, started func(int) (time.Time, error)) *Meter {
	return &Meter{cgroups: cgroups, units: units, started: started, runners: map[string]*tracked{}}
}

// Tick takes one complete runner snapshot. A failed or incomplete scan must
// not reach it: a runner missing from local has no Worker.
func (m *Meter) Tick(now time.Time, local []runner.Local) {
	if m == nil {
		return
	}
	m.track(now, local)
	seen := map[string]bool{}
	for _, r := range local {
		seen[r.RootHash] = true
		if t := m.runners[r.RootHash]; t.unit != "" {
			m.tick(now, t, r)
		}
	}
	for hash, t := range m.runners {
		if !seen[hash] {
			if t.unit != "" {
				m.tick(now, t, runner.Local{})
			}
			delete(m.runners, hash)
		}
	}
}

// track adds new runners and looks up units.
func (m *Meter) track(now time.Time, local []runner.Local) {
	fresh := now.Sub(m.unitsAt) >= unitRefresh || now.Before(m.unitsAt)
	for _, r := range local {
		if m.runners[r.RootHash] == nil {
			m.runners[r.RootHash] = &tracked{}
			fresh = true
		}
	}
	if !fresh {
		return
	}
	m.unitsAt = now
	units := m.units(local)
	for _, r := range local {
		// A unit is never swapped under a running interval.
		if t := m.runners[r.RootHash]; t.cur == nil && t.unit != units[r.RootHash] {
			*t = tracked{unit: units[r.RootHash]}
		}
	}
}

func (m *Meter) tick(now time.Time, t *tracked, r runner.Local) {
	dir := filepath.Join(m.cgroups, "system.slice", t.unit)
	c, err := readCounters(dir)
	begins := r.WorkerPID != 0 && (t.cur == nil || t.cur.pid != r.WorkerPID)
	var start time.Time
	var startErr error
	if begins {
		start, startErr = m.started(r.WorkerPID)
	}
	if t.cur != nil {
		if err != nil {
			t.cur.rec.Partial = true
		} else {
			before := t.cur.last
			t.cur.add(t.last, c, now.Sub(t.lastAt))
			if begins {
				t.cur.handOver(before, c)
			} else if r.WorkerPID != 0 {
				t.cur.sample(c)
			}
		}
		if begins || r.WorkerPID == 0 {
			// The next job may have begun before this tick.
			end := now
			if begins && startErr == nil && start.Before(now) {
				end = start
			}
			m.finish(t.cur, end)
			t.cur = nil
			// The next job starts from this read, or can't be measured.
			t.last, t.lastAt = c, now
			if err != nil {
				t.lastAt = time.Time{}
			}
		}
	}
	// A job's baseline is the read before this one, made while the runner was
	// idle, so the Worker's first seconds count.
	if begins {
		t.cur = m.begin(now, t, r, dir, start, startErr)
		if !t.cur.lost {
			if err != nil {
				t.cur.rec.Partial = true
			} else {
				since := t.lastAt
				if start.After(since) {
					since = start
				}
				t.cur.add(t.last, c, now.Sub(since))
				t.cur.sample(c)
			}
		}
	}
	if err == nil {
		t.last, t.lastAt = c, now
	}
}

// begin starts r's interval, lost when its baseline is unknown.
func (m *Meter) begin(now time.Time, t *tracked, r runner.Local, dir string, start time.Time, startErr error) *interval {
	cur := &interval{pid: r.WorkerPID, base: t.last, last: t.last}
	if startErr != nil || t.lastAt.IsZero() || now.Sub(t.lastAt) > maxBaselineAge || !holds(dir, r.WorkerPID) {
		cur.lost = true
		m.unmeasured++
		log.Printf("job usage: a job is not measured: it began before the agent's first look at the runner, or its cgroup could not be read (%d so far)", m.unmeasured)
		return cur
	}
	cur.rec = api.JobUsage{RootHash: r.RootHash, Name: r.Name, GitHubRunnerID: r.GitHubRunnerID,
		StartedAt: start.UTC().Truncate(time.Millisecond)}
	return cur
}

// add counts what was used between two reads.
func (cur *interval) add(prev, c counters, elapsed time.Duration) {
	delta := func(from, to uint64) uint64 {
		if to < from { // a new cgroup: the unit was restarted
			cur.rec.Partial = true
			return to
		}
		return to - from
	}
	used := delta(prev.usec, c.usec)
	cur.usec += used
	cores := float64(used) / 1e6 / max(elapsed, time.Second).Seconds()
	cur.rec.PeakCores = max(cur.rec.PeakCores, cores)
	if prev.hasDisk && c.hasDisk {
		cur.read += delta(prev.read, c.read)
		cur.written += delta(prev.written, c.written)
	} else {
		cur.noDisk = true
	}
	cur.noSwap = cur.noSwap || c.swap == nil
	cur.last = c
}

// sample takes the memory in use while the Worker runs.
func (cur *interval) sample(c counters) {
	cur.memMax = max(cur.memMax, c.mem)
	cur.sum += c.mem
	cur.samples++
	if c.swap != nil {
		cur.swapMax = max(cur.swapMax, *c.swap)
	}
}

// handOver keeps the peaks from before a read the next Worker is already in: a
// peak that rose in it may be either job's, so this job's may be higher.
func (cur *interval) handOver(before, c counters) {
	rose := func(from, to *uint64) bool { return from != nil && to != nil && *to > *from }
	cur.memRose, cur.swapRose = rose(before.memPeak, c.memPeak), rose(before.swapPeak, c.swapPeak)
	cur.last.memPeak, cur.last.swapPeak = before.memPeak, before.swapPeak
}

// peak is the kernel's peak when it rose during the interval: only then is
// it the interval's own. Otherwise the highest sample, exact only if the
// lifetime peak is no higher.
func peak(before, after *uint64, sampled uint64) (value uint64, isSampled bool) {
	if before != nil && after != nil && *after > *before {
		return *after, false
	}
	return sampled, after == nil || sampled < *after
}

// finish queues the interval's record.
func (m *Meter) finish(cur *interval, end time.Time) {
	if cur.lost {
		return
	}
	rec := cur.rec
	rec.EndedAt = end.UTC().Truncate(time.Millisecond)
	if rec.EndedAt.Before(rec.StartedAt) {
		rec.EndedAt = rec.StartedAt // the clock was set back
	}
	rec.CPUS = float64(cur.usec) / 1e6
	rec.MemPeak, rec.MemPeakSampled = peak(cur.base.memPeak, cur.last.memPeak, cur.memMax)
	rec.MemPeakSampled = rec.MemPeakSampled || cur.memRose
	if cur.samples > 0 {
		rec.MemAvg = cur.sum / cur.samples
	}
	if !cur.noSwap {
		var v uint64
		v, rec.SwapPeakSampled = peak(cur.base.swapPeak, cur.last.swapPeak, cur.swapMax)
		rec.SwapPeakSampled = rec.SwapPeakSampled || cur.swapRose
		rec.SwapPeak = &v
	}
	if !cur.noDisk {
		rec.DiskReadBytes, rec.DiskWrittenBytes = &cur.read, &cur.written
	}
	m.seq++
	rec.Seq = m.seq
	if len(m.queue) == maxQueue {
		m.queue = append(m.queue[:0], m.queue[1:]...)
		m.dropped++
		log.Printf("job usage: the queue is full, dropped its oldest record (%d so far)", m.dropped)
	}
	m.queue = append(m.queue, rec)
}

// Pending is what the next heartbeat carries, oldest first.
func (m *Meter) Pending() []api.JobUsage {
	if m == nil {
		return nil
	}
	return slices.Clone(m.queue[:min(len(m.queue), api.MaxJobUsage)])
}

// Sent takes an accepted heartbeat's answer: the records up to the
// acknowledged one are forgotten. A server that answers without one does not
// know job usage, so what was sent is dropped.
func (m *Meter) Sent(sent []api.JobUsage, recorded int64) {
	if m == nil || len(sent) == 0 {
		return
	}
	upTo := sent[len(sent)-1].Seq
	if recorded > 0 {
		upTo = min(upTo, recorded)
	}
	m.queue = slices.DeleteFunc(m.queue, func(r api.JobUsage) bool { return r.Seq <= upTo })
}

// Forget drops the queue: its records belong to another enrollment.
func (m *Meter) Forget() {
	if m != nil {
		m.queue = nil
	}
}

func readCounters(dir string) (counters, error) {
	var c counters
	data, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return c, err
	}
	usage, ok := field(data, "usage_usec ")
	if !ok {
		return c, errors.New("no usage_usec in cpu.stat")
	}
	c.usec = usage
	mem, err := readNumber(dir, "memory.current")
	if err != nil {
		return c, err
	}
	if mem == nil {
		return c, errors.New("memory is not counted")
	}
	c.mem = *mem
	for name, to := range map[string]**uint64{"memory.peak": &c.memPeak, "memory.swap.current": &c.swap, "memory.swap.peak": &c.swapPeak} {
		if *to, err = readNumber(dir, name); err != nil {
			return c, err
		}
	}
	data, err = os.ReadFile(filepath.Join(dir, "io.stat"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	c.hasDisk = err == nil
	for part := range strings.FieldsSeq(string(data)) {
		if v, ok := strings.CutPrefix(part, "rbytes="); ok {
			n, _ := strconv.ParseUint(v, 10, 64)
			c.read += n
		} else if v, ok := strings.CutPrefix(part, "wbytes="); ok {
			n, _ := strconv.ParseUint(v, 10, 64)
			c.written += n
		}
	}
	return c, nil
}

// readNumber is nil for a file this kernel or unit does not have.
func readNumber(dir, name string) (*uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return &n, err
}

func field(data []byte, prefix string) (uint64, bool) {
	for line := range bytes.Lines(data) {
		if v, ok := bytes.CutPrefix(line, []byte(prefix)); ok {
			n, err := strconv.ParseUint(string(bytes.TrimSpace(v)), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// holds reports whether the unit's cgroup runs pid: a runner started by hand
// next to its unit is not in it.
func holds(dir string, pid int) bool {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return false
	}
	want := strconv.Itoa(pid)
	for f := range strings.FieldsSeq(string(data)) {
		if f == want {
			return true
		}
	}
	return false
}
