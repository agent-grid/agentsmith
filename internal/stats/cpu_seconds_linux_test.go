package stats

import (
	"reflect"
	"testing"
)

func TestParseProcStat(t *testing.T) {
	r := cpuReading{cores: make([]cpuTicks, 7)}
	err := parseProcStat([]byte(`cpu  100 10 50 800 20 3 4 5 60 7
cpu0 60 5 25 400 10 1 2 3 30 3
cpu1 40 5 25 400 10 2 2 2 30 4
intr 12345 0 9 0
ctxt 99
procs_running 6
procs_blocked 1
`), &r)
	want := cpuReading{total: cpuTicks{110, 57, 5, 20, 800},
		cores: []cpuTicks{{65, 28, 3, 10, 400}, {45, 29, 2, 10, 400}}, waits: true, runnable: 5}
	if err != nil || !reflect.DeepEqual(r, want) {
		t.Fatalf("%v\n got %+v\nwant %+v", err, r, want)
	}
	// An old kernel without the last columns, and no run queue.
	if err := parseProcStat([]byte("cpu 1 2 3 4"), &r); err != nil || r.total != (cpuTicks{user: 3, system: 3, idle: 4}) || r.runnable != -1 {
		t.Fatalf("%v %+v", err, r)
	}
	if parseProcStat([]byte("intr 1\n"), &r) == nil {
		t.Fatal("no cpu line, no error")
	}
}
