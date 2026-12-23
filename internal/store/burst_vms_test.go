package store

import (
	"reflect"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// Every field survives, and a write needs the revision it read.
func TestBurstVMs(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := func(m int) time.Time { return time.Date(2026, 1, 2, 12, m, 0, 0, time.UTC) }
	r := burst.Row{ID: "a", Name: "asb-a", Org: "acme", Repo: "acme/web", Labels: []string{"linux", "big"}, Group: "ci", State: burst.Planned,
		StateAt: at(0), CreatedAt: at(0), ExpiresAt: at(50), USDPerHour: 0.456}
	if err := s.InsertBurstVM(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertBurstVM(t.Context(), r); err == nil {
		t.Fatal("the same VM twice")
	}
	read := func() []burst.Row {
		t.Helper()
		rows, err := s.LiveBurstVMs(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if got := read(); len(got) != 1 || !reflect.DeepEqual(got[0], r) {
		t.Fatalf("got %+v\nwant %+v", got, r)
	}
	r.State, r.StateAt, r.CreatingAt, r.SentAt, r.AnsweredAt, r.FreeSince = burst.Busy, at(1), at(2), at(3), at(4), at(5)
	r.RunnerID, r.RanJob, r.EndReason = 42, true, "x"
	if ok, err := s.UpdateBurstVM(t.Context(), r); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := s.UpdateBurstVM(t.Context(), r); ok || err != nil {
		t.Fatalf("an old revision was written: %v, %v", ok, err)
	}
	r.Rev++
	if got := read(); len(got) != 1 || !reflect.DeepEqual(got[0], r) {
		t.Fatalf("got %+v\nwant %+v", got, r)
	}
	r.State, r.DeletedAt = burst.Deleted, at(6)
	if ok, err := s.UpdateBurstVM(t.Context(), r); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("a deleted VM is live: %+v", got)
	}
	r.Rev++
	r.State = burst.Booting
	if ok, err := s.UpdateBurstVM(t.Context(), r); ok || err != nil {
		t.Fatalf("a deleted VM came back: %v, %v", ok, err)
	}

	// Organizations are known from live rows and lately deleted ones, each once.
	for id, org := range map[string]string{"b": "acme", "c": "other"} {
		if err := s.InsertBurstVM(t.Context(), burst.Row{ID: id, Name: "asb-" + id, Org: org, State: burst.Planned}); err != nil {
			t.Fatal(err)
		}
	}
	old := burst.Row{ID: "d", Name: "asb-d", Org: "old", State: burst.Deleted, DeletedAt: time.Unix(1000, 0)}
	if err := s.InsertBurstVM(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	for since, want := range map[int64][]string{1000: {"acme", "old", "other"}, 1001: {"acme", "other"}} {
		if orgs, err := s.BurstOrgs(t.Context(), time.Unix(since, 0)); err != nil || !reflect.DeepEqual(orgs, want) {
			t.Fatalf("organizations since %d: %v, %v", since, orgs, err)
		}
	}
}
