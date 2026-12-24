package stats

import (
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestPressureMeter(t *testing.T) {
	n := func(v uint64) *uint64 { return &v }
	r := pressureReading{cpuSome: n(1_000_000), memSome: n(0), swapIn: n(4096), memLevel: new(2)}
	now := time.Now()
	m := newPressureMeter(func() pressureReading { return r }, now)

	// Too early for a rate: only the level, and the next window starts there.
	if got := m.take(now.Add(time.Millisecond)); !reflect.DeepEqual(got, &api.Pressure{MemLevel: new(2)}) {
		t.Fatalf("at once: %+v", got)
	}
	r = pressureReading{cpuSome: n(3_500_000), memSome: n(20_000_000), memFull: n(5), swapIn: n(4096 + 81920), swapOut: n(7)}
	got := m.take(now.Add(10 * time.Second))
	want := &api.Pressure{CPUSomePct: new(25.0), MemSomePct: new(100.0), SwapInBps: n(8192)} // memFull and swapOut are new: no rate yet
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("10 s: %+v", got)
	}
	// A counter that went back is unknown, one that stood still is 0.
	r = pressureReading{cpuSome: n(1), memSome: n(20_000_000)}
	if got = m.take(now.Add(20 * time.Second)); !reflect.DeepEqual(got, &api.Pressure{MemSomePct: new(0.0)}) {
		t.Fatalf("20 s: %+v", got)
	}
	r = pressureReading{}
	if got = m.take(now.Add(30 * time.Second)); got != nil {
		t.Fatalf("nothing to read: %+v", got)
	}
}

// What this OS really gives. Linux may lack PSI, so only its swap is certain.
func TestReadPressure(t *testing.T) {
	r := readPressure()
	mac := runtime.GOOS == "darwin"
	if (r.memLevel != nil) != mac || (r.thermal != nil) != mac {
		t.Errorf("levels: %+v", r)
	}
	if has := runtime.GOOS != "windows"; (r.swapIn != nil) != has || (r.swapOut != nil) != has {
		t.Errorf("swap: %+v", r)
	}
	if runtime.GOOS != "linux" && (r.cpuSome != nil || r.memSome != nil || r.ioSome != nil) {
		t.Errorf("stalls: %+v", r)
	}
}
