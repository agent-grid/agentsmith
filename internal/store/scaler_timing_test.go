package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestScalerTimingUpgrade(t *testing.T) {
	all := migrations
	i := slices.IndexFunc(all, func(m string) bool { return strings.Contains(m, "ADD COLUMN called_at") })
	if i < 1 {
		t.Fatal("missing timing migration")
	}
	path := filepath.Join(t.TempDir(), "fleet.db")
	migrations = all[:i]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.DB.Exec(`INSERT INTO scaler_actions(at,machine_id,action,kind,refused,stage,sent_at,confirmed_at)
		VALUES (10,'build-1','start','auto','','confirmed',11,44),
		       (80,'build-1','stop','auto','','confirmed',81,95),
		       (90,'build-2','start','dry_run','','',0,0),
		       (91,'build-3','start','auto','held','',0,0)`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var calls, endpoints, first, last int
	err = db.DB.QueryRow(`SELECT COUNT(called_at),COUNT(running_at)+COUNT(ready_at)+COUNT(matching_at),
		MIN(NULLIF(sent_at,0)),MAX(sent_at) FROM scaler_actions`).Scan(&calls, &endpoints, &first, &last)
	if err != nil || calls != 0 || endpoints != 0 || first != 11 || last != 81 {
		t.Fatalf("calls %d, inferred %d, range %d to %d, %v", calls, endpoints, first, last, err)
	}
	if starts, err := db.WaitingStarts(t.Context()); err != nil || len(starts) > 0 {
		t.Fatalf("cannot assign today's runners to an old start: %v %v", starts, err)
	}
}
