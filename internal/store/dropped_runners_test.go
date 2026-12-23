package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// v28 is added to a v27 database (#558's idle times), whose runners stay as
// they are, and from then on what an agent stops reporting is remembered
// until the Janitor's retention is over.
func TestDroppedRunnersAreRemembered(t *testing.T) {
	const version = 28
	if len(migrations) < version || !strings.Contains(migrations[version-1], "CREATE TABLE dropped_runners") || !strings.Contains(migrations[version-2], "ADD COLUMN idle_at ") {
		t.Fatalf("dropped_runners must be migration v%d, right after the idle times, among %d", version, len(migrations))
	}
	all := migrations
	defer func() { migrations = all }()
	path := filepath.Join(t.TempDir(), "v27.db")
	migrations = all[:version-1]
	old, err := Open(path)
	migrations = all[:version]
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_1', 'build-1', 'x', 1);
		INSERT INTO runners (machine_id, root_hash, name, scope, github_runner_id, first_seen_at, last_seen_at, idle_at, idle_since)
		VALUES ('m_1', 'a00000000001', 'build-1-a', 'acme', 101, 1, 1, 9, 8), ('m_1', 'a00000000002', 'build-1-b', 'acme/web', NULL, 1, 1, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var idleAt, idleSince int64
	if err := s.DB.QueryRow(`SELECT idle_at, idle_since FROM runners WHERE root_hash = 'a00000000001'`).Scan(&idleAt, &idleSince); err != nil || idleAt != 9 || idleSince != 8 || schemaVersion(t, s) != version {
		t.Fatalf("after v28: idle %d since %d, v%d, %v", idleAt, idleSince, schemaVersion(t, s), err)
	}

	t0 := time.Unix(1_800_000_000, 0)
	beat := func(at time.Time, runners ...api.RunnerState) {
		t.Helper()
		if _, err := s.ApplyHeartbeat(t.Context(), "m_1", at, api.Heartbeat{SentAt: at, Host: api.Host{Hostname: "build-1"}, RunnersOK: true, Runners: runners}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step, want string) {
		t.Helper()
		got, err := s.DroppedRunners(t.Context(), []string{"BUILD-1-A", "build-1-b", "build-1-z"}, []int64{101})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range got {
			out = append(out, fmt.Sprintf("%s %s %d +%d", d.Name, d.Scope, d.ID, int(d.At.Sub(t0).Seconds())))
		}
		if strings.Join(out, ", ") != want {
			t.Errorf("%s: %v, want %s", step, out, want)
		}
	}
	a := api.RunnerState{RootHash: "a00000000001", Name: "build-1-a", Scope: "acme", GitHubRunnerID: 101}
	b := api.RunnerState{RootHash: "a00000000002", Name: "build-1-b", Scope: "acme/web"}
	z := api.RunnerState{RootHash: "a00000000001", Name: "build-1-z", Scope: "acme", GitHubRunnerID: 102}
	beat(t0, a, b)
	want("both reported", "")
	beat(t0.Add(time.Second), z, b)
	want("registered again in its directory", "build-1-a acme 101 +1")
	beat(t0.Add(2*time.Second), z)
	want("one removed", "build-1-a acme 101 +1, build-1-b acme/web 0 +2")
	beat(t0.Add(3*time.Second), a)
	beat(t0.Add(4 * time.Second))
	want("back, then dropped again", "build-1-a acme 101 +4, build-1-b acme/web 0 +2, build-1-z acme 102 +3")
	if res, err := s.Janitor(t.Context(), t0.Add(SampleRetention+3*time.Second)); err != nil || res.DroppedRunners != 1 {
		t.Fatalf("janitor: %+v, %v", res, err)
	}
	want("after the retention", "build-1-a acme 101 +4, build-1-z acme 102 +3")
}
