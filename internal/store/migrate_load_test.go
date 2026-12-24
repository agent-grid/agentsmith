package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v17 makes the samples' load columns nullable (Windows has no load
// average, SPEC.md §3.3): the rebuild keeps every existing sample exactly,
// and afterwards a heartbeat's null load is stored and read back as null,
// never 0, beside a Unix sample's numbers.
func TestMigrateSamplesNullableLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:16]
	s1, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 1, 2)`,
		`INSERT INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used, runners_online, runners_busy)
		 VALUES ('m_1', 100, 12.5, 0.5, 0.75, 1.25, 4096, 1, 8192, 2048, 2, 1), ('m_1', 110, 0, 0, 0, 0, 0, 0, 0, 0, NULL, NULL)`,
	} {
		if _, err := s1.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s1.DB.ExecContext(ctx, `INSERT INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used)
		VALUES ('m_1', 120, 1, NULL, NULL, NULL, 0, 0, 0, 0)`); err == nil {
		t.Fatal("v16 accepted a NULL load")
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	_ = s.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	if v != len(migrations) {
		t.Fatalf("schema v%d", v)
	}
	// The old rows, unchanged, a stored 0 still 0.
	type row struct {
		t                 int64
		cpu, l1, l5, l15  float64
		mem, swap, dt, du int64
		online, busy      int64
	}
	var got []row
	rows, err := s.DB.Query(`SELECT t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used,
		COALESCE(runners_online, -1), COALESCE(runners_busy, -1) FROM samples ORDER BY t`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.t, &r.cpu, &r.l1, &r.l5, &r.l15, &r.mem, &r.swap, &r.dt, &r.du, &r.online, &r.busy); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []row{{100, 12.5, 0.5, 0.75, 1.25, 4096, 1, 8192, 2048, 2, 1}, {110, 0, 0, 0, 0, 0, 0, 0, 0, -1, -1}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("rows after v17: %+v", got)
	}

	// A Windows heartbeat (null load) and a Unix one, through the real write
	// and read paths.
	now := time.Unix(200, 0).UTC()
	l := 2.5
	for _, sm := range []api.Sample{
		{T: now, CPUPct: 30, MemUsed: 1 << 20, DiskTotal: 1 << 30, DiskUsed: 1 << 20},
		{T: now.Add(-10 * time.Second), CPUPct: 20, Load1: &l, Load5: &l, Load15: &l},
	} {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO samples (machine_id, t, cpu_pct, load1, load5, load15, mem_used, swap_used, disk_total, disk_used)
			VALUES ('m_1', ?, ?, ?, ?, ?, ?, ?, ?, ?)`, Unix(sm.T), sm.CPUPct, sm.Load1, sm.Load5, sm.Load15, sm.MemUsed, sm.SwapUsed, sm.DiskTotal, sm.DiskUsed); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := s.LatestSample(ctx, "m_1")
	if err != nil || latest == nil || latest.Load1 != nil || latest.Load5 != nil || latest.Load15 != nil || latest.CPUPct != 30 {
		t.Fatalf("latest: %+v %v", latest, err)
	}
	// A bucket with only the null sample has a null load; one mixing both
	// averages the numbers it has (SQL AVG skips NULL).
	pts, err := s.SeriesBuckets(ctx, "m_1", time.Unix(150, 0), 10*time.Second, 0)
	if err != nil || len(pts) != 2 || pts[0].Load1 == nil || *pts[0].Load1 != 2.5 || pts[1].Load1 != nil {
		t.Fatalf("10 s buckets: %+v %v", pts, err)
	}
	pts, err = s.SeriesBuckets(ctx, "m_1", time.Unix(150, 0), time.Minute, 0)
	if err != nil || len(pts) != 1 || pts[0].Load1 == nil || *pts[0].Load1 != 2.5 {
		t.Fatalf("1 min bucket: %+v %v", pts, err)
	}
	mp, err := s.MachineSeries(ctx, "m_1", time.Unix(195, 0), 10*time.Second, 0)
	if err != nil || len(mp) != 1 || mp[0].Load1 != nil {
		t.Fatalf("MCP series: %+v %v", mp, err)
	}
	mp, err = s.MachineSeries(ctx, "m_1", time.Unix(150, 0), time.Minute, 0)
	if err != nil || len(mp) != 1 || mp[0].CPUPct != 25 || mp[0].CPUMaxPct != 30 {
		t.Fatalf("MCP series max: %+v %v", mp, err)
	}
}
