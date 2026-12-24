package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v32 adds the CPU each second to a v31 database. A sample from before, or
// from an older agent, has none: its max is its 10 s average, its saturated
// share is unknown, never 0.
func TestCPUStatsStored(t *testing.T) {
	const version = 32
	if len(migrations) < version || !strings.Contains(migrations[version-1], "ADD COLUMN cpu_seconds ") {
		t.Fatalf("migration %d does not add cpu_seconds", version)
	}
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 1, 2)`,
		`INSERT INTO samples (machine_id, t, cpu_pct, mem_used, swap_used, disk_total, disk_used) VALUES ('m_1', 600, 40, 1, 0, 100, 50)`,
	} {
		if _, err := old.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if l, err := s.LatestSample(ctx, "m_1"); err != nil || l.CPU != nil {
		t.Fatalf("old sample %+v %v", l, err)
	}

	linux := &api.CPUStats{Seconds: 10, MaxPct: 100, SaturatedPct: 30, UserPct: 50, SystemPct: 10, IOWaitPct: new(2.5), StealPct: new(0.0),
		CoresAvg: []int{0, 60, 100}, CoresMax: []int{1, 100, 100}, RunQueueMax: new(0)}
	mac := &api.CPUStats{Seconds: 30, MaxPct: 70, UserPct: 50, SystemPct: 10}
	beat := func(sec int64, cpu float64, c *api.CPUStats) {
		t.Helper()
		at := time.Unix(sec, 0).UTC()
		if _, err := s.ApplyHeartbeat(ctx, "m_1", at, api.Heartbeat{SentAt: at, Samples: []api.Sample{{T: at, CPUPct: cpu, CPU: c}}}); err != nil {
			t.Fatal(err)
		}
		if l, err := s.LatestSample(ctx, "m_1"); err != nil || !reflect.DeepEqual(l.CPU, c) {
			t.Fatalf("stored %+v %v, want %+v", l.CPU, err, c)
		}
	}
	beat(660, 60, linux)
	beat(670, 60, mac)
	beat(680, 90, nil)
	beat(720, 20, nil)
	// Late samples and an older agent's leave the latest cores alone, and no
	// other sample keeps any.
	beat(730, 20, linux)
	at := time.Unix(740, 0).UTC()
	late := *linux
	late.CoresAvg = []int{9, 9, 9}
	if _, err := s.ApplyHeartbeat(ctx, "m_1", at, api.Heartbeat{SentAt: at, Samples: []api.Sample{{T: time.Unix(725, 0), CPUPct: 20, CPU: &late}}}); err != nil {
		t.Fatal(err)
	}
	if l, err := s.LatestSample(ctx, "m_1"); err != nil || !reflect.DeepEqual(l.CPU, linux) {
		t.Fatalf("after a late sample %+v %v", l.CPU, err)
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM samples WHERE t > 720`); err != nil {
		t.Fatal(err)
	}

	pts, err := s.SeriesBuckets(ctx, "m_1", time.Unix(0, 0), time.Minute, 0)
	if err != nil || len(pts) != 3 {
		t.Fatalf("%+v %v", pts, err)
	}
	mcp, err := s.MachineSeries(ctx, "m_1", time.Unix(0, 0), time.Minute, 0)
	if err != nil || len(mcp) != 3 {
		t.Fatalf("%+v %v", mcp, err)
	}
	for i, want := range []struct {
		max       float64
		saturated *float64
		samples   int
	}{{40, nil, 1}, {100, new(7.5), 3}, {20, nil, 1}} { // 7.5 = (30% of 10 s) of 40 s
		if p := pts[i]; p.CPUMaxPct != want.max || !reflect.DeepEqual(p.CPUSaturatedPct, want.saturated) || p.Samples != want.samples {
			t.Errorf("bucket %d: %+v", i, p)
		}
		if p := mcp[i]; p.CPUMaxPct != want.max || !reflect.DeepEqual(p.CPUSaturatedPct, want.saturated) {
			t.Errorf("mcp bucket %d: %+v", i, p)
		}
	}
}
