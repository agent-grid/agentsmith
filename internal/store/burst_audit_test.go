package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// What each audit row of on-demand VMs holds.
func TestBurstAuditDetail(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := func(m int) time.Time { return time.Date(2026, 1, 2, 12, m, 0, 0, time.UTC) }
	s.Clock = func() time.Time { return at(5) }
	do := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r := burst.Row{ID: "a", Name: "asb-a", Org: "acme", Repo: "acme/web", Labels: []string{"linux", "big"}, Group: "ci", Size: "Standard_D8ads_v6",
		State: burst.Planned, CreatedAt: at(1), ExpiresAt: at(50)}
	do(nil, s.InsertBurstVM(t.Context(), r))
	r.EndReason = burst.EndRegisterFailed
	do(s.UpdateBurstVM(t.Context(), r))
	if ok, err := s.UpdateBurstVM(t.Context(), r); ok || err != nil { // an old revision
		t.Fatal(ok, err)
	}
	r.Rev++
	r.State = burst.Deleting
	do(s.UpdateBurstVM(t.Context(), r))
	r.Rev++
	r.State = burst.Deleted
	do(s.UpdateBurstVM(t.Context(), r))
	for _, kind := range []string{burst.KindVM, burst.KindRunner} {
		x := burst.Removed{Kind: kind, Org: "acme", Name: "asb-b", Reason: burst.ReapNoRow}
		do(nil, s.AuditBurstReap(t.Context(), x, at(6)))
		x.Reason = burst.ReapExpired
		do(nil, s.AuditBurstReap(t.Context(), x, at(7)))
	}
	pool := r.Pool()
	do(nil, s.PauseBurst(t.Context(), burst.Pause{At: at(8), Reason: burst.PauseFailures, Pool: &pool}))
	do(nil, s.PauseBurst(t.Context(), burst.Pause{At: at(9), Reason: burst.PauseDeleteAll, By: ActorDashboard}))
	do(nil, s.ResumeBurst(t.Context(), ActorCLI, "", at(10)))
	do(nil, s.ResumeBurst(t.Context(), ActorCLI, "", at(11)))

	const ci = `"pool":{"org":"acme","group":"ci","labels":["linux","big"]}`
	want := []AuditRow{
		{at(1), "server", "burst_vm_start", "", `{"vm":"asb-a","reason":"overdue_job",` + ci + `,"repo":"acme/web","size":"Standard_D8ads_v6","expires_at":1767358200}`},
		{at(5), "server", "burst_vm_start_failed", "", `{"vm":"asb-a","reason":"register_failed",` + ci + `}`},
		{at(5), "server", "burst_vm_deleted", "", `{"vm":"asb-a","reason":"register_failed","no_vm":true}`},
		{at(6), "server", "burst_reaper_delete", "", `{"vm":"asb-b","kind":"vm","reason":"no_row","org":"acme"}`},
		{at(6), "server", "burst_reaper_delete", "", `{"vm":"asb-b","kind":"runner","reason":"no_row","org":"acme"}`},
		{at(8), "server", "burst_pause", "", `{"reason":"failures",` + ci + `}`},
		{at(10), "cli", "burst_resume", "", `{}`},
	}
	got, err := s.AuditLog(t.Context(), "")
	if err != nil || len(got) != len(want) {
		t.Fatalf("%d rows, %v: %+v", len(got), err, got)
	}
	for i := range want {
		if !got[i].At.Equal(want[i].At) {
			t.Errorf("row %d at %v, want %v", i, got[i].At, want[i].At)
		}
		got[i].At = want[i].At
		if got[i] != want[i] {
			t.Errorf("row %d\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}
