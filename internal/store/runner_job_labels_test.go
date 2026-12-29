package store

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// Only jobs that ran on the machines asked for, inside the window, each
// distinct label set once per runner and repo.
func TestRunnerJobLabels(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	since := now.Add(-30 * 24 * time.Hour)
	for _, m := range []string{"m_1", "m_2"} {
		if _, err := st.DB.Exec(`INSERT INTO machines (id, display_name, created_at) VALUES (?, ?, 0)`, m, m); err != nil {
			t.Fatal(err)
		}
	}
	for i, j := range []struct {
		machine, status, conclusion, labels string
		runner                              any
		created, started                    time.Duration // before now
	}{
		{"m_1", "completed", "success", `["release-linux"]`, 7, 2 * time.Hour, time.Hour},
		{"m_1", "completed", "failure", `["release-linux"]`, 7, 3 * time.Hour, 2 * time.Hour}, // same set again
		{"m_1", "in_progress", "", `["signing"]`, nil, time.Hour, time.Minute},
		{"m_1", "completed", "skipped", `["skipped"]`, 7, time.Hour, time.Hour},
		{"m_1", "completed", "success", `["old"]`, 7, 800 * time.Hour, 799 * time.Hour},
		{"m_1", "completed", "success", `[]`, 7, time.Hour, time.Hour},
		{"m_1", "completed", "success", `null`, 7, time.Hour, time.Hour}, // GitHub sent no labels field
		{"m_2", "completed", "success", `["other-machine"]`, 8, time.Hour, time.Hour},
	} {
		if _, err := st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, created_at, started_at, runner_id, runner_name, machine_id, labels_json)
			VALUES (?, 1, 'acme/web', 'job', ?, ?, ?, ?, ?, 'build-1-release', ?, ?)`,
			i+1, j.status, j.conclusion, now.Add(-j.created).Unix(), now.Add(-j.started).Unix(), j.runner, j.machine, j.labels); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.RunnerJobLabels(ctx, []string{"m_1"}, since)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, r := range got {
		lines = append(lines, fmt.Sprint(r.MachineID, " ", r.RunnerID, " ", r.RunnerName, " ", r.Repo, " ", r.Labels))
	}
	slices.Sort(lines)
	want := []string{"m_1 0 build-1-release acme/web [signing]", "m_1 7 build-1-release acme/web [release-linux]"}
	if !slices.Equal(lines, want) {
		t.Errorf("got %q\nwant %q", lines, want)
	}
	if none, err := st.RunnerJobLabels(ctx, nil, since); err != nil || none != nil {
		t.Errorf("no machines: %v %v", none, err)
	}
}
