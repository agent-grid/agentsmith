package stats

import (
	"context"
	"errors"
	"os"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/shirou/gopsutil/v4/process"
)

// feed steps a meter through readings of two cores, busy given in percent.
type feed struct {
	m  *cpuMeter
	at time.Time
	r  cpuReading
}

func newFeed(cores int) *feed {
	f := &feed{at: time.Now(), r: cpuReading{waits: true, runnable: -1, cores: make([]cpuTicks, cores)}}
	f.m = &cpuMeter{read: func(r *cpuReading) error {
		cores := append(r.cores[:0], f.r.cores...)
		*r = f.r
		r.cores = cores
		return nil
	}}
	f.m.step(f.at)
	return f
}

func (f *feed) after(d time.Duration, runnable int, busy ...float64) {
	f.at = f.at.Add(d)
	f.r.runnable = runnable
	for i, b := range busy {
		c := cpuTicks{user: b * d.Seconds(), idle: (100 - b) * d.Seconds()}
		f.r.cores[i].add(c)
		f.r.total.add(c)
	}
	f.m.step(f.at)
}

func TestCPUMeterAggregates(t *testing.T) {
	f := newFeed(2)
	if f.m.take() != nil {
		t.Fatal("stats without a second reading")
	}
	f.after(time.Second, 3, 100, 100) // saturated
	f.after(time.Second, 9, 100, 0)
	f.after(2*time.Second, 1, 0, 0) // late: counts twice
	got := f.m.take()
	want := &api.CPUStats{Seconds: 4, MaxPct: 100, SaturatedPct: 25, UserPct: 37.5, IOWaitPct: new(0.0), StealPct: new(0.0),
		CoresAvg: []int{50, 25}, CoresMax: []int{100, 100}, RunQueueMax: new(9)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	// The next interval starts from nothing.
	f.after(time.Second, -1, 20, 40)
	if got = f.m.take(); got.MaxPct != 30 || got.SaturatedPct != 0 || got.RunQueueMax != nil || !reflect.DeepEqual(got.CoresMax, []int{20, 40}) {
		t.Fatalf("second interval %+v", got)
	}
}

func TestCPUMeterThreshold(t *testing.T) {
	f := newFeed(1)
	f.after(time.Second, -1, 94)
	f.after(time.Second, -1, 95)
	if got := f.m.take(); got.SaturatedPct != 50 {
		t.Fatalf("saturated %v, want 50", got.SaturatedPct)
	}
}

func TestCPUMeterDiscards(t *testing.T) {
	for name, act := range map[string]func(*feed){
		"no time passed":  func(f *feed) { f.after(100*time.Millisecond, 5, 100) },
		"a long gap":      func(f *feed) { f.after(time.Minute, 5, 100) },
		"counters halted": func(f *feed) { f.after(time.Second, 5, []float64{}...) },
		"counters reset": func(f *feed) {
			f.r.total, f.r.cores[0] = cpuTicks{}, cpuTicks{}
			f.after(time.Second, 5)
		},
		"a core appears": func(f *feed) {
			f.r.cores = append(f.r.cores, cpuTicks{user: 5000})
			f.r.total.user += 5000
			f.after(time.Second, 5, 10, 10)
		},
		"a failed read": func(f *feed) {
			read := f.m.read
			f.m.read = func(*cpuReading) error { return errors.New("no counters") }
			f.after(time.Second, 5, 100)
			f.m.read = read
			f.after(time.Second, 5, 100)
		},
	} {
		f := newFeed(1)
		f.after(time.Second, -1, 50)
		f.m.take()
		act(f)
		if got := f.m.take(); got != nil {
			t.Errorf("%s: %+v, want none", name, got)
		}
		f.after(time.Second, -1, 40)
		if got := f.m.take(); got == nil || got.MaxPct > 100 {
			t.Errorf("%s: no reading after it (%+v)", name, got)
		}
	}
}

// Only one counter going back would leave a false share of the others.
func TestCPUTicksGoingBack(t *testing.T) {
	was := cpuTicks{user: 1000, system: 1000, steal: 1000, iowait: 1000, idle: 1000}
	for name, tc := range map[string]struct {
		change cpuTicks
		ok     bool
		busy   float64
	}{
		"idle back, user on":     {cpuTicks{user: 1, idle: -1}, false, 0},
		"idle wrapped":           {cpuTicks{user: 40, idle: -1000}, false, 0},
		"user back":              {cpuTicks{user: -1, idle: 100}, false, 0},
		"system back":            {cpuTicks{system: -5, user: 100}, false, 0},
		"steal back":             {cpuTicks{steal: -5, user: 100}, false, 0},
		"nothing moved":          {cpuTicks{}, false, 0},
		"iowait became idle":     {cpuTicks{user: 25, iowait: -100, idle: 175}, true, 25},
		"idle became iowait":     {cpuTicks{user: 25, iowait: 175, idle: -100}, true, 25},
		"more iowait back":       {cpuTicks{user: 25, iowait: -100, idle: 50}, false, 0},
		"a full second, no idle": {cpuTicks{user: 100}, true, 100},
	} {
		now := was
		now.add(tc.change)
		d, ok := now.since(was)
		if ok != tc.ok || ok && (d.busyPct() != tc.busy || d.iowait < 0 || d.idle < 0) {
			t.Errorf("%s: %+v %v", name, d, ok)
		}
	}
}

// The meter leaves such a reading out: no false max, no saturated time.
func TestCPUMeterSkipsCounterGoingBack(t *testing.T) {
	f := newFeed(2)
	f.after(time.Second, -1, 20, 20)
	f.r.total.idle -= 500 // and the cores with it
	f.r.cores[0].idle -= 500
	f.after(time.Second, -1, 20, 20)
	f.after(time.Second, -1, 20, 20)
	got := f.m.take()
	if got.Seconds != 2 || got.MaxPct != 20 || got.SaturatedPct != 0 || !reflect.DeepEqual(got.CoresMax, []int{20, 20}) {
		t.Fatalf("total: %+v", got)
	}
	// One core alone: only that core skips the reading.
	f.after(time.Second, -1, 20, 40)
	f.r.cores[0].idle -= 500
	f.after(time.Second, -1, 20, 40)
	if got = f.m.take(); got.Seconds != 2 || got.MaxPct != 30 || !reflect.DeepEqual(got.CoresMax, []int{20, 40}) {
		t.Fatalf("one core: %+v", got)
	}
	// A core without any reading is unknown, not 0.
	f.r.cores[0].idle -= 500
	f.after(time.Second, -1, 20, 40)
	if got = f.m.take(); got.CoresAvg != nil || got.MaxPct != 30 {
		t.Fatalf("no reading of a core: %+v", got)
	}
}

func TestCPUMeterCoreCountChanges(t *testing.T) {
	f := newFeed(2)
	f.after(time.Second, -1, 100, 100)
	f.r.cores = f.r.cores[:1]
	f.after(time.Second, -1, 10)
	f.after(time.Second, -1, 20)
	if got := f.m.take(); got.MaxPct != 100 || !reflect.DeepEqual(got.CoresAvg, []int{20}) || !reflect.DeepEqual(got.CoresMax, []int{20}) {
		t.Fatalf("got %+v", got)
	}
	f = newFeed(api.MaxCores + 1)
	f.after(time.Second, -1, 100)
	if got := f.m.take(); got.CoresAvg != nil || got.CoresMax != nil || got.MaxPct == 0 {
		t.Fatalf("too many cores: %d lists", len(got.CoresAvg))
	}
}

// The real counters of this OS.
func TestCPUReader(t *testing.T) {
	read := newCPUReader()
	var a, b cpuReading
	if err := read(&a); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := read(&b); err != nil {
		t.Fatal(err)
	}
	if d, ok := b.total.since(a.total); !ok {
		t.Fatalf("counters did not advance: %+v", d)
	}
	if len(b.cores) == 0 || b.waits != (runtime.GOOS == "linux") || (b.runnable >= 0) != (runtime.GOOS == "linux") {
		t.Fatalf("%d cores, waits %v, runnable %d", len(b.cores), b.waits, b.runnable)
	}
}

func BenchmarkCPURead(b *testing.B) {
	read := newCPUReader()
	var r cpuReading
	b.ReportAllocs()
	for b.Loop() {
		if err := read(&r); err != nil {
			b.Fatal(err)
		}
	}
}

// TestCPUReadCost measures what the readings cost this process, at the real
// pace: AGENTSMITH_CPU_COST=5m go test ./internal/stats -run CPUReadCost -v
func TestCPUReadCost(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("AGENTSMITH_CPU_COST"))
	if err != nil {
		t.Skip("set AGENTSMITH_CPU_COST to a duration")
	}
	self, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	used := func() float64 {
		c, err := self.Times()
		if err != nil {
			t.Fatal(err)
		}
		return c.User + c.System
	}
	run := func(m *cpuMeter) (cpu float64, mem runtime.MemStats) {
		var before runtime.MemStats
		runtime.ReadMemStats(&before)
		start := used()
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		m.run(ctx)
		cpu = used() - start
		runtime.ReadMemStats(&mem)
		mem.Mallocs, mem.TotalAlloc = mem.Mallocs-before.Mallocs, mem.TotalAlloc-before.TotalAlloc
		return cpu, mem
	}
	idle, _ := run(&cpuMeter{read: func(*cpuReading) error { return errors.New("the ticker alone") }})
	real := &cpuMeter{read: newCPUReader()}
	cpu, mem := run(real)
	hours := d.Hours()
	t.Logf("%s/%s, %d cores, %s: %.3f CPU s/h (%.4f%% of one core; the ticker alone %.3f CPU s/h), %.0f allocs/h, %.1f MB/h",
		runtime.GOOS, runtime.GOARCH, len(real.last.cores), d, cpu/hours, 100*cpu/d.Seconds(), idle/hours, float64(mem.Mallocs)/hours, float64(mem.TotalAlloc)/hours/1e6)
}
