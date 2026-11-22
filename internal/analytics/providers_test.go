package analytics

import (
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestBenchmarksProviderColumn(t *testing.T) {
	var jobs []store.JobRecord
	add := func(p, machine string, d, q float64) {
		job := api.Job{Repo: "acme/web", Workflow: "Checks", Name: "Test", Conclusion: "success", Provider: p,
			DurationS: metric(d), QueueS: metric(q), MachineID: machine, MachineName: machine}
		if p == api.ProviderFleet {
			job.RanOn = api.RanOnFleet
		} else {
			job.RanOn, job.MachineID, job.MachineName = api.RanOnOther, "", "other"
		}
		jobs = append(jobs, store.JobRecord{Job: job})
	}
	for range 3 {
		add(api.ProviderBlacksmith, "", 60, 5)
		add(api.ProviderFleet, "build-1", 90, 1)
	}
	out := Benchmarks(jobs, "7d", "", "")
	if len(out.Machines) != 2 || out.Machines[0].ID != "build-1" || out.Machines[1].ID != "provider:blacksmith" ||
		out.Machines[1].DisplayName != "Blacksmith" || out.Machines[1].Provider != api.ProviderBlacksmith {
		t.Fatalf("columns = %+v", out.Machines)
	}
	row := out.Rows[0]
	if row.Fastest != "provider:blacksmith" || row.Cells["provider:blacksmith"].P50S != 60 {
		t.Fatalf("row = %+v", row)
	}
	nearMetric(t, row.Cells["provider:blacksmith"].QueueP50S, 5)
	nearMetric(t, row.Cells["build-1"].QueueP50S, 1)
}

func TestReposShareProvider(t *testing.T) {
	rec := func(p, ranOn, name string) store.JobRecord {
		return store.JobRecord{Job: api.Job{Repo: "acme/web", Workflow: "Checks", Name: "Test", Provider: p, RanOn: ranOn, MachineName: name}}
	}
	items := Repos([]store.JobRecord{
		rec(api.ProviderBlacksmith, api.RanOnOther, "other"), rec(api.ProviderOther, api.RanOnOther, "other"),
		rec(api.ProviderGitHub, api.RanOnHosted, "GitHub-hosted"),
	}, nil)
	shares := items[0].Workflows[0].Jobs[0].Machines
	got := map[string]string{}
	for _, s := range shares {
		got[s.Provider] = s.MachineName
	}
	want := map[string]string{api.ProviderBlacksmith: "Blacksmith", api.ProviderOther: "other", api.ProviderGitHub: "GitHub-hosted"}
	if len(got) != 3 || got[api.ProviderBlacksmith] != want[api.ProviderBlacksmith] || got[api.ProviderOther] != "other" || got[api.ProviderGitHub] != "GitHub-hosted" {
		t.Fatalf("shares = %+v", shares)
	}
}
