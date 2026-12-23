package store

import (
	"path/filepath"
	"strings"
	"testing"
)

// v25 adds job_usage behind burst_vms (v23) and the disks (v24). A database
// already at v24 gets it, so no earlier entry may be renumbered.
func TestMigrateJobUsage(t *testing.T) {
	const v = 25
	if len(migrations) < v || !strings.Contains(migrations[v-1], "CREATE TABLE job_usage ") {
		t.Fatalf("job_usage must be migration v%d, among %d", v, len(migrations))
	}
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:v-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if hasColumn(t, old, "job_usage", "job_id") {
		t.Fatal("v24 already has job_usage")
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := schemaVersion(t, s); got != len(migrations) || !hasColumn(t, s, "job_usage", "job_id") || !hasColumn(t, s, "machines", "swap_total") {
		t.Fatalf("schema v%d", got)
	}
}
