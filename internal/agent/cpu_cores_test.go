package agent

import (
	"encoding/json"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// A full queue from a machine with very many cores still fits one heartbeat:
// the oldest samples lose their core lists, and nothing else.
func TestQueueTrimsCores(t *testing.T) {
	for _, cores := range []int{64, api.MaxCores} {
		a := &agentLoop{}
		for range 70 {
			c := &api.CPUStats{Seconds: 10, MaxPct: 100, CoresAvg: make([]int, cores), CoresMax: make([]int, cores)}
			for i := range cores {
				c.CoresAvg[i], c.CoresMax[i] = 100, 100
			}
			a.enqueue(api.Sample{CPU: c})
			trimCores(a.queued)
		}
		kept := 0
		for _, s := range a.queued {
			if s.CPU.MaxPct != 100 {
				t.Fatal("lost more than the core lists")
			}
			if s.CPU.CoresAvg != nil {
				kept++
			}
		}
		data, err := json.Marshal(a.queued)
		if want := min(60, maxCoreValues/(2*cores)); err != nil || kept != want || a.queued[59].CPU.CoresAvg == nil || len(data) > 128<<10 {
			t.Errorf("%d cores: %d of 60 kept (want %d), %d bytes, %v", cores, kept, want, len(data), err)
		}
	}
}
