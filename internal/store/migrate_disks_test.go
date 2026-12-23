package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v23 adds swap_total and disks_json: rows from before read as "not
// reported", never as no swap, and a heartbeat stores and clears both.
func TestMigrateSwapTotalAndDisks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:22]
	s1, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 1, 2)`,
		`INSERT INTO samples (machine_id, t, cpu_pct, mem_used, swap_used, disk_total, disk_used) VALUES ('m_1', 100, 1, 1, 7, 100, 50)`,
	} {
		if _, err := s1.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(when string, swap *uint64, disks int) {
		t.Helper()
		m, err := s.GetMachine(ctx, "m_1")
		if err != nil {
			t.Fatal(err)
		}
		if got := m.Host.SwapTotal; (got == nil) != (swap == nil) || got != nil && *got != *swap {
			t.Fatalf("%s: swap_total %v", when, got)
		}
		if l, err := s.LatestSample(ctx, "m_1"); err != nil || l == nil || len(l.Disks) != disks {
			t.Fatalf("%s: latest %+v %v", when, l, err)
		}
	}
	check("old row", nil, 0)

	now := time.Unix(200, 0).UTC()
	beat := func(at time.Time, swap *uint64, disks []api.DiskMount) {
		t.Helper()
		if _, err := s.ApplyHeartbeat(ctx, "m_1", at, api.Heartbeat{SentAt: at, Host: api.Host{Hostname: "build-1", SwapTotal: swap},
			Samples: []api.Sample{{T: at, Disks: disks}}}); err != nil {
			t.Fatal(err)
		}
	}
	beat(now, new(uint64(0)), []api.DiskMount{{Mount: "/", Total: 10, Used: 9}, {Mount: "/mnt/data", Total: 10, Used: 5}})
	check("no swap", new(uint64(0)), 2)
	since, err := s.MountFullSince(ctx, "m_1", "/", 90, time.Unix(0, 0), now)
	if err != nil || since == nil || !since.Equal(now) {
		t.Fatalf("since %v %v", since, err)
	}
	beat(now.Add(10*time.Second), nil, nil) // the agent was rolled back
	check("older agent again", nil, 0)
}
