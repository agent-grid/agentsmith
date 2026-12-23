package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestQueryJobsProviderPages(t *testing.T) {
	ctx := t.Context()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	// 500 other jobs, then every 50th is Blacksmith: matches are sparse.
	for i := 1; i <= 500; i++ {
		labels, name := `["self-hosted"]`, "build-9"
		if i%50 == 0 {
			labels, name = `["blacksmith-4vcpu-ubuntu-2404"]`, "blacksmith-4vcpu-ubuntu-2404-x"
		}
		if _, err := st.DB.ExecContext(ctx, `INSERT INTO jobs(id,run_id,repo,workflow_name,name,status,conclusion,created_at,
			runner_id,runner_name,runner_group_name,ran_on,labels_json,html_url) VALUES (?,1,'acme/web','Checks','Test','completed','success',?,?,?,'Default','other',?,'')`,
			i, base.Add(time.Duration(i)*time.Second).Unix(), i, name, labels); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.QueryJobs(ctx, JobQuery{Provider: api.ProviderBlacksmith, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[0].ID != 500 || got[3].ID != 350 || got[0].Provider != api.ProviderBlacksmith {
		t.Fatalf("got %d jobs, first %+v", len(got), got)
	}
	all, err := st.QueryJobs(ctx, JobQuery{Provider: api.ProviderBlacksmith, Limit: 50})
	if err != nil || len(all) != 10 {
		t.Fatalf("all = %d, %v", len(all), err)
	}
	// ran_on splits what the database holds as "other".
	for ranOn, want := range map[string]int{api.RanOnOwnNoAgent: 490, api.RanOnOther: 10, api.RanOnHosted: 0} {
		got, err := st.QueryJobs(ctx, JobQuery{RanOn: ranOn})
		if err != nil || len(got) != want {
			t.Fatalf("ran_on %s = %d jobs, want %d (%v)", ranOn, len(got), want, err)
		}
		for _, job := range got {
			if job.RanOn != ranOn {
				t.Fatalf("ran_on %s returned %+v", ranOn, job.Job)
			}
		}
	}
	page, err := st.QueryJobs(ctx, JobQuery{RanOn: api.RanOnOther, Limit: 4})
	if err != nil || len(page) != 4 || page[3].ID != 350 {
		t.Fatalf("ran_on page = %d, %v", len(page), err)
	}
	if got, err := st.QueryJobs(ctx, JobQuery{RanOn: api.RanOnOther, Provider: api.ProviderOwnNoAgent}); err != nil || len(got) != 0 {
		t.Fatalf("contradicting filters = %d, %v", len(got), err)
	}
	fleet, err := st.QueryJobs(ctx, JobQuery{Provider: api.ProviderFleet})
	if err != nil || len(fleet) != 0 {
		t.Fatalf("fleet = %d, %v", len(fleet), err)
	}
}
