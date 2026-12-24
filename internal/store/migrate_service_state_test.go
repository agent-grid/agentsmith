package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v29 adds service_state to a v28 database: a runner stored before is offline
// until its agent says its service is disabled, and again once it stops
// saying so. A draining machine's runners count as draining only.
func TestMigrateServiceState(t *testing.T) {
	const version = 29
	if len(migrations) < version || !strings.Contains(migrations[version-1], "ADD COLUMN service_state ") ||
		!strings.Contains(migrations[version-2], "CREATE TABLE dropped_runners") {
		t.Fatalf("service_state must be migration v%d, right after dropped_runners, among %d", version, len(migrations))
	}
	all := migrations
	defer func() { migrations = all }()
	path := filepath.Join(t.TempDir(), "v28.db")
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_1', 'build-1', 'x', 1);
		INSERT INTO runners (machine_id, root_hash, name, scope, first_seen_at, last_seen_at)
		VALUES ('m_1', 'a00000000001', 'build-1-a', 'acme/web', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Unix(1_800_000_000, 0)
	want := func(step string, want api.Counts) {
		t.Helper()
		_, got, err := s.JobFleetCounts(t.Context(), now)
		if err != nil || got != want {
			t.Fatalf("%s: %+v, want %+v (%v)", step, got, want, err)
		}
	}
	beat := func(state string) {
		t.Helper()
		now = now.Add(time.Second)
		r := api.RunnerState{RootHash: "a00000000001", Name: "build-1-a", Scope: "acme/web", ServiceState: state}
		if _, err := s.ApplyHeartbeat(t.Context(), "m_1", now, api.Heartbeat{SentAt: now, Host: api.Host{Hostname: "build-1"}, RunnersOK: true, Runners: []api.RunnerState{r}}); err != nil {
			t.Fatal(err)
		}
	}
	want("upgraded", api.Counts{Total: 1, Offline: 1})
	beat(api.ServiceDisabled)
	want("disabled", api.Counts{Total: 1, Stopped: 1})
	beat("")
	want("not known", api.Counts{Total: 1, Offline: 1})
	beat(api.ServiceDisabled)
	if _, err := s.SetDrain(t.Context(), "m_1", api.UntilUndrain, DrainActor{Actor: ActorCLI}, now, false); err != nil {
		t.Fatal(err)
	}
	want("draining", api.Counts{Total: 1, Draining: 1})
}
