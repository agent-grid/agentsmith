package agent

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The largest queue there is, 60 samples with the most disks and the longest
// numbers, and the most cores, stays under 224 KiB (SPEC.md §3.3). The server
// takes 256 KiB; the rest is for the other parts of the heartbeat.
func TestLargestQueueFitsHeartbeat(t *testing.T) {
	const limit = 224 << 10
	longest := new(99.9)
	a := &agentLoop{}
	for range 70 {
		sm := api.Sample{T: time.Date(2026, 12, 31, 23, 59, 59, 123456789, time.UTC), CPUPct: 100.0 / 7, Load1: new(1000.0 / 7), Load5: new(1000.0 / 7), Load15: new(1000.0 / 7),
			MemUsed: math.MaxInt64, SwapUsed: math.MaxInt64, DiskTotal: math.MaxInt64, DiskUsed: math.MaxInt64, RunnersOnline: new(128), RunnersBusy: new(128),
			CPU: &api.CPUStats{Seconds: 10.1, MaxPct: 99.9, SaturatedPct: 99.9, UserPct: 99.9, SystemPct: 99.9, IOWaitPct: longest, StealPct: longest, RunQueueMax: new(1000000)},
			Pressure: &api.Pressure{CPUSomePct: longest, MemSomePct: longest, MemFullPct: longest, IOSomePct: longest, IOFullPct: longest, // Linux; macOS has less
				SwapInBps: new(uint64(1e12) - 1), SwapOutBps: new(uint64(1e12) - 1)}}
		for i := range api.MaxDisks {
			sm.Disks = append(sm.Disks, api.DiskMount{Mount: "/" + strings.Repeat(string(rune('a'+i)), api.MaxMountLen-1), Total: 999 << 40, Used: 999 << 40})
		}
		for range api.MaxCores {
			sm.CPU.CoresAvg, sm.CPU.CoresMax = append(sm.CPU.CoresAvg, 100), append(sm.CPU.CoresMax, 100)
		}
		a.enqueue(sm)
	}
	data, err := json.Marshal(api.Heartbeat{Samples: a.queued})
	if err != nil || len(a.queued) != 60 || len(data) > limit {
		t.Fatalf("%d samples, %d bytes, limit %d, %v", len(a.queued), len(data), limit, err)
	}
	t.Logf("%d bytes", len(data))
	for i, s := range a.queued {
		if newest := i == 59; (len(s.CPU.CoresAvg) == api.MaxCores) != newest || (len(s.CPU.CoresMax) == api.MaxCores) != newest || s.CPU.MaxPct != 99.9 {
			t.Fatalf("sample %d: %d cores, max %v", i, len(s.CPU.CoresAvg), s.CPU.MaxPct)
		}
	}
}
