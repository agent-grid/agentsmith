package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// usageBeat sends records from build-1's runner build-1-a.
func (f *waitingFixture) usageBeat(t *testing.T, recs ...api.JobUsage) api.HeartbeatResponse {
	t.Helper()
	code, out := f.e.heartbeat(f.build1.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: testHost("build-1"), JobUsage: recs})
	if code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", code, out)
	}
	return decode[api.HeartbeatResponse](t, out)
}

// addMeasured adds a finished job of runner build-1-a and its record: cores
// average cores and mem bytes.
func (f *waitingFixture) addMeasured(t *testing.T, id int, labels string, ageMin int, cores float64, mem uint64) api.JobUsage {
	t.Helper()
	f.addJob(t, id, "acme/web", labels, ageMin, f.build1.MachineID)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET runner_name = 'build-1-a' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	start := f.e.now().Add(-time.Duration(ageMin) * time.Minute).Truncate(time.Second).Add(5 * time.Second)
	disk := mem * 10
	return api.JobUsage{Seq: int64(id), RootHash: "ccccccccccc1", Name: "build-1-a", StartedAt: start, EndedAt: start.Add(25 * time.Second),
		UsageNumbers: api.UsageNumbers{CPUS: cores * 25, PeakCores: cores * 2, MemPeak: mem, MemAvg: mem / 2, MemPeakSampled: true, DiskWrittenBytes: &disk}}
}

func TestJobUsageAPI(t *testing.T) {
	f := newWaitingFixture(t)
	linux := `["self-hosted","linux"]`
	partial := f.addMeasured(t, 303, linux, 20, 90, 9000)
	partial.Partial = true
	res := f.usageBeat(t, f.addMeasured(t, 301, linux, 40, 1, 100), f.addMeasured(t, 302, `["Linux","self-hosted"]`, 30, 3, 300), partial)
	if res.JobUsageRecorded != 303 {
		t.Fatalf("recorded %d", res.JobUsageRecorded)
	}
	f.addJob(t, 304, "acme/web", linux, 10, f.build1.MachineID) // not measured

	want := func(u *api.UsageDemand) {
		t.Helper()
		if u == nil || u.N != 2 || u.AvgCoresP50 != 2 || u.AvgCoresP95 != 2.9 || u.PeakCoresP95 != 5.8 || u.MemPeakP95 != 290 ||
			*u.DiskWrittenP50 != 2000 || *u.DiskWrittenP95 != 2900 {
			t.Fatalf("usage %+v", u)
		}
	}
	jobs := decode[api.List[api.Job]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/jobs?window=1h&machine="+f.build1.MachineID, nil))
	byID := map[int64]*api.JobUsageStats{}
	for _, j := range jobs.Items {
		byID[j.ID] = j.Usage
	}
	if len(byID) != 4 || byID[304] != nil || byID[301] == nil || byID[301].AvgCores != 1 || byID[301].MemPeak != 100 || !byID[303].Partial {
		t.Fatalf("jobs %+v", byID)
	}
	ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
	found := false
	for _, c := range ov.Capability {
		if c.Jobs == 4 {
			found = true
			want(c.Usage)
		} else if c.Usage != nil {
			t.Fatalf("%v: usage without a measured job: %+v", c.Labels, c.Usage)
		}
	}
	if !found || len(ov.Recent) == 0 || ov.Recent[0].Usage != nil || ov.Recent[len(ov.Recent)-1].Usage == nil {
		t.Fatalf("capability %+v, recent %+v", ov.Capability, ov.Recent)
	}
	rep := decode[api.JobUsageReport](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/job-usage?window=1h", nil))
	if len(rep.LabelSets) != 1 || rep.LabelSets[0].Jobs != 4 || len(rep.Jobs) != 1 || rep.Jobs[0].Name != "test" || rep.Jobs[0].Jobs != 4 {
		t.Fatalf("report %+v", rep)
	}
	want(rep.LabelSets[0].Usage)
	want(rep.Jobs[0].Usage)
	other := f.e.mustStatus(http.StatusOK, "GET", "/api/ui/job-usage?window=1h&repos=acme/api", nil)
	if rep := decode[api.JobUsageReport](t, other); len(rep.Jobs) != 0 {
		t.Fatalf("project filter: %+v", rep)
	}

	// The MCP tools give the same numbers.
	job := structured(t, callTool(t, f.e.srv, "get_job", map[string]any{"job_id": 301}))
	if u := job["usage"].(map[string]any); u["avg_cores"] != 1.0 || u["mem_peak_sampled"] != true || u["swap_peak"] != nil {
		t.Fatalf("get_job %v", u)
	}
	if job := structured(t, callTool(t, f.e.srv, "get_job", map[string]any{"job_id": 304})); job["usage"] != nil {
		t.Fatalf("get_job %v", job)
	}
	for _, tc := range []struct {
		args map[string]any
		rows int
	}{
		{map[string]any{"window": "1h"}, 1},
		{map[string]any{"window": "1h", "label_set": []string{"LINUX", "self-hosted"}, "job_name": "test", "repo": "acme/web"}, 1},
		{map[string]any{"window": "1h", "label_set": []string{"linux"}}, 0},
		{map[string]any{"window": "1h", "job_name": "build"}, 0},
	} {
		d := structured(t, callTool(t, f.e.srv, "job_demand", tc.args))
		if len(items(d, "label_sets")) != tc.rows || len(items(d, "jobs")) != tc.rows {
			t.Fatalf("job_demand %v: %v", tc.args, d)
		}
		if tc.rows == 1 {
			row := items(d, "jobs")[0].(map[string]any)
			if u := row["usage"].(map[string]any); row["jobs"] != 4.0 || u["n"] != 2.0 || u["mem_peak_p95"] != 290.0 {
				t.Fatalf("job_demand %v: %v", tc.args, row)
			}
		}
	}
}

// An agent that sends no usage gets a reply without the acknowledgement, and
// its jobs carry no usage at all.
func TestJobUsageOldAgent(t *testing.T) {
	f := newWaitingFixture(t)
	f.addJob(t, 301, "acme/web", `["self-hosted","linux"]`, 40, f.build1.MachineID)
	code, out := f.e.heartbeat(f.build1.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: testHost("build-1")})
	if code != http.StatusOK || strings.Contains(string(out), "job_usage") {
		t.Fatalf("%d %s", code, out)
	}
	for _, path := range []string{"/api/ui/jobs?window=1h", "/api/ui/overview?window=1h"} {
		if body := f.e.mustStatus(http.StatusOK, "GET", path, nil); strings.Contains(string(body), `"usage"`) {
			t.Fatalf("%s: %s", path, body)
		}
	}
}

func TestJobUsageValidation(t *testing.T) {
	good := api.JobUsage{Seq: 1, RootHash: "ccccccccccc1"}
	for name, change := range map[string]func(*api.JobUsage){
		"root hash": func(u *api.JobUsage) { u.RootHash = "../etc" },
		"name":      func(u *api.JobUsage) { u.Name = strings.Repeat("x", 257) },
		"seq":       func(u *api.JobUsage) { u.Seq = 0 },
	} {
		bad := good
		change(&bad)
		if validateHeartbeat(&api.Heartbeat{JobUsage: []api.JobUsage{good, bad}}) == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if validateHeartbeat(&api.Heartbeat{JobUsage: make([]api.JobUsage, maxJobUsage+1)}) == nil {
		t.Error("too many records accepted")
	}
	huge := ^uint64(0)
	good.CPUS, good.PeakCores, good.MemPeak, good.SwapPeak = -1, 1e300, huge, &huge
	hb := &api.Heartbeat{JobUsage: []api.JobUsage{good}}
	if err := validateHeartbeat(hb); err != nil {
		t.Fatal(err)
	}
	if u := hb.JobUsage[0]; u.CPUS != 0 || u.PeakCores != 1e5 || u.MemPeak != maxBytes || *u.SwapPeak != maxBytes {
		t.Fatalf("not clamped: %+v", u)
	}
	if raw, _ := json.Marshal(api.Heartbeat{}); strings.Contains(string(raw), "job_usage") {
		t.Fatal("an empty heartbeat names job_usage")
	}
}
