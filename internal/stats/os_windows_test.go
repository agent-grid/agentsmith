//go:build windows

package stats

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Windows (SPEC.md §3.3): no load average, so load1/5/15 are null, never 0;
// CPU, memory, the page file as swap and the agent home's volume are
// measured; the host facts say windows with its build and uptime.
func TestSampleWindows(t *testing.T) {
	home := t.TempDir()
	sampler := New(t.Context(), home)
	got, facts, err := sampler.Sample(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.Load1 != nil || got.Load5 != nil || got.Load15 != nil {
		t.Fatalf("load %v %v %v, want null", got.Load1, got.Load5, got.Load15)
	}
	b, err := json.Marshal(got)
	if err != nil || !strings.Contains(string(b), `"load1":null,"load5":null,"load15":null`) {
		t.Fatalf("sample JSON %s %v", b, err)
	}
	if got.CPUPct < 0 || got.CPUPct > 100 {
		t.Fatalf("cpu %v", got.CPUPct)
	}
	if facts.MemTotal == 0 || got.MemUsed == 0 || got.MemUsed > facts.MemTotal {
		t.Fatalf("memory %d of %d", got.MemUsed, facts.MemTotal)
	}
	if got.DiskTotal == 0 || got.DiskUsed > got.DiskTotal {
		t.Fatalf("disk %d of %d", got.DiskUsed, got.DiskTotal)
	}
	if facts.OS != "windows" || facts.Arch == "" || facts.Cores <= 0 || facts.Kernel == "" || facts.UptimeS == 0 {
		t.Fatalf("host facts %+v", facts)
	}
	if facts.RunsAsRoot {
		t.Fatal("runs_as_root is a Unix fact")
	}
}

// The fallback measures over a short interval, inside 0–100.
func TestFallbackCPUWindows(t *testing.T) {
	v, err := fallbackCPU(t.Context())
	if err != nil || v < 0 || v > 100 {
		t.Fatalf("fallback CPU %v %v", v, err)
	}
}

// Swap is the page file; without one there is no counter and no swap in
// use, never a failed sample.
func TestSwapStatsWindows(t *testing.T) {
	if _, _, err := swapStats(t.Context()); err != nil {
		t.Fatal(err)
	}
}
