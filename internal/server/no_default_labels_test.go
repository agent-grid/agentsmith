package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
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

// newOnlyRunners: build-1 is the only machine, so what it reports is all the
// runners that acme/web has.
func newOnlyRunners(t *testing.T) ownLabels {
	t.Helper()
	e := newTestEnv(t)
	e.watch("acme/web")
	f := ownLabels{&waitingFixture{e: e, build1: e.mustEnroll()}}
	e.login()
	return f
}

// suggested sends build-1's runners (name → what it reports beyond the usual)
// and is what the test workflow then suggests for acme/web. Every line has to
// reach one of the runners whose labels are given.
func (f ownLabels) suggested(runners map[string]map[string]any, have ...[]string) []string {
	t := f.e.t
	t.Helper()
	var list []any
	for i, name := range slices.Sorted(maps.Keys(runners)) {
		r := map[string]any{"root_hash": fmt.Sprintf("ccccccccccc%d", i+1), "name": name, "scope": "acme/web", "managed": true, "listener": true, "busy": false}
		maps.Copy(r, runners[name])
		list = append(list, r)
	}
	h := testHost("build-1")
	h.OS, h.Arch = "linux", "amd64"
	if code, out := f.e.heartbeat(f.build1.AgentToken, map[string]any{"sent_at": f.e.now(), "host": h, "runners_ok": true, "samples": []any{}, "runners": list}); code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	tw := decode[api.TestWorkflow](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/test-workflow", nil))
	want := ""
	if len(tw.RunsOn) > 0 {
		want = helloYAML(tw.RunsOn[0])
	}
	if tw.RunsOn == nil || tw.YAML != want {
		t.Errorf("runs_on %q with the workflow\n%s", tw.RunsOn, tw.YAML)
	}
	n := 0
	for _, r := range runners {
		if r["scope"] == nil {
			n++
		}
	}
	if len(tw.Pools) != 1 || tw.Pools[0].Runners != n {
		t.Errorf("pools %+v, want all %d runners of the repo", tw.Pools, n)
	}
	for _, l := range tw.RunsOn {
		asks := strings.Split(strings.Trim(l, "[]"), ", ")
		if !slices.ContainsFunc(have, func(h []string) bool { ok, _ := routing.Match(h, asks); return ok }) {
			t.Errorf("%s reaches none of the runners %q", l, have)
		}
	}
	return tw.RunsOn
}

// Only a line that one of the repo's own runners takes is suggested: a job
// with any other would wait forever.
func TestSuggestedLineReachesARunner(t *testing.T) {
	type m = map[string]any
	bare := func(labels ...string) m { return m{"no_default_labels": true, "labels": labels} }
	full := func(labels ...string) []string { return append([]string{"self-hosted", "Linux", "X64"}, labels...) }
	size := []string{"size-s"}
	for _, c := range []struct {
		name    string
		runners map[string]m
		have    [][]string
		want    []string
	}{
		{"only without the defaults", map[string]m{"r1": bare("size-s")}, [][]string{size}, []string{"[size-s]"}},
		{"both kinds", map[string]m{"r1": bare("size-s"), "r2": {"labels": size}}, [][]string{size, full("size-s")},
			[]string{"[self-hosted, Linux, X64, size-s]", "[size-s]"}},
		{"an online one first", map[string]m{"r1": bare("size-s"), "r2": {"labels": size, "listener": false}}, [][]string{size, full("size-s")},
			[]string{"[size-s]", "[self-hosted, Linux, X64, size-s]"}},
		{"each line once", map[string]m{"r1": bare("size-s"), "r2": bare("size-s")}, [][]string{size}, []string{"[size-s]"}},
		{"ci goes first", map[string]m{"r1": bare("size-s", "ci")}, [][]string{{"size-s", "ci"}}, []string{"[ci]"}},
		{"from before roles", map[string]m{"r1": {"labels": []string{"agentsmith"}}}, [][]string{full("agentsmith")}, []string{"[self-hosted, Linux, X64, agentsmith]"}},
		{"a role before that one", map[string]m{"r1": bare("agentsmith", "size-s")}, [][]string{{"agentsmith", "size-s"}}, []string{"[size-s]"}},
		{"not an organization's", map[string]m{"r1": bare("size-s"), "r2": {"scope": "acme", "labels": []string{"size-m"}}}, [][]string{size}, []string{"[size-s]"}},
		{"no role", map[string]m{"r1": {"labels": []string{}}}, nil, []string{}},
		{"held before a stop", map[string]m{"r1": bare("stop-hold")}, nil, []string{}},
		{"a release runner", map[string]m{"r1": bare("size-s", "acme-release")}, nil, []string{}},
		{"labels not known", map[string]m{"r1": {"managed": false}}, nil, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOnlyRunners(t)
			if got := f.suggested(c.runners, c.have...); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// Once GitHub's list has the runner, the line is made of its labels, whatever
// the agent says, an older one too. A role asked for last goes first.
func TestSuggestedLineFollowsGitHub(t *testing.T) {
	type m = map[string]any
	f := newOnlyRunners(t)
	list := func(labels string) {
		f.exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at) VALUES ('acme/web', 501, 'linux-x64-1', 'Linux', 'online', 0, ?, ?)
			ON CONFLICT DO UPDATE SET labels_json = excluded.labels_json`, labels, f.e.now().Unix())
	}
	want := func(when string, r m, have []string, line ...string) {
		t.Helper()
		if got := f.suggested(map[string]m{"linux-x64-1": r}, have); !slices.Equal(got, line) {
			t.Errorf("%s: got %q, want %q", when, got, line)
		}
	}
	older, own := m{"labels": []string{"size-s"}}, m{"labels": []string{"size-s"}, "no_default_labels": true}
	all := []string{"self-hosted", "Linux", "X64", "size-s"}
	want("older agent, list not read", older, all, "[self-hosted, Linux, X64, size-s]")
	list(`["size-s"]`)
	want("older agent, GitHub has none", older, []string{"size-s"}, "[size-s]")
	list(`["self-hosted","Linux","X64","size-s"]`)
	want("GitHub has the defaults", own, all, "[self-hosted, Linux, X64, size-s]")
	list(`["size-s","size-m"]`)
	want("two roles", own, []string{"size-s", "size-m"}, "[size-s]")
	if got := runnerLine(api.Host{OS: "linux", Arch: "amd64"}, []string{"size-s", "size-m"}, []string{"x; id", "size-l", "size-m"}); got != "[size-m]" {
		t.Errorf("the request's role: %s", got)
	}
	list(`["stop-hold"]`)
	want("held before a stop", own, nil)
}

// A runner removed and added again under its name has a new id. Until GitHub's
// list is read again, the old entry says nothing about it.
func TestRegisteredAgainUnderItsName(t *testing.T) {
	type m = map[string]any
	f := newOwnLabels(t)
	old := func(labels string) {
		f.exec(`DELETE FROM gh_runners`)
		f.exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at) VALUES ('acme/web', 501, 'linux-x64-1', 'Linux', 'online', 0, ?, ?)`, labels, f.e.now().Unix())
	}
	old(`["self-hosted","Linux","X64","size-s"]`)
	f.report(m{"github_runner_id": 501})
	f.want("before", true)
	f.report(m{"github_runner_id": 502, "no_default_labels": true})
	f.want("added again without the defaults", false)
	old(`["size-s"]`)
	f.report(m{"github_runner_id": 501, "no_default_labels": true})
	f.want("the same registration", false)

	f = newOnlyRunners(t)
	for _, c := range []struct {
		name, listed string
		runner       m
		want         []string
	}{
		{"without the defaults now", `["self-hosted","Linux","X64","size-s"]`, m{"no_default_labels": true}, []string{"[size-s]"}},
		{"with another role", `["size-m"]`, m{"no_default_labels": true}, []string{"[size-s]"}},
		{"the agent can't say", `["self-hosted","Linux","X64","size-s"]`, m{}, []string{}},
		{"the agent can't say, none before", `["size-s"]`, m{}, []string{}},
		{"not registered by AgentSmith", `["size-s"]`, m{"managed": false}, []string{}},
	} {
		old(c.listed)
		r := m{"labels": []string{"size-s"}, "github_runner_id": 502}
		maps.Copy(r, c.runner)
		if got := f.suggested(map[string]m{"linux-x64-1": r}, []string{"size-s"}); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
		f.exec(`UPDATE gh_runners SET id = 502, labels_json = '["size-s"]'`) // read again
		if got := f.suggested(map[string]m{"linux-x64-1": r}, []string{"size-s"}); !slices.Equal(got, []string{"[size-s]"}) {
			t.Errorf("%s, list read again: got %q", c.name, got)
		}
	}
}
