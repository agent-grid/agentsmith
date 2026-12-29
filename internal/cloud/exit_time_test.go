package cloud

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHistoryJobTimes(t *testing.T) {
	prefix, _, _ := strings.Cut(historyEmpty, `"github":`)
	for _, tc := range []struct {
		name, status, conclusion   string
		queued, started, completed int64
		want                       bool
	}{
		{"start before queue", "in_progress", "", 20, 10, 0, false},
		{"finish before start", "completed", "failure", 10, 30, 20, false},
		{"finish before queue without start", "completed", "cancelled", 20, 0, 10, false},
		{"finish before start without queue", "completed", "success", 0, 20, 10, false},
		{"negative", "queued", "", -1, 0, 0, false},
		{"out of range", "completed", "success", 0, 0, 253402300800, false},
		{"same second", "completed", "success", 10, 10, 10, true},
		{"unknown queue", "in_progress", "", 0, 10, 0, true},
		{"unknown start", "completed", "skipped", 10, 0, 20, true},
		{"only finish", "completed", "cancelled", 0, 0, 20, true},
		{"unknown finish", "completed", "failure", 10, 20, 0, true},
		{"only queue", "waiting", "", 10, 0, 0, true},
		{"all unknown", "completed", "neutral", 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use the exporter's projection, including zero-valued fields.
			view, err := json.Marshal(ghView{
				Connected: true,
				Repos:     []ghRepo{{ID: 7, Name: "acme/web", Enabled: true}},
				Jobs: []ghJob{{ID: 42, Repo: "acme/web", Status: tc.status, Conclusion: tc.conclusion,
					Queued: tc.queued, Started: tc.started, Completed: tc.completed}},
			})
			if err != nil {
				t.Fatal("cannot encode fixture")
			}
			var snapshot historyExport
			if decodeHistory([]byte(prefix+`"github":`+string(view)+"}"), &snapshot) != tc.want {
				t.Fatalf("expected valid = %t", tc.want)
			}
			if tc.want {
				job := snapshot.Jobs[0]
				if job.Queued != tc.queued || job.Started != tc.started || job.Completed != tc.completed {
					t.Error("job times changed")
				}
			}
		})
	}
}
