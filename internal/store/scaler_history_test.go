package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const exampleInstance = "00000000-0000-4000-8000-00000000000a"

// Existing admission tests begin after verification. Tests of the barrier
// itself must start without this fixture.
func seedVerification(t *testing.T, s *Store, p HandsOff) {
	t.Helper()
	for _, m := range p.Machines {
		if _, err := s.DB.Exec("INSERT OR IGNORE INTO machines(id,display_name,created_at) VALUES(?,?,1)", m.MachineID, m.MachineID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO scaler_history SELECT id,?,created_at,?,98000,'owner','records','none',95000,97000 FROM machines WHERE id=?`, m.AzureID, exampleInstance, m.MachineID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestExclusionHistory(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	ctx := t.Context()
	if _, err := s.DB.Exec(`INSERT INTO scaler_actions(at,machine_id,azure_id,action,kind,stage,sent_at)
VALUES(1,'m1','vm-1','start','auto','sent',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHandsOff(ctx, p, false, now); err == nil {
		t.Fatal("enrolled over unresolved legacy start")
	}
	if _, err := s.DB.Exec("UPDATE scaler_actions SET ended_at=2,ended='failed'"); err != nil {
		t.Fatal(err)
	}
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	out := publishRules(t, s, &p, now)
	for _, line := range out.Status {
		if line.State != "blocked" || line.BlockedBy != "history_unverified" || line.HistoryMissing == "" {
			t.Fatal(line)
		}
	}
	v := HistoryVerification{Version: p.Version, MachineID: "m1", AzureID: "vm-1", VMID: exampleInstance, VerifiedBy: "owner", Evidence: "records", OtherWriters: "settled", QuietUntil: now.Unix() - 1800, ActivityReadAt: now.Unix(), AllRequestsResolved: true}
	reads := 0
	state, id := "deallocated", strings.ToUpper(exampleInstance)
	var advance time.Duration
	var during func()
	verify := func(q HistoryVerification, apply bool) (HandsOffStatus, error) {
		return s.VerifyHistory(ctx, q, apply, func() time.Time { return now }, func(_ context.Context, _ api.ScalerAzure, vm string) (string, string, error) {
			if vm != "vm-1" {
				t.Fatal(vm)
			}
			reads++
			if during != nil {
				during()
			}
			now = now.Add(advance)
			return id, state, nil
		})
	}
	if _, err := verify(v, true); err == nil {
		t.Fatal("unregistered machine")
	}
	if _, err := s.DB.Exec("INSERT INTO machines(id,display_name,created_at) VALUES('m1','Build',1)"); err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func(*HistoryVerification){
		func(q *HistoryVerification) { q.Evidence = "" },
		func(q *HistoryVerification) { q.AllRequestsResolved = false },
		func(q *HistoryVerification) { q.OtherWriters = "unknown" },
		func(q *HistoryVerification) { q.QuietUntil++ },
		func(q *HistoryVerification) { q.ActivityReadAt++ },
		func(q *HistoryVerification) { q.QuietUntil--; q.ActivityReadAt-- },
		func(q *HistoryVerification) { q.AzureID = "VM-1" },
		func(q *HistoryVerification) { q.VMID = "invalid" },
	} {
		q := v
		edit(&q)
		if _, err := verify(q, true); err == nil {
			t.Fatal("accepted incomplete history")
		}
	}
	for _, stmt := range []string{
		`INSERT INTO scaler_actions(at,machine_id,action,kind,ended_at,azure_id,tried_at) VALUES(1,'m1','start','auto',2,'other',?)`,
		`INSERT INTO scaler_actions(at,machine_id,action,kind,ended_at,azure_id,called_at) VALUES(1,'other','start','auto',2,'VM-1',?)`,
		`INSERT INTO scaler_stops(id,machine_id,azure_id,hold_id,state,created_at,sent_at) VALUES('example','other','VM-1',1,'off',1,?)`,
	} {
		if _, err := s.DB.Exec(stmt, v.QuietUntil-quietSeconds+1); err != nil {
			t.Fatal(err)
		}
		if _, err := verify(v, true); err == nil {
			t.Fatal("short day")
		}
		if got, err := s.ReadHandsOff(ctx); err != nil || got.Status[0].HistoryNotBefore != now.Unix()+1 {
			t.Fatal(err, got.Status)
		}
		if _, err := s.DB.Exec("DELETE FROM scaler_actions; DELETE FROM scaler_stops"); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 0 {
		t.Fatal("read without prerequisites")
	}
	for _, state = range []string{"running", "stopped", "unknown"} {
		if _, err := verify(v, true); err == nil {
			t.Fatal(state)
		}
	}
	state, id = "deallocated", ""
	if _, err := verify(v, true); err == nil {
		t.Fatal("missing VM identity")
	}
	id = strings.ToUpper(exampleInstance)
	advance = 5 * time.Second
	if _, err := verify(v, true); err == nil {
		t.Fatal("expired proof")
	}
	advance = 0
	if _, err := verify(v, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReadHandsOff(ctx); err != nil || got.Version != 1 || got.Status[0].State != "blocked" {
		t.Fatal("preview", err)
	}
	during = func() { publishRules(t, s, &p, now) }
	if _, err := verify(v, true); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal("stale", err)
	}
	during = nil
	v.Version = p.Version
	got, err := verify(v, true)
	if err != nil || got.Version != 3 || got.Status[0].State != "protected_clear" || got.Status[0].OtherWriters != "settled" || got.Status[1].State != "blocked" {
		t.Fatal(got.Status, err)
	}
	_, token := exampleProof(p.Machines[0], 0)
	released, err := s.ReleaseExclusion(ctx, Release{Version: got.Version, MachineID: "m1", AzureID: "vm-1", ExclusionID: got.Status[0].ExclusionID, Token: token}, true, now)
	if err != nil {
		t.Fatal(err)
	}
	p.Version = released.Version
	a, _ := exampleProof(p.Machines[0], 4)
	if got, err := s.SetHandsOff(ctx, p, false, now, a); err != nil || got.Status[0].State != "protected_clear" {
		t.Fatal("pair verification lost", err)
	}
}

func TestExclusionHistoryInvalidation(t *testing.T) {
	for _, how := range []string{"roster", "revoke", "legacy", "drop"} {
		t.Run(how, func(t *testing.T) {
			s, p, set, now := handsoffFixture(t)
			ctx := t.Context()
			seedVerification(t, s, p)
			if how != "legacy" {
				publishRules(t, s, &p, now)
			}
			switch how {
			case "roster":
				if err := s.UpdateScalerSettings(ctx, "", ActorDashboard, now, func(cur api.ScalerSettings, _ []api.ScalerAction) (api.ScalerSettings, error) {
					cur.Machines = append([]api.ScalerMachine(nil), cur.Machines...)
					cur.Machines[0].AzureID = "vm-new"
					return cur, nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
					t.Fatal(err)
				}
			case "revoke":
				if err := s.Revoke(ctx, "m1", now, RevokeOptions{Force: true}); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				set.StartEnabled = true
				if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
					t.Fatal(err)
				}
				a := api.ScalerAction{Action: "start", MachineID: "m1", AzureID: "vm-1", At: now, Takes: []string{"1"}}
				if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{}); err != nil {
					t.Fatal(err)
				}
			case "drop":
				p.Machines = p.Machines[1:]
				if _, err := s.ChangeHandsOff(ctx, p, HandsOffOptions{Apply: true, AllowDrop: true, WithdrawShutdown: true}, now); err != nil {
					t.Fatal(err)
				}
			}
			if how == "revoke" || how == "roster" {
				var actor string
				if err := s.DB.QueryRow("SELECT actor FROM audit_log WHERE action=? ORDER BY id DESC LIMIT 1", handsOffKey).Scan(&actor); err != nil || actor != ActorDashboard {
					t.Fatal("wrong inventory actor", actor, err)
				}
			}
			var ids string
			if err := s.DB.QueryRow("SELECT group_concat(machine_id) FROM scaler_history").Scan(&ids); err != nil || ids != "m2" {
				t.Fatal(ids, err)
			}
			if got, err := s.ReadHandsOff(ctx); err != nil || how != "legacy" && got.Version != 2 {
				t.Fatal(got.Version, err)
			}
		})
	}
}

func TestExclusionBatch(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	ctx := t.Context()
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	a, token := exampleProof(p.Machines[0], 1)
	b, _ := exampleProof(p.Machines[1], 2)
	a.ExpectedPower = "stopped"
	got, err := s.SetHandsOff(ctx, p, false, now, a, b)
	if err != nil || len(got.Affected) != 2 || got.Status[0].ExpectedPower != "stopped" {
		t.Fatal(err)
	}
	var recorded int
	if err := s.DB.QueryRow("SELECT count(*) FROM scaler_exclusions WHERE recorded=? AND reason='maintenance'", now.Unix()).Scan(&recorded); err != nil || recorded != 2 {
		t.Fatal("both acquisitions must be recorded", err)
	}
	changed := a
	changed.ExpectedPower = "deallocated"
	if _, err := s.SetHandsOff(ctx, p, false, now, changed, b); !errors.Is(err, ErrProof) {
		t.Fatal("changed power", err)
	}
	if _, err := s.ChangeHandsOff(ctx, p, HandsOffOptions{WithdrawShutdown: true}, now, a, b); !errors.Is(err, ErrProof) {
		t.Fatal("changed flags", err)
	}
	edited := got.HandsOff
	// Reordering the inventory must not let a stale repeat restore the old list.
	edited.Machines = []Restriction{got.Machines[1], got.Machines[0]}
	if _, err = s.SetHandsOff(ctx, edited, false, now); err != nil {
		t.Fatal(err)
	}
	again, err := s.SetHandsOff(ctx, p, false, now, a, b)
	if err != nil || again.Version != 2 || again.Machines[0].MachineID != "m2" || len(again.Affected) != 2 || again.Affected[0] != got.Affected[0] || again.Affected[1] != got.Affected[1] {
		t.Fatal("batch replay changed the current list or original ids", err)
	}
	if _, err := s.ReleaseExclusion(ctx, Release{Version: again.Version, MachineID: "m1", AzureID: "vm-1", ExclusionID: got.Status[0].ExclusionID, Token: token}, true, now); err != nil {
		t.Fatal(err)
	}
	repeat, err := s.SetHandsOff(ctx, p, false, now, a, b)
	if !errors.Is(err, ErrSpent) || len(repeat.Affected) != 2 || repeat.Affected[0].EndedVersion == 0 || repeat.Affected[1].EndedVersion != 0 || len(repeat.Status) != 0 {
		t.Fatal("partial success", err)
	}
}

func TestExclusionHistoryRetention(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	a := api.ScalerAction{Action: "start", MachineID: "m1", AzureID: "vm-1", At: now, Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{HandsOffVersion: p.Version}); err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	publishRules(t, s, &p, now)
	later := now.Add(100 * 24 * time.Hour)
	if _, err := s.Janitor(ctx, later); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReadHandsOff(ctx); err != nil || got.Status[0].State != "protected_pending" || len(got.Starts) != 1 || got.Starts[0].RequestID != a.RequestID {
		t.Fatal("forgot unresolved request", err)
	}
	r, err := s.PendingStart(ctx, a.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	r.Power = "deallocated"
	if err := s.RecordStart(ctx, r, StartFailed, "operation_failed", later, later, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReadHandsOff(ctx); err != nil || got.Status[0].State != "protected_clear" || got.Status[0].VerifiedVM != exampleInstance {
		t.Fatal("lost proof after settlement", err)
	}
}

// Exercise the two sides of the rename without a timing race. Split the
// same publish and Commit used by checkpointWrite.commit at that boundary.
func TestExclusionCancellation(t *testing.T) {
	for _, at := range []string{"before begin", "before publish", "after publish", "open", "sync"} {
		t.Run(at, func(t *testing.T) {
			if runtime.GOOS == "windows" && (at == "open" || at == "sync") {
				t.Skip("no directory sync on Windows")
			}
			_, p, set, now := handsoffFixture(t)
			path := filepath.Join(t.TempDir(), "store.db")
			s := fileInventory(t, path)
			if err := s.PutSetting(t.Context(), SettingScaler, set); err != nil {
				t.Fatal(err)
			}
			seedVerification(t, s, p)
			p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
			first := publishRules(t, s, &p, now)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if at == "before begin" {
				cancel()
				if _, err := s.SetHandsOff(ctx, p, false, now); !errors.Is(err, context.Canceled) {
					t.Fatal("accepted cancelled request", err)
				}
			} else {
				func() {
					w, err := s.beginCheckpoint(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer w.close()
					if err := w.voidHistory(ctx, ActorDashboard, "m1", "", now); err != nil {
						t.Fatal(err)
					}
					switch at {
					case "open", "sync":
						w.openDir = func(dir string) (*os.File, error) {
							if at == "open" {
								return nil, os.ErrPermission
							}
							d, err := os.Open(dir)
							if err != nil {
								t.Fatal(err)
							}
							// Force Sync on the acquired handle to fail.
							return d, d.Close()
						}
						err := w.commit(ctx)
						if err == nil || errors.Is(err, ErrUncertain) != (at == "sync") {
							t.Fatalf("wrong outcome on %s failure: %v", at, err)
						}
					case "before publish":
						cancel()
						if err := w.commit(ctx); !errors.Is(err, context.Canceled) {
							t.Fatal("committed after cancellation", err)
						}
					case "after publish":
						if err := w.publish(ctx); err != nil {
							t.Fatal(err)
						}
						if cp, err := readCheckpoint(path + ".handsoff"); err != nil || cp.version != first.Version+1 {
							t.Fatal("checkpoint not published", err)
						}
						cancel()
						if err := w.tx.Commit(); err != nil {
							t.Fatal("cancelled after rename", err)
						}
					}
				}()
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			restored, err := fileInventory(t, path).ReadHandsOff(t.Context())
			if at == "sync" {
				if !errors.Is(err, ErrRollback) {
					t.Fatal("published checkpoint did not block admission", err)
				}
				return
			}
			if err != nil || restored.Status[0].ExclusionID != first.Status[0].ExclusionID {
				t.Fatal("lost exclusion across cancellation", err)
			}
			if at == "after publish" {
				if restored.Version != first.Version+1 || restored.Status[0].BlockedBy != "history_unverified" {
					t.Fatal("invalidation not committed")
				}
			} else if restored.Version != first.Version || restored.Status[0].VerifiedAt == 0 {
				t.Fatal("cancelled edit changed history")
			}
		})
	}
}

func TestExclusionSettlementAudit(t *testing.T) {
	ctx := t.Context()
	_, p, set, now := handsoffFixture(t)
	s := fileInventory(t, filepath.Join(t.TempDir(), "store.db"))
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	seedVerification(t, s, p)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	first := publishRules(t, s, &p, now)
	if _, err := s.DB.Exec("INSERT INTO scaler_actions(at,machine_id,azure_id,action,kind,stage,sent_at,start_request,start_state) VALUES(1,'m1','vm-1','start','auto','sent',1,'example','unknown')"); err != nil {
		t.Fatal(err)
	}
	r, err := s.PendingStart(ctx, "example")
	if err != nil {
		t.Fatal(err)
	}
	r.Power = "deallocated"
	settle := func() error {
		return s.RecordStart(ctx, r, StartFailed, "owner_confirmed_failed", now, time.Time{}, true)
	}
	if _, err = s.DB.Exec("CREATE TRIGGER refuse_audit BEFORE INSERT ON audit_log WHEN NEW.action='scaler_start_failed' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END"); err != nil {
		t.Fatal(err)
	}
	if err := settle(); err == nil || !strings.Contains(err.Error(), "audit unavailable") {
		t.Fatal("expected audit failure", err)
	}
	if got, err := s.ReadHandsOff(ctx); err != nil || got.Version != first.Version || len(got.Starts) != 1 || got.Status[0].State != "protected_pending" {
		t.Fatal("audit failure changed the checkpoint or lost the pending start", err)
	}
	if _, err = s.DB.Exec("DROP TRIGGER refuse_audit"); err != nil {
		t.Fatal(err)
	}
	if err := settle(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReadHandsOff(ctx); err != nil || got.Version != first.Version+1 || len(got.Starts) != 0 || got.Status[0].BlockedBy != "history_unverified" {
		t.Fatal("settlement did not invalidate prior verification", err)
	}
}
