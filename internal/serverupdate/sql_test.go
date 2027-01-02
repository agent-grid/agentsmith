//go:build !windows

package serverupdate

import (
	"database/sql"
	"os"
	"path/filepath"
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
// scaler. Making one takes long, so the tests copy it.
var template struct {
	sync.Once
	files  map[string][]byte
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
		template.files = map[string][]byte{}
		for _, n := range []string{databaseName, databaseName + ".handsoff"} {
			if template.files[n], err = os.ReadFile(filepath.Join(dir, n)); err != nil {
				t.Fatal(err)
			}
		}
		f, err := store.InspectForUpdate(t.Context(), path, store.UpdateInspect{})
		if err != nil {
			t.Fatal(err)
		}
		template.schema = f.Schema
	})
}

func copyTemplate(t *testing.T, dir string) {
	makeTemplate(t)
	for n, data := range template.files {
		if err := os.WriteFile(filepath.Join(dir, n), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// realSchema is the schema of this build.
func realSchema(t *testing.T) int { makeTemplate(t); return template.schema }
