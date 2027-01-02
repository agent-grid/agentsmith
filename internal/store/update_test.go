package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

func updateStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func mustExec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.DB.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// The copy has the rows that are only in the -wal, and both read the same.
func TestCopyForUpdate(t *testing.T) {
	ctx := context.Background()
	s, path := updateStore(t)
	now := time.Unix(1_800_000_000, 0)
	mustExec(t, s, `INSERT INTO machines(id,display_name,created_at,last_seen_at,protocol_version) VALUES('m1','build-1',1,?,2),('m2','build-2',1,?,1),('m3','build-3',1,NULL,1)`, now.Unix()-5, now.Unix()-500)
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("no rows in the -wal: %v", err)
	}
	to := filepath.Join(t.TempDir(), "copy.db")
	if err := CopyForUpdate(ctx, path, to); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(to); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	for _, p := range []string{path, to} {
		f, err := InspectForUpdate(ctx, p, UpdateInspect{Now: now, Power: true, Sound: true, Untouched: p == to})
		if err != nil {
			t.Fatal(err)
		}
		if f.Schema != len(migrations) || f.Machines != 3 || f.Jobs != 0 || f.Sound != "ok" || f.Power != "" || len(f.Agents) != 3 ||
			!f.Agents[0].Online || f.Agents[0].Protocol != 2 || f.Agents[1].Online || f.Agents[2].Online {
			t.Errorf("%s: %+v", filepath.Base(p), f)
		}
	}
	if _, err := os.Stat(to + "-shm"); err == nil {
		t.Error("looking at the copy made a file beside it")
	}
	if err := CopyForUpdate(ctx, path, to); err == nil {
		t.Error("an existing file was written over")
	}
	// A missing database is never made.
	gone := filepath.Join(t.TempDir(), "gone.db")
	if _, err := InspectForUpdate(ctx, gone, UpdateInspect{}); err == nil {
		t.Error("a missing database was read")
	}
	if _, err := os.Stat(gone); err == nil {
		t.Error("a missing database was made")
	}
}

func TestUpdateRefusesALink(t *testing.T) {
	_, path := updateStore(t)
	link := filepath.Join(t.TempDir(), "agentsmith.db")
	testutil.Symlink(t, path, link)
	if _, err := InspectForUpdate(t.Context(), link, UpdateInspect{}); err == nil {
		t.Error("read through a link")
	}
	if err := CopyForUpdate(t.Context(), link, filepath.Join(t.TempDir(), "c")); err == nil {
		t.Error("copied through a link")
	}
}

func TestPowerForUpdate(t *testing.T) {
	for name, tc := range map[string]struct {
		sql  string
		open bool
	}{
		"nothing":              {`SELECT 1`, false},
		"both off":             {`INSERT INTO settings(key,value_json,updated_at) VALUES('scaler','{"mode":"on"}',1)`, false},
		"stops on":             {`INSERT INTO settings(key,value_json,updated_at) VALUES('scaler','{"stop_enabled":true}',1)`, true},
		"starts on":            {`INSERT INTO settings(key,value_json,updated_at) VALUES('scaler','{"start_enabled":true}',1)`, true},
		"settings not read":    {`INSERT INTO settings(key,value_json,updated_at) VALUES('scaler','{',1)`, true},
		"dry run row":          {`INSERT INTO scaler_actions(at,machine_id,action,kind) VALUES(1,'m1','start','dry_run')`, false},
		"action":               {`INSERT INTO scaler_actions(at,machine_id,action,kind) VALUES(1,'m1','start','auto')`, true},
		"action of a person":   {`INSERT INTO scaler_actions(at,machine_id,action,kind) VALUES(1,'m1','start','manual')`, true},
		"refused action":       {`INSERT INTO scaler_actions(at,machine_id,action,kind,refused) VALUES(1,'m1','start','manual','x')`, false},
		"ended action":         {`INSERT INTO scaler_actions(at,machine_id,action,kind,ended_at) VALUES(1,'m1','start','auto',2)`, false},
		"hold":                 {`INSERT INTO scaler_holds(machine_id,phase,roster,since) VALUES('m1','hold','[]',1)`, true},
		"closed hold":          {`INSERT INTO scaler_holds(machine_id,phase,roster,since) VALUES('m1','closed','[]',1)`, false},
		"stop":                 {`INSERT INTO scaler_stops(id,machine_id,azure_id,hold_id,state,created_at) VALUES('r','m1','v',1,'possibly_sent',1)`, true},
		"ended stop":           {`INSERT INTO scaler_stops(id,machine_id,azure_id,hold_id,state,created_at) VALUES('r','m1','v',1,'off',1)`, false},
		"no scaler table":      {`DROP TABLE scaler_stops`, true},
		"checkpoint goes back": {`INSERT INTO scaler_checkpoint(singleton,version,generation) VALUES(1,3,'00000000-0000-4000-8000-000000000000')`, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, path := updateStore(t)
			mustExec(t, s, tc.sql)
			f, err := InspectForUpdate(t.Context(), path, UpdateInspect{Power: true})
			if err != nil {
				t.Fatal(err)
			}
			if (f.Power != "") != tc.open {
				t.Errorf("power %q", f.Power)
			}
		})
	}
}
