package store

import (
	"context"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Overview counts use the present drain: a machine with a drain that holds and
// its runners count as draining and nowhere else, so total = online + offline +
// draining (SPEC.md §6). One undone on the machine itself holds nothing:
// TestLocallyUndrainedMachineCounts, in internal/server.
func TestFleetCountsDraining(t *testing.T) {
	ctx := context.Background()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// a: online, serving, one busy and one idle runner. b: offline,
	// serving, one runner. c: online and draining, two runners, one busy.
	// d: revoked and draining: hidden.
	for _, m := range []struct {
		id      string
		seen    time.Time
		revoked bool
	}{{"a", now, false}, {"b", now.Add(-time.Hour), false}, {"c", now, false}, {"d", now, false}} {
		exec(`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?)`,
			m.id, m.id, "hash-"+m.id, now.Add(-24*time.Hour).Unix(), m.seen.Unix())
	}
	for _, r := range []struct {
		machine, root  string
		listener, busy bool
	}{{"a", "r1", true, true}, {"a", "r2", true, false}, {"b", "r3", true, false}, {"c", "r4", true, true}, {"c", "r5", true, false}, {"d", "r6", true, false}} {
		exec(`INSERT INTO runners (machine_id, root_hash, listener, busy, first_seen_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?)`,
			r.machine, r.root, r.listener, r.busy, now.Unix(), now.Unix())
	}
	for _, id := range []string{"c", "d"} {
		if _, err := st.SetDrain(ctx, id, api.UntilUndrain, DrainActor{Actor: ActorCLI}, now, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RevokeMachine(ctx, "d", now); err != nil {
		t.Fatal(err)
	}
	machines, runners, err := st.JobFleetCounts(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := (api.Counts{Total: 3, Online: 1, Busy: 1, Offline: 1, Draining: 1}); machines != want {
		t.Fatalf("machines %+v, want %+v", machines, want)
	}
	if want := (api.Counts{Total: 5, Online: 2, Busy: 1, Offline: 1, Draining: 2}); runners != want {
		t.Fatalf("runners %+v, want %+v", runners, want)
	}
	draining, err := st.JobDrainingMachines(ctx)
	if err != nil || len(draining) != 1 || !draining["c"] {
		t.Fatalf("draining machines %v %v", draining, err)
	}

	// An undrain returns c to the online counts.
	if _, err := st.Undrain(ctx, "c", DrainActor{Actor: ActorCLI}, now); err != nil {
		t.Fatal(err)
	}
	machines, runners, err = st.JobFleetCounts(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := (api.Counts{Total: 3, Online: 2, Busy: 2, Offline: 1}); machines != want {
		t.Fatalf("after undrain machines %+v, want %+v", machines, want)
	}
	if want := (api.Counts{Total: 5, Online: 4, Busy: 2, Offline: 1}); runners != want {
		t.Fatalf("after undrain runners %+v, want %+v", runners, want)
	}

	seen, err := st.JobSampleMachines(ctx, now.Add(-time.Minute), now)
	if err != nil || len(seen) != 2 || seen[0] != "a" || seen[1] != "c" {
		t.Fatalf("machines seen %v %v", seen, err)
	}
}
