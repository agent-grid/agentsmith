package store

import (
	"strings"
	"testing"
	"time"
)

// Every fast read asks for each watched repository's open runs, so the query
// must go by the status and never read all the runs a repository ever had.
func TestQueueRunsUsesTheStatusIndex(t *testing.T) {
	s := openTokens(t)
	rows, err := s.DB.Query(`EXPLAIN QUERY PLAN `+queueRunsSQL(time.Unix(1_800_000_000, 0)), "acme/web")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	plan := ""
	for rows.Next() {
		var a, b, c int
		var d string
		if err := rows.Scan(&a, &b, &c, &d); err != nil {
			t.Fatal(err)
		}
		plan += d + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "runs_by_status") || strings.Contains(plan, "runs_by_repo_created") || strings.Contains(plan, "SCAN runs") {
		t.Errorf("plan:\n%s\nwant the runs searched by runs_by_status", plan)
	}
	if _, err := s.QueueRuns(t.Context(), "acme/web", time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
}
