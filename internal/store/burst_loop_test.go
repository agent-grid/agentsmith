package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
)

// A row is only written while both credentials are stored and the settings
// are allowed, and a refused one leaves no audit row.
func TestInsertBurstVMIf(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Unix(1_800_000_000, 0)
	no := errors.New("no")
	insert := func(refuse error) error {
		return s.InsertBurstVMIf(t.Context(), burst.Row{ID: "a", Name: "asb-a", State: burst.Planned, CreatedAt: now},
			func(api.BurstSettings) error { return refuse })
	}
	for _, key := range []string{SecretBurstAzure, SecretBurstGitHub} {
		if err := insert(nil); err == nil {
			t.Fatalf("a row without %s", key)
		}
		if err := s.SetBurstCredential(t.Context(), key, "fake", ActorCLI, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := insert(no); !errors.Is(err, no) {
		t.Errorf("refused settings: %v", err)
	}
	count := func() (rows, audits int) {
		if err := s.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM burst_vms), (SELECT COUNT(*) FROM audit_log WHERE action = ?)`, AuditBurstStart).Scan(&rows, &audits); err != nil {
			t.Fatal(err)
		}
		return rows, audits
	}
	if r, a := count(); r != 0 || a != 0 {
		t.Errorf("after refusals: %d rows, %d audit rows", r, a)
	}
	if err := insert(nil); err != nil {
		t.Error(err)
	}
	if r, a := count(); r != 1 || a != 1 {
		t.Errorf("after the insert: %d rows, %d audit rows", r, a)
	}
}

// Only the runners of VMs that have no outcome yet, by organization.
func TestBurstJobRunners(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, r := range map[string]burst.Row{"a": {RunnerID: 1}, "b": {RunnerID: 2, Outcome: burst.OutcomeRan}, "c": {}} {
		r.ID, r.Name, r.State = id, "asb-"+id, burst.Deleting
		if err := s.InsertBurstVM(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, runner_id) VALUES
		(1, 1, 'Acme/web', 'x', 'completed', 1, 1), (2, 1, 'acme/api', 'x', 'completed', 1, 1), (3, 1, 'other/web', 'x', 'completed', 1, 1),
		(4, 1, 'acme/web', 'x', 'completed', 1, 2), (5, 1, 'acme/web', 'x', 'completed', 1, 3), (6, 1, 'acme/web', 'x', 'queued', 1, NULL), (7, 1, 'acme/web', 'x', 'completed', 1, 0)`); err != nil {
		t.Fatal(err)
	}
	got, err := s.BurstJobRunners(t.Context())
	slices.SortFunc(got, func(a, b burst.RunnerRef) int { return len(a.Org) - len(b.Org) })
	if err != nil || !slices.Equal(got, []burst.RunnerRef{{Org: "acme", ID: 1}, {Org: "other", ID: 1}}) {
		t.Errorf("%+v %v", got, err)
	}
}

// A last list that can't be read counts as one that found a VM.
func TestBurstLastListUnreadable(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutState(t.Context(), StateBurstVMs, "broken"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClearBurstCredential(t.Context(), SecretBurstAzure, ActorCLI, time.Unix(1_800_000_000, 0)); err == nil {
		t.Error("cleared")
	}
}
