package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// The transaction that writes a stop looks once more at the hold it is sent
// under and at the stored jobs: whatever a held runner may have got, may still
// get or may have lost since the hold was asked for refuses the stop. What its
// labels were before counts, and what they are now, together.
func TestStopRechecksHeldWork(t *testing.T) {
	asked := time.Unix(1_750_000_000, 0)
	now := asked.Add(7 * time.Minute)
	type job struct {
		repo, status, end string
		labels            []string
		runner            int64
		seen, over        time.Duration // before now; over 0: GitHub gave no end
	}
	fits := []string{"Size-S", "linux"}
	for name, c := range map[string]struct {
		job
		only []string // the repositories that may use the runner; nil: not said
		want error
		let  bool // it is a week old, and was let go during the hold
	}{
		"nothing": {job: job{status: "queued", labels: []string{"windows"}}},
		// A run in any of these states can still give the job to a runner.
		"queued":      {job: job{status: "queued", labels: fits}, want: ErrScalerWork},
		"waiting":     {job: job{status: "waiting", labels: fits}, want: ErrScalerWork},
		"pending":     {job: job{status: "pending", labels: fits}, want: ErrScalerWork},
		"requested":   {job: job{status: "requested", labels: fits}, want: ErrScalerWork},
		"other label": {job: job{status: "waiting", labels: []string{"linux", "release"}}},
		"no labels":   {job: job{status: "queued"}, want: ErrScalerWork},
		"stop-hold":   {job: job{status: "queued", labels: []string{"stop-hold"}}, want: ErrScalerWork},
		"both sets":   {job: job{status: "queued", labels: []string{"linux", "Stop-Hold"}}, want: ErrScalerWork},

		"another owner":     {job: job{repo: "other/web", status: "queued", labels: fits}},
		"a second repo":     {job: job{repo: "acme/app", status: "queued", labels: fits}, only: []string{"acme/web", "Acme/App"}, want: ErrScalerWork},
		"a repo not let in": {job: job{repo: "acme/app", status: "queued", labels: fits}, only: []string{"acme/web"}},
		"which not said":    {job: job{repo: "acme/app", status: "queued", labels: fits}, want: ErrScalerWork},

		"let go after a week":         {job: job{status: "queued", labels: fits}, let: true, want: ErrScalerWork},
		"last seen before the hold":   {job: job{status: "queued", labels: fits, seen: 8 * time.Minute}},
		"cancelled meanwhile":         {job: job{status: "completed", end: "cancelled", labels: fits, over: 2 * time.Minute}, want: ErrScalerWork},
		"cancelled before":            {job: job{status: "completed", end: "cancelled", labels: fits, over: 8 * time.Minute}},
		"its run is gone":             {job: job{status: "completed", end: "gone", labels: fits}, want: ErrScalerWork},
		"gone before":                 {job: job{status: "completed", end: "gone", labels: fits, seen: 8 * time.Minute}},
		"skipped":                     {job: job{status: "completed", end: "skipped", labels: fits, over: 2 * time.Minute}},
		"cancelled, other labels":     {job: job{status: "completed", end: "cancelled", labels: []string{"windows"}, over: time.Minute}},
		"at work, whatever it asked":  {job: job{status: "in_progress", labels: []string{"windows"}, runner: 1}, want: ErrScalerWork},
		"at work elsewhere":           {job: job{status: "in_progress", labels: fits, runner: 2}},
		"was at work":                 {job: job{status: "completed", end: "success", labels: []string{"windows"}, runner: 1, over: time.Minute}, want: ErrScalerWork},
		"was at work before the hold": {job: job{status: "completed", end: "success", labels: fits, runner: 1, over: 8 * time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			s := openTokens(t)
			h, err := s.AskHold(t.Context(), "m1", []scaler.Listener{{Scope: "Acme", ID: 1, Name: "build-1-a", Labels: []string{"size-s", "Linux"}}}, asked, nil)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(c.labels)
			if c.labels == nil {
				raw = []byte("[]")
			}
			repo, runner, over := c.repo, any(nil), any(nil)
			if repo == "" {
				repo = "acme/web"
			}
			if c.runner != 0 {
				runner = c.runner
			}
			if c.over != 0 {
				over = Unix(now.Add(-c.over))
			}
			created, let := asked.Add(-time.Hour), any(nil)
			if c.let {
				created, let = asked.Add(-7*24*time.Hour), Unix(asked.Add(time.Minute))
			}
			if _, err := s.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, labels_json, runner_id, created_at, released_at, completed_at, synced_at) VALUES (1, 1, ?, 'test', ?, ?, ?, ?, ?, ?, ?, ?)`,
				repo, c.status, c.end, string(raw), runner, Unix(created), let, over, Unix(now.Add(-c.seen))); err != nil {
				t.Fatal(err)
			}
			check := ScalerCheck{Hold: h.ID}
			if c.only != nil {
				check.Listeners = []StopListener{{ID: 1, Repos: c.only}}
			}
			if err := bindHold(t, s, check, "m1", addStop(t, s, "m1", now), now); !errors.Is(err, c.want) {
				t.Errorf("%v, want %v", err, c.want)
			}
		})
	}
}

// Without the job labels that every runner had before, nobody can say what the
// machine is needed for: no stop.
func TestStopNeedsTheLabelsFromBefore(t *testing.T) {
	now := time.Unix(1_750_000_000, 0)
	for name, labels := range map[string][]string{"not known": nil, "none": {}, "only the hold's own": {"stop-hold"}, "held already": {"size-s", "STOP-HOLD"}} {
		s := openTokens(t)
		h, err := s.AskHold(t.Context(), "m1", []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"size-s"}}, {Scope: "acme", ID: 2, Name: "build-1-b", Labels: labels}}, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := bindHold(t, s, ScalerCheck{Hold: h.ID}, "m1", addStop(t, s, "m1", now), now); !errors.Is(err, ErrNoHold) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
