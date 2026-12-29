package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// ownLabels: build-1 has one idle acme/web runner that AgentSmith registered
// with size-s, and one job waits for [self-hosted, linux, size-s].
type ownLabels struct {
	*waitingFixture
}

func newOwnLabels(t *testing.T) ownLabels {
	t.Helper()
	f := ownLabels{newWaitingFixture(t)}
	f.exec(`DELETE FROM jobs WHERE id <> 201`)
	f.exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","size-s"]' WHERE id = 201`)
	return f
}

func (f ownLabels) exec(q string, args ...any) {
	f.e.t.Helper()
	if _, err := f.e.st.DB.Exec(q, args...); err != nil {
		f.e.t.Fatal(err)
	}
}

// report sends build-1's heartbeat as JSON, with more beside the runner's
// known fields: another version of the agent.
func (f ownLabels) report(more map[string]any) {
	f.e.t.Helper()
	r := map[string]any{"root_hash": "ccccccccccc1", "name": "linux-x64-1", "scope": "acme/web", "managed": true, "listener": true, "busy": false, "labels": []string{"size-s"}}
	for k, v := range more {
		r[k] = v
	}
	h := testHost("build-1")
	h.OS, h.Arch = "linux", "amd64"
	if code, out := f.e.heartbeat(f.build1.AgentToken, map[string]any{"sent_at": f.e.now(), "host": h, "runners_ok": true, "samples": []any{}, "runners": []any{r}}); code != http.StatusOK {
		f.e.t.Fatalf("heartbeat: %d %s", code, out)
	}
}

// want checks every place that says whether the runner can take the job.
func (f ownLabels) want(when string, able bool) {
	t := f.e.t
	t.Helper()
	n := map[bool]int{true: 1}[able]
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if g := ov.Waiting.Groups; len(g) != 1 || g[0].Eligible != n || g[0].Possible != 0 {
		t.Errorf("%s: waiting %+v, want %d able", when, g, n)
	}
	inv := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=self-hosted,size-s", nil))
	if inv.Matching.Total != n || inv.Matching.LabelsUnknown != 0 {
		t.Errorf("%s: label filter %+v, want %d", when, inv.Matching, n)
	}
	p, err := f.e.srv.waitingPicture(t.Context(), f.e.now())
	if err != nil {
		t.Fatal(err)
	}
	settings, err := f.e.st.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	in, err := f.e.srv.scalerInput(t.Context(), f.e.now(), p, settings, scalerLast{})
	if err != nil || len(in.Demand) != 1 {
		t.Fatalf("%s: scaler demand %+v: %v", when, in.Demand, err)
	}
	serves := 0
	for _, m := range in.Machines {
		for _, s := range m.Slots {
			if s.Serves[in.Demand[0].Requires] {
				serves++
			}
		}
	}
	if serves != n {
		t.Errorf("%s: the scaler counts %d runners for %s, want %d", when, serves, in.Demand[0].Requires, n)
	}
	tw := decode[api.TestWorkflow](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/test-workflow", nil))
	if got := slices.ContainsFunc(tw.RunsOn, func(l string) bool { return strings.Contains(l, "Linux, X64") }); got != able {
		t.Errorf("%s: suggested runs-on %q", when, tw.RunsOn)
	}
}

// While GitHub's list is not read, a runner that was registered without its
// default labels is not taken for one that has them.
func TestNoDefaultLabelsReported(t *testing.T) {
	f := newOwnLabels(t)
	f.report(nil) // an older agent: as before
	f.want("no field", true)
	f.report(map[string]any{"no_default_labels": true})
	f.want("without the defaults", false)
	runners := decode[api.MachineDetail](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+f.build1.MachineID, nil)).RunnerList
	if len(runners) != 1 || !runners[0].NoDefaultLabels {
		t.Errorf("runner %+v", runners)
	}
	// A job for its own labels alone reaches it.
	f.exec(`UPDATE jobs SET labels_json = '["size-s"]' WHERE id = 201`)
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	if g := ov.Waiting.Groups; len(g) != 1 || g[0].Eligible != 1 {
		t.Errorf("runs-on: size-s: %+v", g)
	}
	f.exec(`UPDATE jobs SET labels_json = '["self-hosted","linux","size-s"]' WHERE id = 201`)
	f.report(nil) // registered again with the defaults, or an older agent
	f.want("field gone", true)
	// What a later agent adds is not in the way.
	f.report(map[string]any{"no_default_labels": true, "from_a_later_version": 1})
	f.want("unknown field beside it", false)
}

// Once GitHub's list has the runner, its labels are what counts, either way.
func TestGitHubLabelsGoFirst(t *testing.T) {
	f := newOwnLabels(t)
	list := func(labels string) {
		f.exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at) VALUES ('acme/web', 501, 'linux-x64-1', 'Linux', 'online', 0, ?, ?)
			ON CONFLICT DO UPDATE SET labels_json = excluded.labels_json`, labels, f.e.now().Unix())
	}
	f.report(map[string]any{"no_default_labels": true})
	list(`["self-hosted","Linux","X64","size-s"]`)
	f.want("GitHub has the defaults", true)
	list(`["size-s"]`)
	f.want("GitHub has none", false)
}
