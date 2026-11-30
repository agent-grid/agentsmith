package store

import (
	"context"
	"testing"
)

// SetupFacts.Job (issue #189): EXISTS, not a count of every job, with the
// same answer: none, only hosted, then one fleet job among many.
func TestSetupFactsJob(t *testing.T) {
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	job := func(id int, ranOn string) {
		t.Helper()
		if _, err := st.DB.Exec(`INSERT INTO jobs(id,run_id,repo,name,status,created_at,ran_on) VALUES (?,1,'acme/web','test','completed',1,?)`, id, ranOn); err != nil {
			t.Fatal(err)
		}
	}
	got := func() bool {
		t.Helper()
		f, err := st.SetupFacts(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return f.Job
	}
	if got() {
		t.Fatal("no jobs: Job is true")
	}
	for i := range 200 {
		job(i+1, "hosted")
	}
	if got() {
		t.Fatal("only hosted jobs: Job is true")
	}
	job(1000, "fleet")
	if !got() {
		t.Fatal("a fleet job: Job is false")
	}
}
