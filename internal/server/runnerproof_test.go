package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// ranJob stores a finished job that ran on build-1's release runner.
func (f *orgBusyFixture) ranJob(t *testing.T, id int, repo, runner string, runnerID int64, labels string, ago time.Duration) {
	t.Helper()
	at := f.e.now().Add(-ago).Unix()
	if _, err := f.e.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, workflow_name, name, status, conclusion, created_at, started_at, completed_at,
		runner_name, runner_id, ran_on, machine_id, labels_json, synced_at) VALUES (?, 2, ?, 'Release', 'publish', 'completed', 'success', ?, ?, ?, ?, NULLIF(?, 0), 'fleet', ?, ?, ?)`,
		id, repo, at, at, at+60, runner, runnerID, f.build.MachineID, labels, at); err != nil {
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
