package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// ranJob stores a finished job that ran on build-1's release runner.
func (f *orgBusyFixture) ranJob(t *testing.T, id int, repo, runner string, runnerID int64, labels string, ago time.Duration) {
	t.Helper()
	f.ranJobOn(t, f.build.MachineID, id, repo, runner, runnerID, labels, ago)
}

func (f *orgBusyFixture) ranJobOn(t *testing.T, machine string, id int, repo, runner string, runnerID int64, labels string, ago time.Duration) {
	t.Helper()
	at := f.e.now().Add(-ago).Unix()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at,
		runner_name, runner_id, ran_on, machine_id, labels_json, synced_at) VALUES (?, 2, ?, 'Release', 'publish', 'completed', 'success', ?, ?, ?, ?, NULLIF(?, 0), 'fleet', ?, ?, ?)`,
		id, repo, at, at, at+60, runner, runnerID, machine, labels, at); err != nil {
		t.Fatal(err)
	}
}

var unknownIdle = strings.Replace(orgMayIdle, "org_only", "runner_labels_unknown", 1)

// #501: a runner whose labels GitHub's record doesn't give is able only for
// labels the jobs it ran prove, and otherwise possible: never a mismatch.
func TestUnknownLabelsProvenByJobs(t *testing.T) {
	const day = 24 * time.Hour
	for name, c := range map[string]struct {
		run  func(*testing.T, *orgBusyFixture)
		want string
	}{
		"no evidence": {func(*testing.T, *orgBusyFixture) {}, unknownIdle},
		"ran such a job": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, 20*day)
		}, orgAbleIdle},
		"ran jobs that together ask for it": {func(t *testing.T, f *orgBusyFixture) {
			f.setAsk(t, `["release-linux","signing"]`)
			f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["Release-Linux"]`, day)
			f.ranJob(t, 802, "acme/web", "build-1-release", 101, `["signing"]`, 2*day)
		}, orgAbleIdle},
		"ran a job for only part of it": {func(t *testing.T, f *orgBusyFixture) {
			f.setAsk(t, `["release-linux","signing"]`)
			f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, day)
		}, unknownIdle},
		"ran it too long ago": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, 31*day)
		}, unknownIdle},
		"another runner of the machine ran it": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "acme/web", "build-1-other", 102, `["release-linux"]`, day)
		}, unknownIdle},
		"its name with another id ran it": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "acme/web", "build-1-release", 99, `["release-linux"]`, day)
		}, unknownIdle},
		"its name ran it for another repo": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "zeta/web", "build-1-release", 101, `["release-linux"]`, day)
		}, unknownIdle},
		"no id on the job": {func(t *testing.T, f *orgBusyFixture) {
			f.ranJob(t, 801, "acme/web", "build-1-release", 0, `["release-linux"]`, day)
		}, orgAbleIdle},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReportedRepoFixture(t)
			c.run(t, f)
			if got := f.orgAnswers(t); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
			ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
			for _, it := range ov.Waiting.Groups[0].Idle {
				if it.Reason == "missing_labels" && it.Runners > 2 { // build-2's two, whose labels are known
					t.Errorf("counted as a mismatch: %+v", it)
				}
			}
			if l := ov.Waiting.LabelsUnknown; len(l) == 0 || l[len(l)-1].Runners == 0 {
				t.Errorf("labels_unknown %+v", l)
			}
		})
	}
}

// A release runner whose labels are not known is named as one when it only
// might take the jobs, busy or not, here and over MCP.
func TestReservedUnknownRunnerIsNamed(t *testing.T) {
	for _, busy := range []bool{true, false} {
		f := newReportedRepoFixture(t)
		f.setAsk(t, `["self-hosted","linux"]`)
		f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, time.Hour)
		f.beatRelease(t, api.RunnerState{Busy: busy})
		g := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Waiting.Groups[0]
		if g.PossibleLabelsUnknown != 1 || len(g.ReservedPossible) != 1 || g.ReservedPossible[0].MachineID != f.build.MachineID ||
			g.ReservedPossible[0].Runners != 1 || g.ReservedPossible[0].LabelsUnknown != 1 || fmt.Sprint(g.ReservedPossible[0].Labels) != "[release-linux]" {
			t.Errorf("busy %v: possible %d, reserved_possible %+v", busy, g.PossibleLabelsUnknown, g.ReservedPossible)
		}
		ev := &mcp.Evidence{}
		mcpWaitWhy(g, ev)
		if len(ev.ReservedPossible) != 1 || ev.ReservedPossible[0].Runners != 1 || ev.ReservedPossible[0].LabelsUnknown != 1 {
			t.Errorf("busy %v: MCP %+v", busy, ev.ReservedPossible)
		}
	}
}

func (f *orgBusyFixture) setAsk(t *testing.T, labels string) {
	t.Helper()
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = ? WHERE status = 'queued'`, labels); err != nil {
		t.Fatal(err)
	}
}

// proofRead is the machines whose jobs were read for label proof.
func (f *orgBusyFixture) proofRead() []string {
	f.e.srv.proof.mu.Lock()
	defer f.e.srv.proof.mu.Unlock()
	return slices.Sorted(maps.Keys(f.e.srv.proof.byMachine))
}

// The filters place a runner before they look at its labels: with labels from
// its runner group its past jobs are not read, and one it no longer has is no
// option of the picker.
func TestFilterLabelsKnownFromGroup(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.saveReleaseGroup(t, nil)
	f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["old-gpu"]`, 5*24*time.Hour)
	for q, want := range map[string]api.RunnerLabelCounts{"": {}, "?runner_labels=old-gpu": {}, "?runner_labels=release-linux": {Total: 1, Online: 1, Reserved: 1}} {
		got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels"+q, nil))
		if slices.Contains(got.Options, "old-gpu") || !slices.Contains(got.Options, "release-linux") || got.ByMachine[f.build.MachineID] != want {
			t.Errorf("%q: options %v, build-1 %+v", q, got.Options, got.ByMachine[f.build.MachineID])
		}
	}
	if got := f.proofRead(); len(got) != 0 {
		t.Errorf("jobs read for %v", got)
	}
	// Without the group's evidence the job is what is known.
	if _, err := f.e.st.DB.Exec(`DELETE FROM github_runner_groups`); err != nil {
		t.Fatal(err)
	}
	if got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels", nil)); !slices.Contains(got.Options, "old-gpu") {
		t.Errorf("no group evidence: options %v", got.Options)
	}
	if got := f.proofRead(); !slices.Equal(got, []string{f.build.MachineID}) {
		t.Errorf("no group evidence: jobs read for %v", got)
	}
}

// A Windows service hint, or a legacy flattened scope, that nothing confirms
// is no registration: the jobs of an owner with that name prove nothing, in
// any view, and are not read.
func TestServiceHintProvesNoLabels(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.ranJobOn(t, f.win.MachineID, 801, "acme-web/app", "win-1-a", 0, `["hinted"]`, time.Hour)
	f.ranJobOn(t, f.win.MachineID, 802, "zeta-tools/app", "win-1-b", 0, `["hinted"]`, time.Hour)
	got := decode[api.RunnerLabels](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/runner-labels?runner_labels=hinted", nil))
	if slices.Contains(got.Options, "hinted") || got.Matching.Total != 0 || got.ByMachine[f.win.MachineID] != (api.RunnerLabelCounts{LabelsUnknown: 2}) {
		t.Errorf("options %v, win-1 %+v", got.Options, got.ByMachine[f.win.MachineID])
	}
	for _, r := range decode[api.MachineDetail](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+f.win.MachineID, nil)).RunnerList {
		if r.LabelsUnknown != api.LabelsNoScope || r.ProvenLabels != nil {
			t.Errorf("%s: %q, proven %v", r.Name, r.LabelsUnknown, r.ProvenLabels)
		}
	}
	if slices.Contains(f.proofRead(), f.win.MachineID) {
		t.Error("read jobs that can prove nothing")
	}
}

// Expired evidence is dropped, whichever machines are asked about.
func TestLabelProofCacheBounded(t *testing.T) {
	f := newReportedRepoFixture(t)
	now := f.e.now()
	for i, want := range [][]string{{"m_1", "m_2"}, {"m_3"}} {
		if _, err := f.e.srv.jobLabelSets(t.Context(), want, now.Add(time.Duration(i)*labelProofTTL)); err != nil {
			t.Fatal(err)
		}
		if got := f.proofRead(); !slices.Equal(got, want) {
			t.Errorf("read %d: %v, want %v", i, got, want)
		}
	}
}

// The job evidence is read once a minute, not at every poll.
func TestLabelProofCached(t *testing.T) {
	f := newReportedRepoFixture(t)
	if got := f.orgAnswers(t); got != unknownIdle {
		t.Fatalf("before: %s", got)
	}
	f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, time.Hour)
	if got := f.orgAnswers(t); got != unknownIdle {
		t.Errorf("within the minute: %s", got)
	}
	f.e.advance(labelProofTTL)
	f.beatRelease(t, api.RunnerState{})
	if got := f.orgAnswers(t); got != orgAbleIdle {
		t.Errorf("a minute later: %s", got)
	}
}

// A runner registered without the default labels, read from the repo's runner
// list: matched by exactly those, and known to lack self-hosted.
func TestRunnerWithoutSelfHostedLabel(t *testing.T) {
	f := newReportedRepoFixture(t)
	if _, err := f.e.st.DB.Exec(`INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
		VALUES ('acme/web', 101, 'build-1-release', 'Linux', 'online', 0, '["release-linux"]', ?)`, f.e.now().Unix()); err != nil {
		t.Fatal(err)
	}
	if got := f.orgAnswers(t); got != orgAbleIdle {
		t.Errorf("\n got %s\nwant %s", got, orgAbleIdle)
	}
	f.setAsk(t, `["self-hosted","release-linux"]`)
	g := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil)).Waiting.Groups[0]
	if g.Cause != api.WaitingNoMatch || g.Eligible+g.Possible != 0 {
		t.Errorf("asks for self-hosted: %+v", g)
	}
}

// GitHub's refusal of the repo's runner list is why the labels are unknown:
// Routing says so, with a fixed code and the HTTP status only.
func TestRunnerListRefusedIsShown(t *testing.T) {
	f := newReportedRepoFixture(t)
	read := func() (api.Routing, string) {
		body := f.e.mustStatus(http.StatusOK, "GET", "/api/ui/repos/acme/web/routing", nil)
		return decode[api.Routing](t, body), string(body)
	}
	if r, _ := read(); r.RunnerList != nil || fmt.Sprint(r.LabelsUnknown) != "[{acme/web list_not_read 1}]" {
		t.Fatalf("never read: %+v %+v", r.RunnerList, r.LabelsUnknown)
	}
	at := f.e.now().Add(-time.Minute)
	if err := f.e.st.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: at, Error: "GitHub returned HTTP 403 asa_TESTTOKEN", Status: 403}); err != nil {
		t.Fatal(err)
	}
	r, body := read()
	if r.RunnerList == nil || r.RunnerList.HTTPStatus != 403 || !r.RunnerList.CheckedAt.Equal(at) || fmt.Sprint(r.LabelsUnknown) != "[{acme/web list_refused 1}]" {
		t.Fatalf("refused: %+v %+v", r.RunnerList, r.LabelsUnknown)
	}
	if strings.Contains(body, "asa_TESTTOKEN") {
		t.Error("the stored error text left the server")
	}
	res := structured(t, callTool(t, f.e.srv, "get_routing", map[string]any{"repo": "acme/web"}))
	if s := fmt.Sprint(res["runner_list"], res["labels_unknown"]); !strings.Contains(s, "http_status:403") || !strings.Contains(s, "list_refused") {
		t.Errorf("get_routing: %s", s)
	}
}

// The machine page and get_machine say where GitHub has the runner when the
// agent says otherwise, and what is known of its labels.
func TestMachineRunnerRegistration(t *testing.T) {
	f := newReportedRepoFixture(t)
	f.ranJob(t, 801, "acme/web", "build-1-release", 101, `["release-linux"]`, time.Hour)
	read := func() (api.Runner, map[string]any) {
		d := decode[api.MachineDetail](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+f.build.MachineID, nil))
		m := structured(t, callTool(t, f.e.srv, "get_machine", map[string]any{"machine": f.build.MachineID}))
		return d.RunnerList[0], m["runners"].([]any)[0].(map[string]any)
	}
	r, m := read()
	if r.Scope != "acme/web" || r.GitHubScope != "" || r.LabelsUnknown != api.LabelsListNotRead || fmt.Sprint(r.ProvenLabels) != "[release-linux]" || r.GitHubLabels != nil {
		t.Errorf("not read: %+v", r)
	}
	if m["labels_unknown"] != "list_not_read" || fmt.Sprint(m["proven_labels"]) != "[release-linux]" || m["github_scope"] != nil {
		t.Errorf("get_machine, not read: %v", m)
	}
	f.saveReleaseGroup(t, nil)
	r, m = read()
	if r.Scope != "acme/web" || r.GitHubScope != "acme" || r.LabelsUnknown != "" || r.ProvenLabels != nil || fmt.Sprint(r.GitHubLabels) != "[release-linux signing]" {
		t.Errorf("listed by the org: %+v", r)
	}
	if m["scope"] != "acme/web" || m["github_scope"] != "acme" || m["labels_unknown"] != nil || fmt.Sprint(m["labels"]) != "[release-linux signing]" {
		t.Errorf("get_machine, listed by the org: %v", m)
	}
}

// what_needs_attention raises a long wait for custom labels too, not only for
// jobs that ask for self-hosted; never one for GitHub's or a provider's.
func TestAttentionWaitWithoutSelfHosted(t *testing.T) {
	for labels, want := range map[string]bool{
		`["release-linux"]`: true, `["self-hosted"]`: true, `["ubuntu-latest"]`: false, `["blacksmith-4vcpu"]`: false, `[]`: false,
	} {
		f := newReportedRepoFixture(t)
		f.setAsk(t, labels)
		att, err := f.e.srv.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got := false
		for _, it := range att.Items {
			got = got || it.Kind == mcp.KindQueueRising && it.Evidence.WaitS != nil
		}
		if got != want {
			t.Errorf("%s: item %v, want %v", labels, got, want)
		}
	}
}
