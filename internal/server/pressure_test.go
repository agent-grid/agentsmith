package server

import (
	"reflect"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestSanitizePressure(t *testing.T) {
	if sanitizePressure(nil) != nil {
		t.Fatal("made up from nothing")
	}
	got := sanitizePressure(&api.Pressure{CPUSomePct: new(1e9), IOFullPct: new(-1.0), SwapInBps: new(uint64(1) << 63), MemLevel: new(3), Thermal: new(5)})
	want := &api.Pressure{CPUSomePct: new(100.0), IOFullPct: new(0.0), SwapInBps: new(uint64(maxBytes))}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if got := sanitizePressure(&api.Pressure{MemLevel: new(4), Thermal: new(0)}); *got.MemLevel != 4 || *got.Thermal != 0 {
		t.Fatalf("%+v", got)
	}
}
