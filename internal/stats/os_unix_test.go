//go:build !windows

package stats

import (
	"runtime"
	"testing"
	"time"
)

// On Linux and macOS the load averages are numbers, as before.
func TestSampleLoadUnix(t *testing.T) {
	sampler := New(t.Context(), t.TempDir())
	got, facts, err := sampler.Sample(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]*float64{"load1": got.Load1, "load5": got.Load5, "load15": got.Load15} {
		if v == nil || *v < 0 {
			t.Fatalf("%s = %v, want a number", name, v)
		}
	}
	if facts.OS != runtime.GOOS {
		t.Fatalf("os %q", facts.OS)
	}
}
