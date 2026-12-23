package jobusage

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

var t0 = time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)

// host is a fake cgroup tree with one runner's unit, or several.
type host struct {
	tb     testing.TB
	root   string
	m      *Meter
	now    time.Time
	starts map[int]time.Time
}

func unitOf(hash string) string { return "actions.runner.acme-web." + hash + ".service" }

func newHost(tb testing.TB) *host {
	log.SetOutput(io.Discard)
	tb.Cleanup(func() { log.SetOutput(os.Stderr) })
	h := &host{tb: tb, root: tb.TempDir(), now: t0, starts: map[int]time.Time{}}
	h.restart()
	return h
}

// restart is a new agent process.
func (h *host) restart() {
	h.m = NewAt(h.root, func(local []runner.Local) map[string]string {
		out := map[string]string{}
		for _, r := range local {
			out[r.RootHash] = unitOf(r.RootHash)
		}
		return out
	}, func(pid int) (time.Time, error) {
		if at, ok := h.starts[pid]; ok {
			return at, nil
		}
		return time.Time{}, errors.New("no such process")
	})
}

func (h *host) dir(hash string) string {
	return filepath.Join(h.root, "system.slice", unitOf(hash))
}

// write sets cgroup files; an empty value removes one.
func (h *host) write(hash string, files map[string]string) {
	h.tb.Helper()
	if err := os.MkdirAll(h.dir(hash), 0o700); err != nil {
		h.tb.Fatal(err)
	}
	for name, v := range files {
		path := filepath.Join(h.dir(hash), name)
		if v == "" {
			_ = os.Remove(path)
			continue
		}
		if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
			h.tb.Fatal(err)
		}
	}
}

// use sets the counters: CPU seconds, memory now and its peak, and bytes
// read and written on each of two disks.
func (h *host) use(cpuS float64, mem, peak, read, written int) {
	h.tb.Helper()
	h.write("aaaaaaaaaaaa", map[string]string{
		"cpu.stat":            fmt.Sprintf("usage_usec %d\nuser_usec 1\nsystem_usec 1\n", int(cpuS*1e6)),
		"memory.current":      fmt.Sprintln(mem),
		"memory.peak":         fmt.Sprintln(peak),
		"memory.swap.current": "0\n",
		"memory.swap.peak":    "0\n",
		"io.stat":             fmt.Sprintf("8:0 rbytes=%d wbytes=%d rios=1 wios=1 dbytes=0 dios=0\n8:16 rbytes=%d wbytes=%d rios=1 wios=1 dbytes=0 dios=0\n", read, written, read, written),
		"cgroup.procs":        "100\n200\n300\n",
	})
}

// tick moves 10 s on with the runner's Worker at pid (0: idle).
func (h *host) tick(pid int) []api.JobUsage {
	h.now = h.now.Add(10 * time.Second)
	h.m.Tick(h.now, []runner.Local{{Root: "/runners/a", WorkerPID: pid,
		RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-a", GitHubRunnerID: 7, Listener: true, Busy: pid != 0}}})
	return h.m.Pending()
}

func (h *host) one(recs []api.JobUsage) api.JobUsage {
	h.tb.Helper()
	if len(recs) != 1 {
		h.tb.Fatalf("%d records, want 1: %+v", len(recs), recs)
	}
	return recs[0]
}

// job runs one measured job of two ticks and leaves the runner idle.
func (h *host) job(pid int) {
	h.starts[pid] = h.now.Add(4 * time.Second)
	h.tick(pid)
	h.tick(pid)
	h.tick(0)
}

func TestIntervalStart(t *testing.T) {
	h := newHost(t)
	h.use(100, 50, 900, 10, 10)
	if got := h.tick(0); len(got) != 0 {
		t.Fatalf("idle queued %+v", got)
	}
	// The Worker began 4 s after the last idle read; what it used before the
	// tick that saw it counts, and its start is the process's.
	h.starts[200] = h.now.Add(4*time.Second + 123*time.Millisecond)
	h.use(106, 300, 900, 30, 60)
	if got := h.tick(200); len(got) != 0 {
		t.Fatalf("a running job was queued: %+v", got)
	}
	h.use(106, 60, 900, 30, 60)
	got := h.one(h.tick(0))
	if !got.StartedAt.Equal(h.starts[200]) || got.CPUS != 6 || *got.DiskReadBytes != 40 || *got.DiskWrittenBytes != 100 {
		t.Fatalf("%+v", got)
	}
	if got.RootHash != "aaaaaaaaaaaa" || got.Name != "build-1-a" || got.GitHubRunnerID != 7 || got.Seq != 1 || got.Partial {
		t.Fatalf("%+v", got)
	}
	if cores := 6 / 5.877; got.PeakCores < cores-0.01 || got.PeakCores > cores+0.01 {
		t.Fatalf("peak cores %v, want %v: over the Worker's own time", got.PeakCores, cores)
	}
}

func TestIntervalTickAndEnd(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[200] = h.now
	h.use(10, 300, 900, 0, 0) // 1 core
	h.tick(200)
	h.use(50, 700, 900, 0, 0) // 4 cores
	h.tick(200)
	h.use(60, 200, 900, 0, 5)
	h.tick(200)
	h.use(65, 55, 900, 0, 7)
	got := h.one(h.tick(0))
	if got.CPUS != 65 || got.PeakCores != 4 || !got.EndedAt.Equal(h.now) || *got.DiskWrittenBytes != 14 {
		t.Fatalf("%+v", got)
	}
	// memory.peak is another job's and did not rise: the highest sample, said so.
	if got.MemPeak != 700 || !got.MemPeakSampled || got.MemAvg != 400 {
		t.Fatalf("memory %+v", got)
	}
	// No swap was ever used: 0 is the kernel's own peak, not a sample.
	if got.SwapPeak == nil || *got.SwapPeak != 0 || got.SwapPeakSampled {
		t.Fatalf("swap %+v", got)
	}
}

func TestPeakThatRoseIsExact(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[200] = h.now
	h.use(1, 800, 1500, 0, 0)
	h.write("aaaaaaaaaaaa", map[string]string{"memory.swap.current": "20", "memory.swap.peak": "64"})
	h.tick(200)
	h.use(1, 50, 1600, 0, 0) // rose again before the Worker left
	h.write("aaaaaaaaaaaa", map[string]string{"memory.swap.current": "0", "memory.swap.peak": "64"})
	got := h.one(h.tick(0))
	if got.MemPeak != 1600 || got.MemPeakSampled || *got.SwapPeak != 64 || got.SwapPeakSampled {
		t.Fatalf("%+v", got)
	}
}

// A kernel or unit that does not count something leaves it out, never 0.
func TestUncountedIsAbsent(t *testing.T) {
	h := newHost(t)
	bare := func(cpu float64) {
		h.use(cpu, 500, 0, 0, 0)
		h.write("aaaaaaaaaaaa", map[string]string{"io.stat": "", "memory.peak": "", "memory.swap.current": "", "memory.swap.peak": ""})
	}
	bare(0)
	h.tick(0)
	h.starts[200] = h.now
	bare(5)
	h.tick(200)
	got := h.one(h.tick(0))
	if got.DiskReadBytes != nil || got.DiskWrittenBytes != nil || got.SwapPeak != nil || got.MemPeak != 500 || !got.MemPeakSampled || got.Partial || got.CPUS != 5 {
		t.Fatalf("%+v", got)
	}
}

func TestRestartDrops(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[200] = h.now
	h.use(10, 50, 900, 0, 0)
	h.tick(200)
	h.restart()
	h.tick(200)
	h.tick(200)
	if got := h.tick(0); len(got) != 0 || h.m.unmeasured != 1 {
		t.Fatalf("records %+v, unmeasured %d", got, h.m.unmeasured)
	}
	h.job(300) // the next one is measured
	h.one(h.m.Pending())
}

func TestReadFail(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[200] = h.now
	h.use(10, 50, 900, 0, 0)
	h.tick(200)
	h.write("aaaaaaaaaaaa", map[string]string{"cpu.stat": "garbage"})
	h.tick(200)
	h.use(30, 50, 900, 0, 0)
	h.tick(200)
	if got := h.one(h.tick(0)); !got.Partial || got.CPUS != 30 {
		t.Fatalf("%+v", got)
	}

	// The unit goes away with its job, and so does the runner.
	h.m.Forget()
	h.job(300)
	h.m.Forget()
	h.starts[200] = h.now
	h.use(35, 50, 900, 0, 0)
	h.tick(200)
	if err := os.RemoveAll(h.dir("aaaaaaaaaaaa")); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(10 * time.Second)
	h.m.Tick(h.now, nil)
	if got := h.one(h.m.Pending()); !got.Partial || got.CPUS != 5 || len(h.m.runners) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A unit restarted during a job starts its counters again.
func TestCounterReset(t *testing.T) {
	h := newHost(t)
	h.use(1000, 50, 900, 500, 500)
	h.tick(0)
	h.starts[200] = h.now
	h.use(1010, 50, 900, 500, 500)
	h.tick(200)
	h.use(3, 50, 60, 1, 1)
	if got := h.one(h.tick(0)); !got.Partial || got.CPUS != 13 || *got.DiskReadBytes != 2 {
		t.Fatalf("%+v", got)
	}
}

// Two jobs back to back within one tick: the first ends where the second
// began, and nothing is counted twice.
func TestBackToBackJobs(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[200] = h.now
	h.use(10, 50, 900, 0, 0)
	h.tick(200)
	h.starts[300] = h.now.Add(7 * time.Second)
	h.use(18, 50, 900, 0, 0)
	h.tick(300)
	h.use(20, 50, 900, 0, 0)
	got := h.tick(0)
	if len(got) != 2 || !got[0].EndedAt.Equal(h.starts[300]) || !got[1].StartedAt.Equal(h.starts[300]) || got[0].CPUS != 18 || got[1].CPUS != 2 || got[1].Seq != 2 {
		t.Fatalf("%+v", got)
	}
}

// A peak that rose in the read the next Worker is already in may be the next
// job's: the first job keeps the peak from before it, marked sampled.
func TestBackToBackPeak(t *testing.T) {
	for name, tc := range map[string]struct {
		alone, shared int // memory.peak while the first job ran alone, then with the next Worker there
		want          uint64
		sampled       bool
	}{
		"rose only while alone": {1500, 1500, 1500, false},
		"rose in the handover":  {900, 5000, 300, true},
		"rose in both":          {1500, 5000, 1500, true},
		"an earlier job's peak": {900, 900, 300, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			read := func(peak int) {
				h.use(1, 300, peak, 0, 0)
				h.write("aaaaaaaaaaaa", map[string]string{"memory.swap.current": "300", "memory.swap.peak": fmt.Sprint(peak)})
			}
			read(900)
			h.tick(0)
			h.starts[200] = h.now
			read(tc.alone)
			h.tick(200)
			h.starts[300] = h.now.Add(7 * time.Second)
			read(tc.shared)
			got := h.one(h.tick(300))
			if got.MemPeak != tc.want || got.MemPeakSampled != tc.sampled || *got.SwapPeak != tc.want || got.SwapPeakSampled != tc.sampled {
				t.Fatalf("memory %d %v, swap %d %v, want %d %v", got.MemPeak, got.MemPeakSampled, *got.SwapPeak, got.SwapPeakSampled, tc.want, tc.sampled)
			}
		})
	}
}

// A runner started by hand is not in its unit's cgroup, a Worker already
// gone has no start, and old counters may hold another job: never guessed.
func TestNeverGuessed(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	h.starts[999] = h.now
	h.tick(999)
	h.tick(0)
	h.tick(300) // no start time
	h.tick(0)
	h.now = h.now.Add(2 * time.Minute)
	h.starts[200] = h.now
	h.tick(200)
	if got := h.tick(0); len(got) != 0 || h.m.unmeasured != 3 {
		t.Fatalf("records %+v, unmeasured %d", got, h.m.unmeasured)
	}
}

func TestQueueIsBounded(t *testing.T) {
	h := newHost(t)
	h.use(0, 50, 900, 0, 0)
	h.tick(0)
	for range maxQueue + 3 {
		h.job(200)
	}
	if len(h.m.queue) != maxQueue || h.m.queue[0].Seq != 4 || h.m.dropped != 3 {
		t.Fatalf("queue %d from %d, dropped %d", len(h.m.queue), h.m.queue[0].Seq, h.m.dropped)
	}
	sent := h.m.Pending()
	if len(sent) != api.MaxJobUsage {
		t.Fatalf("%d records in one heartbeat", len(sent))
	}
	// The server is done with only some of them.
	h.m.Sent(sent, sent[9].Seq)
	if got := h.m.Pending(); got[0].Seq != sent[10].Seq || len(h.m.queue) != maxQueue-10 {
		t.Fatalf("next %d, queue %d", got[0].Seq, len(h.m.queue))
	}
}

// BenchmarkTick is one 10 s tick over 6 runners, half of them busy.
func BenchmarkTick(b *testing.B) {
	h := newHost(b)
	h.use(100, 50, 900, 10, 10)
	files := map[string]string{}
	for _, f := range []string{"cpu.stat", "memory.current", "memory.peak", "memory.swap.current", "memory.swap.peak", "io.stat", "cgroup.procs"} {
		data, err := os.ReadFile(filepath.Join(h.dir("aaaaaaaaaaaa"), f))
		if err != nil {
			b.Fatal(err)
		}
		files[f] = string(data)
	}
	h.starts[200] = t0
	var local []runner.Local
	for i := range 6 {
		hash := fmt.Sprintf("bbbbbbbbbbb%d", i)
		h.write(hash, files)
		local = append(local, runner.Local{WorkerPID: 200 * (i % 2), RunnerState: api.RunnerState{RootHash: hash}})
	}
	now := t0
	b.ReportAllocs()
	for b.Loop() {
		now = now.Add(10 * time.Second)
		h.m.Tick(now, local)
	}
}
