package analytics

import (
	"fmt"
	"strings"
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
		out.Machines[1].DisplayName != "Blacksmith" || out.Machines[1].ProviderName != "Blacksmith" || out.Machines[1].Provider != api.ProviderBlacksmith {
		t.Fatalf("columns = %+v", out.Machines)
	}
	row := out.Rows[0]
	if row.Fastest != "provider:blacksmith" || row.Cells["provider:blacksmith"].P50S != 60 {
		t.Fatalf("row = %+v", row)
	}
	nearMetric(t, row.Cells["provider:blacksmith"].QueueP50S, 5)
	nearMetric(t, row.Cells["build-1"].QueueP50S, 1)
}

// Outside the fleet a hosted service splits by runs-on labels, an
// unmanaged self-hosted runner by its name, and a user rule stays one group;
// all compare with the fleet machine on the same job.
func TestBenchmarksExternalColumns(t *testing.T) {
	var jobs []store.JobRecord
	add := func(p, ranOn, runner string, d float64, labels ...string) {
		job := api.Job{Repo: "acme/web", Workflow: "Checks", Name: "Test", Conclusion: "success", Provider: p, RanOn: ranOn,
			DurationS: metric(d), RunnerName: runner, Labels: labels}
		if p == api.ProviderFleet {
			job.MachineID, job.MachineName = "build-1", "build-1"
		}
		jobs = append(jobs, store.JobRecord{Job: job})
	}
	for i := range 3 {
		n := fmt.Sprint(i)
		add(api.ProviderFleet, api.RanOnFleet, "build-1-a", 90, "self-hosted", "linux")
		add(api.ProviderGitHub, api.RanOnHosted, "GitHub Actions "+n, 120, "ubuntu-latest")
		add(api.ProviderGitHub, api.RanOnHosted, "GitHub Actions "+n, 300, "Windows-Latest")
		add(api.ProviderGitHubLarger, api.RanOnHosted, "GitHub Actions "+n, 80, "ubuntu-24.04-8core", "ubuntu-24.04-8core")
		add(api.ProviderOwnNoAgent, api.RanOnOwnNoAgent, "own-1", 170, "self-hosted", "linux")
		add(api.ProviderOther, api.RanOnOther, "ci-linux-2", 150, "self-hosted", "linux")
		add(api.ProviderOther, api.RanOnOther, "", 200, "self-hosted", "linux")
		add("custom:Lab", api.RanOnOther, "lab-"+n, 60, "self-hosted", "lab")
	}
	// Two runs only: not enough for a column.
	add(api.ProviderOther, api.RanOnOther, "ci-linux-3", 10)
	add(api.ProviderOther, api.RanOnOther, "ci-linux-3", 10)
	out := Benchmarks(jobs, "7d", "", "")
	type col struct{ id, name, provider string }
	want := []col{
		{"build-1", "build-1", ""},
		{"provider:own-no-agent:own-1", "own-1", "Your runners without an agent"},
		{"provider:github:ubuntu-latest", "ubuntu-latest", "GitHub-hosted"},
		{"provider:github:windows-latest", "windows-latest", "GitHub-hosted"},
		{"provider:github-larger:ubuntu-24.04-8core", "ubuntu-24.04-8core", "GitHub larger runners"},
		{"provider:custom:Lab", "Lab", "Lab"},
		{"provider:other", "Other", "Other"},
		{"provider:other:ci-linux-2", "ci-linux-2", "Other"},
	}
	if len(out.Machines) != len(want) {
		t.Fatalf("columns = %+v", out.Machines)
	}
	for i, w := range want {
		m := out.Machines[i]
		if m.ID != w.id || m.DisplayName != w.name || m.ProviderName != w.provider {
			t.Fatalf("column %d = %+v, want %+v", i, m, w)
		}
	}
	row := out.Rows[0]
	if row.Fastest != "provider:custom:Lab" || len(row.Cells) != len(want) {
		t.Fatalf("row = %+v", row)
	}
	nearMetric(t, row.Cells["provider:github:ubuntu-latest"].Ratio, 2)
	nearMetric(t, row.Cells["build-1"].Ratio, 1.5)
}

func TestReposShareProvider(t *testing.T) {
	rec := func(p, ranOn, name string) store.JobRecord {
		return store.JobRecord{Job: api.Job{Repo: "acme/web", Workflow: "Checks", Name: "Test", Provider: p, RanOn: ranOn, MachineName: name}}
	}
	items := Repos([]store.JobRecord{
		rec(api.ProviderBlacksmith, api.RanOnOther, "other"), rec(api.ProviderOther, api.RanOnOther, "other"),
		rec(api.ProviderGitHub, api.RanOnHosted, "GitHub-hosted"),
	}, nil, nil)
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

// Own runners without an agent get a hint of their own, never the one about
// GitHub-hosted and unclassified runners (#546).
func TestCapacityHintOwnRunnersWithoutAgent(t *testing.T) {
	hints := func(ranOn string) (own, outside bool) {
		job := store.JobRecord{Job: api.Job{RanOn: ranOn, Status: "completed", Conclusion: "success", DurationS: metric(60)}}
		for _, h := range Capacity(CapacityInput{Window: "7d", Jobs: []store.JobRecord{job}, NoDemand: true}).Hints {
			own = own || strings.Contains(h.Text, "your runners without an agent")
			outside = outside || strings.Contains(h.Text, "GitHub-hosted or unclassified")
		}
		return own, outside
	}
	if own, outside := hints(api.RanOnOwnNoAgent); !own || outside {
		t.Errorf("own runner: own hint %v, outside hint %v", own, outside)
	}
	if own, outside := hints(api.RanOnOther); own || !outside {
		t.Errorf("other runner: own hint %v, outside hint %v", own, outside)
	}
}
