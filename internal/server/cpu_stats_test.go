package server

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestSanitizeCPU(t *testing.T) {
	var hb api.Heartbeat
	if err := json.Unmarshal([]byte(`{"samples":[
		{"cpu_pct":1},
		{"cpu":{"seconds":0,"max_pct":50}},
		{"cpu":{"seconds":9,"max_pct":1e9,"saturated_pct":-4,"user_pct":101,"steal_pct":200,"run_queue_max":-3,"cores_avg":[-1,300],"cores_max":[5,999]}},
		{"cpu":{"seconds":9,"cores_avg":[1,2],"cores_max":[1]}}]}`), &hb); err != nil {
		t.Fatal(err)
	}
	if err := validateHeartbeat(&hb); err != nil {
		t.Fatal(err)
	}
	for i, want := range []*api.CPUStats{nil, nil,
		{Seconds: 9, MaxPct: 100, UserPct: 100, StealPct: new(100.0), RunQueueMax: new(0), CoresAvg: []int{0, 100}, CoresMax: []int{5, 100}},
		{Seconds: 9}} {
		if got := hb.Samples[i].CPU; !reflect.DeepEqual(got, want) {
			t.Errorf("sample %d: %+v, want %+v", i, got, want)
		}
	}
	c := &api.CPUStats{Seconds: 1, CoresAvg: make([]int, api.MaxCores+1), CoresMax: make([]int, api.MaxCores+1)}
	if sanitizeCPU(c).CoresAvg != nil {
		t.Error("too many cores kept")
	}
}
