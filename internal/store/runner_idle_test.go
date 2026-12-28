package store

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// The list of missing runners stays short: the last ones of each machine, those
// still missing before the settled ones, and none of a machine that is gone.
func TestGoneRunnersAreBounded(t *testing.T) {
	s := openTokens(t)
	ctx, now := context.Background(), time.Unix(1_800_000_000, 0).UTC()
	for _, id := range []string{"m_1", "m_2"} {
		if _, err := s.DB.Exec(`INSERT INTO machines (id, display_name, created_at) VALUES (?, ?, 1)`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	note := func(gone ...GoneRunner) []GoneRunner {
		t.Helper()
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := noteGone(ctx, tx, now, "m_1", gone, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		_, all, err := s.RunnerReports(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	note(GoneRunner{MachineID: "m_2", RootHash: "b", At: now})
	note(GoneRunner{MachineID: "m_1", RootHash: "missing", Scope: "acme", At: now})
	for i := range goneRunnersMax {
		note(GoneRunner{MachineID: "m_1", RootHash: fmt.Sprint(i), Scope: "acme", At: now, NoOwner: true})
	}
	all := note(GoneRunner{MachineID: "m_1", RootHash: "last", Scope: "acme", At: now})
	if len(all) != goneRunnersMax+1 || all[0].MachineID != "m_2" || all[1].RootHash != "missing" || all[2].RootHash != "2" || all[len(all)-1].RootHash != "last" {
		t.Fatalf("%d kept, first %+v, last %+v", len(all), all[:2], all[len(all)-1])
	}
	if _, err := s.DB.Exec(`UPDATE machines SET revoked_at = 1 WHERE id = 'm_1'`); err != nil {
		t.Fatal(err)
	}
	if all := note(GoneRunner{MachineID: "m_2", RootHash: "c", At: now}); len(all) != 2 || all[0].RootHash != "b" || all[1].RootHash != "c" {
		t.Fatalf("after m_1 is gone: %+v", all)
	}
}
