package store

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// Which rows count for the caps, which wait for an outcome, and which are a
// pool's history.
func TestBurstVMQueries(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := func(m int) time.Time { return time.Date(2026, 1, 2, 12, m, 0, 0, time.UTC) }
	ids := func(rows []burst.Row, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return strings.Join(out, " ")
	}
	put := func(r burst.Row) {
		t.Helper()
		r.Name = "asb-" + r.ID
		if err := s.InsertBurstVM(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	put(burst.Row{ID: "live", State: burst.Busy, CreatedAt: at(1)})
	put(burst.Row{ID: "ending", State: burst.Deleting, EndReason: burst.EndIdle, CreatedAt: at(2)})
	put(burst.Row{ID: "gone", State: burst.Deleted, EndReason: burst.EndIdle, CreatedAt: at(3), DeletedAt: at(10)})
	put(burst.Row{ID: "refused", State: burst.Planned, EndReason: burst.EndRegisterRefused, CreatedAt: at(4)})
	if got := ids(s.BurstVMsSince(t.Context(), at(9))); got != "live ending gone refused" {
		t.Errorf("since 9: %s", got)
	}
	if got := ids(s.BurstVMsSince(t.Context(), at(10))); got != "live ending refused" {
		t.Errorf("since 10: %s", got)
	}
	if got := ids(s.UnjudgedBurstVMs(t.Context())); got != "ending gone refused" {
		t.Errorf("unjudged: %s", got)
	}

	// Judged once, only when it ended, beside a pass that moves the row.
	stale, err := s.UnjudgedBurstVMs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "ending", "gone"} {
		for i, o := range []burst.Outcome{burst.OutcomeFailed, burst.OutcomeRan} {
			if err := s.JudgeBurstVM(t.Context(), id, o, at(20+i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	moved := stale[0]
	moved.State, moved.DeletedAt = burst.Deleted, at(21)
	if ok, err := s.UpdateBurstVM(t.Context(), moved); !ok || err != nil {
		t.Fatalf("a pass lost its row to the judgement: %v, %v", ok, err)
	}
	if got := ids(s.UnjudgedBurstVMs(t.Context())); got != "refused" {
		t.Errorf("unjudged: %s", got)
	}
	judged, err := s.JudgedBurstVMs(t.Context(), burst.Pool{}, time.Time{}, at(0))
	if err != nil || len(judged) != 2 || judged[0].Outcome != burst.OutcomeFailed || !judged[0].JudgedAt.Equal(at(20)) {
		t.Errorf("judged %+v, %v", judged, err)
	}

	// One pool's history: newest first, ending with the job that settles it.
	judge := func(id string, minute int, o burst.Outcome, org string, labels ...string) {
		put(burst.Row{ID: id, Org: org, Group: "ci", Labels: labels, State: burst.Deleted, EndReason: "x", Outcome: o, JudgedAt: at(minute)})
	}
	judge("a", 30, burst.OutcomeFailed, "acme", "linux", "big")
	judge("b", 31, burst.OutcomeRan, "acme", "linux", "big")
	judge("c", 31, burst.OutcomeFailed, "acme", "linux", "big") // the same second
	judge("d", 32, burst.OutcomeFailed, "ACME", "Big", "linux")
	judge("e", 33, burst.OutcomeRan, "other", "linux", "big")
	judge("f", 34, burst.OutcomeRan, "acme", "linux", "small")
	judge("g", 35, burst.OutcomeRan, "acme", "linux", "big")
	pool := burst.Pool{Org: "acme", Group: "CI", Labels: []string{"linux", "big"}}
	for _, tc := range []struct {
		name           string
		after, settled time.Time
		want           string
	}{
		{"all of it", time.Time{}, at(0), "a b c d g"},
		{"to the job at settled", time.Time{}, at(31), "b c d g"},
		{"a job after settled does not end it", time.Time{}, at(30), "a b c d g"},
		{"since a Resume", at(31), at(0), "d g"},
		{"the newest job settles it", time.Time{}, at(35), "g"},
	} {
		rows, err := s.JudgedBurstVMs(t.Context(), pool, tc.after, tc.settled)
		got := strings.Fields(ids(rows, err))
		slices.Sort(got)
		if strings.Join(got, " ") != tc.want {
			t.Errorf("%s: %v, want %s", tc.name, got, tc.want)
		}
		if !slices.IsSortedFunc(rows, func(a, b burst.Row) int { return b.JudgedAt.Compare(a.JudgedAt) }) {
			t.Errorf("%s: not newest first", tc.name)
		}
	}
}

func TestBurstPause(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	at := func(m int) time.Time { return time.Date(2026, 1, 2, 12, m, 0, 0, time.UTC) }
	want := func(p burst.Pause) {
		t.Helper()
		if got, err := s.BurstPause(t.Context()); err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("got %+v, %v\nwant %+v", got, err, p)
		}
	}
	pause := func(p burst.Pause) {
		t.Helper()
		if err := s.PauseBurst(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	resume := func(m int) {
		t.Helper()
		if err := s.ResumeBurst(t.Context(), ActorDashboard, "", at(m)); err != nil {
			t.Fatal(err)
		}
	}
	want(burst.Pause{})
	resume(1) // changes nothing
	want(burst.Pause{})
	first := burst.Pause{At: at(2), Reason: burst.PauseFailures, Pool: &burst.Pool{Org: "acme", Group: "ci", Labels: []string{"linux"}}}
	pause(first)
	pause(burst.Pause{At: at(3), Reason: burst.PauseQuota})
	want(first)
	resume(4)
	want(burst.Pause{ResumedAt: at(4)})
	pause(burst.Pause{At: at(5), Reason: burst.PauseQuota})
	want(burst.Pause{At: at(5), Reason: burst.PauseQuota, ResumedAt: at(4)})

	// Without its row nobody can say, and a pause still can be stored.
	if _, err := s.DB.Exec(`DELETE FROM burst_pause`); err != nil {
		t.Fatal(err)
	}
	if p, err := s.BurstPause(t.Context()); err == nil {
		t.Fatalf("no row, and it says %+v", p)
	}
	pause(first)
	want(first)
	// Resume puts the row back too.
	if _, err := s.DB.Exec(`DELETE FROM burst_pause`); err != nil {
		t.Fatal(err)
	}
	resume(6)
	want(burst.Pause{ResumedAt: at(6)})
	var got []string
	rows, err := s.AuditLog(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		got = append(got, r.Actor+" "+r.Action+" "+r.At.UTC().Format("04"))
	}
	if all := []string{"server burst_pause 02", "dashboard burst_resume 04", "server burst_pause 05", "server burst_pause 02", "dashboard burst_resume 06"}; !reflect.DeepEqual(got, all) {
		t.Errorf("audit rows %q, want %q", got, all)
	}
}

// v26 adds to burst_vms (v23) and keeps the rows of a database that is at v25.
func TestMigrateBurstPauseAfterV25(t *testing.T) {
	const version = 26
	if len(migrations) < version || !strings.Contains(migrations[version-1], "CREATE TABLE burst_pause") || !strings.Contains(migrations[version-2], "CREATE TABLE job_usage") {
		t.Fatalf("burst_pause must be migration v%d, right after job_usage, among %d", version, len(migrations))
	}
	path := filepath.Join(t.TempDir(), "v25.db")
	all := migrations
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if v := schemaVersion(t, old); v != version-1 || hasColumn(t, old, "burst_vms", "outcome") {
		t.Fatalf("setup database at v%d", v)
	}
	if _, err := old.DB.Exec(`INSERT INTO burst_vms (id, name, org, repo, labels_json, runner_group, state, state_at, created_at, expires_at, end_reason)
		VALUES ('a', 'asb-a', 'acme', 'acme/web', '["linux"]', 'ci', 'deleting', 1, 1, 9, 'idle')`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	for range 2 { // migrate, then reopen
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := s.UnjudgedBurstVMs(t.Context())
		if err != nil || len(rows) != 1 || rows[0].ID != "a" || rows[0].Outcome != "" || !rows[0].JudgedAt.IsZero() {
			t.Fatalf("rows after migration: %+v, %v", rows, err)
		}
		if p, err := s.BurstPause(t.Context()); err != nil || p.Paused() {
			t.Fatalf("pause after migration: %+v, %v", p, err)
		}
		s.Close()
	}
}
