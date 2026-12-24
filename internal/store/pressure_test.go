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

// v35 adds pressure to a v34 database. A sample without a value stays without
// it and does not count in its bucket: never 0.
func TestPressureStored(t *testing.T) {
	const version = 35
	if len(migrations) < version || !strings.Contains(migrations[version-1], "ADD COLUMN psi_cpu_some ") {
		t.Fatalf("migration %d does not add psi_cpu_some", version)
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

	beat := func(sec int64, p *api.Pressure) {
		t.Helper()
		at := time.Unix(sec, 0).UTC()
		if _, err := s.ApplyHeartbeat(ctx, "m_1", at, api.Heartbeat{SentAt: at, Samples: []api.Sample{{T: at, Pressure: p}}}); err != nil {
			t.Fatal(err)
		}
		if l, err := s.LatestSample(ctx, "m_1"); err != nil || !reflect.DeepEqual(l.Pressure, p) {
			t.Fatalf("stored %+v %v, want %+v", l.Pressure, err, p)
		}
	}
	beat(660, &api.Pressure{CPUSomePct: new(10.0), MemSomePct: new(0.0), MemFullPct: new(1.0), IOSomePct: new(3.0), IOFullPct: new(2.0), SwapInBps: new(uint64(0)), SwapOutBps: new(uint64(100))})
	beat(670, &api.Pressure{CPUSomePct: new(30.0)})
	beat(680, nil)
	beat(720, &api.Pressure{MemLevel: new(1), Thermal: new(0)})
	beat(730, &api.Pressure{MemLevel: new(4), Thermal: new(2)})

	want := []api.SamplePt{{},
		{PSICPUPct: new(20.0), PSIMemPct: new(0.0), PSIIOPct: new(3.0), SwapInBps: new(0.0), SwapOutBps: new(100.0)},
		{MemLevel: new(4), Thermal: new(2)}}
	pts, err := s.SeriesBuckets(ctx, "m_1", time.Unix(0, 0), time.Minute, 0)
	if err != nil || len(pts) != len(want) {
		t.Fatalf("%+v %v", pts, err)
	}
	mcp, err := s.MachineSeries(ctx, "m_1", time.Unix(0, 0), time.Minute, 0)
	if err != nil || len(mcp) != len(want) {
		t.Fatalf("%+v %v", mcp, err)
	}
	for i, w := range want {
		p, q := pts[i], mcp[i]
		got := api.SamplePt{PSICPUPct: p.PSICPUPct, PSIMemPct: p.PSIMemPct, PSIIOPct: p.PSIIOPct, SwapInBps: p.SwapInBps, SwapOutBps: p.SwapOutBps, MemLevel: p.MemLevel, Thermal: p.Thermal}
		gotMCP := api.SamplePt{PSICPUPct: q.PSICPUPct, PSIMemPct: q.PSIMemPct, PSIIOPct: q.PSIIOPct, SwapInBps: q.SwapInBps, SwapOutBps: q.SwapOutBps, MemLevel: q.MemLevel, Thermal: q.Thermal}
		if !reflect.DeepEqual(got, w) || !reflect.DeepEqual(gotMCP, w) {
			t.Errorf("bucket %d: %+v and %+v", i, got, gotMCP)
		}
	}
	util, err := s.UtilSamples(ctx, "m_1", time.Unix(0, 0), time.Unix(1000, 0))
	if err != nil || len(util) != 6 || util[0].MemStallPct != nil || util[1].MemStallPct == nil || util[2].MemStallPct != nil || util[5].MemLevel == nil || *util[5].MemLevel != 4 {
		t.Fatalf("%+v %v", util, err)
	}
}
