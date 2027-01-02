//go:build !windows

package serverupdate

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func sqlOpen(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=busy_timeout(5000)&_pragma=synchronous(0)")
}

// template is a migrated database with four machines and an inventory of the
// scaler. Making one takes long, so the tests copy it. SQLite reads the whole
// schema whenever a database is opened, which is most of the time of these
// tests: so files has only the tables that the updater reads, as the migrations
// made them. whole has all of them, for TestUpdate.
var template struct {
	sync.Once
	files  map[string][]byte
	whole  map[string][]byte
	schema int
}

func makeTemplate(t *testing.T) {
	template.Do(func() {
		dir := t.TempDir()
		path := filepath.Join(dir, databaseName)
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"m1", "m2", "m3", "m4"} {
			if _, err := s.DB.Exec(`INSERT INTO machines(id,display_name,created_at,last_seen_at,protocol_version) VALUES(?,?,1,1800000000,2)`, id, id); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.UpdateScalerSettings(t.Context(), "", store.ActorCLI, time.Unix(1_700_000_000, 0), func(c api.ScalerSettings, _ []api.ScalerAction) (api.ScalerSettings, error) {
			c.Machines = []api.ScalerMachine{{MachineID: "m1", AzureID: "vm1"}}
			return c, nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetHandsOff(t.Context(), store.HandsOff{Controller: "owner", Machines: []store.Restriction{{MachineID: "m1", AzureID: "vm1"}}}, false, time.Unix(1_700_000_000, 0)); err != nil {
			t.Fatal(err)
		}
		s.Close()
		read := func() map[string][]byte {
			files := map[string][]byte{}
			for _, n := range []string{databaseName, databaseName + ".handsoff"} {
				if files[n], err = os.ReadFile(filepath.Join(dir, n)); err != nil {
					t.Fatal(err)
				}
			}
			return files
		}
		template.whole = read()
		dropUnread(t, path)
		template.files = read()
		f, err := store.InspectForUpdate(t.Context(), path, store.UpdateInspect{})
		if err != nil {
			t.Fatal(err)
		}
		template.schema = f.Schema
	})
}

// dropUnread drops the tables that the updater does not read.
func dropUnread(t *testing.T, path string) {
	db, err := sqlOpen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.Query(`SELECT type, name FROM sqlite_schema WHERE type IN ('trigger','view')
		UNION ALL SELECT type, name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'scaler_%'
			AND name NOT IN ('schema_migrations','machines','jobs','settings')`)
	if err != nil {
		t.Fatal(err)
	}
	var drop strings.Builder
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&drop, "DROP %s IF EXISTS %q;\n", kind, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys=0;" + drop.String() + "VACUUM;"); err != nil {
		t.Fatal(err)
	}
}

func copyTemplate(t *testing.T, dir string, whole bool) {
	makeTemplate(t)
	files := template.files
	if whole {
		files = template.whole
	}
	for n, data := range files {
		if err := os.WriteFile(filepath.Join(dir, n), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// realSchema is the schema of this build.
func realSchema(t *testing.T) int { makeTemplate(t); return template.schema }
