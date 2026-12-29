package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
)

// Deterministic, test-only sequence. Hash the bytes, not their printed form.
func exampleProof(m Restriction, seed byte) (Acquisition, string) {
	var b [32]byte
	for i := range b {
		b[i] = byte(i) + seed
	}
	d := sha256.Sum256(b[:])
	return Acquisition{MachineID: m.MachineID, AzureID: m.AzureID, TokenSHA256: hex.EncodeToString(d[:])}, hex.EncodeToString(b[:])
}

func excludedPair(t *testing.T) (*Store, HandsOff, Acquisition, Release, time.Time) {
	t.Helper()
	s, p, _, now := handsoffFixture(t)
	seedVerification(t, s, p)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	a, token := exampleProof(p.Machines[0], 0)
	got, err := s.SetHandsOff(t.Context(), p, false, now, a)
	if err != nil || got.Status[0].State != "protected_clear" || got.Status[0].ExclusionID == "" || !got.Status[0].TokenRequired || got.Status[0].Proof != "present" || got.Status[0].Since != Unix(now) {
		t.Fatal("acquire", err)
	}
	return s, p, a, Release{Version: got.Version, MachineID: a.MachineID, AzureID: a.AzureID, ExclusionID: got.Status[0].ExclusionID, Token: token}, now
}

func TestExclusionTwoWriters(t *testing.T) {
	s, p, _, req, now := excludedPair(t)
	for _, version := range []int64{0, req.Version} {
		for _, edit := range []string{"clear", "omit", "swap", "replace", "reason", "wait"} {
			next := p
			next.Version = version
			next.Machines = slices.Clone(p.Machines)
			next.Machines[1].IdleS = 20
			m := &next.Machines[0]
			switch edit {
			case "clear":
				m.HandsOff = false
			case "omit":
				next.Machines = next.Machines[1:]
			case "swap":
				m.AzureID = "vm-3"
			case "replace":
				m.MachineID = "m3"
			case "reason":
				m.Reason = "unrelated"
			case "wait":
				m.IdleS = 1
			}
			want := ErrProof
			if version == 0 {
				want = ErrHandsOffVersion
			}
			if _, err := s.SetHandsOff(t.Context(), next, true, now); !errors.Is(err, want) {
				t.Fatalf("%s v%d: %v", edit, version, err)
			}
			r, err := s.ReadHandsOff(t.Context())
			if err != nil || r.Version != 1 || r.Status[0].ExclusionID != req.ExclusionID || r.Machines[1].IdleS != 0 {
				t.Fatal("partial write", err)
			}
		}
	}
}

func TestExclusionReplay(t *testing.T) {
	s, p, a, req, now := excludedPair(t)
	next := p
	next.Version = req.Version
	next.Machines = slices.Clone(p.Machines)
	next.Machines[1].IdleS = 480
	if _, err := s.SetHandsOff(t.Context(), next, false, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r, err := s.SetHandsOff(t.Context(), p, false, now.Add(2*time.Hour), a)
	if err != nil || r.Outcome != "replayed" || r.Version != 2 || r.CommittedVersion != 1 || r.Status[0].ExclusionID != req.ExclusionID || r.Machines[1].IdleS != 480 || r.Status[0].Since != Unix(now) {
		t.Fatal("repeat lost id or replayed edits", err)
	}
	p.Machines[1].IdleS = 100
	if _, err := s.SetHandsOff(t.Context(), p, false, now, a); !errors.Is(err, ErrProof) {
		t.Fatal("modified replay", err)
	}
}

func TestExclusionBinding(t *testing.T) {
	s, p, a, req, now := excludedPair(t)
	other, wrong := exampleProof(p.Machines[0], 3)
	for _, bad := range []string{"", wrong, strings.ToUpper(req.Token), req.Token[2:], strings.Repeat("a", 64), a.TokenSHA256} {
		r := req
		r.Token = bad
		if _, err := s.ReleaseExclusion(t.Context(), r, true, now); !errors.Is(err, ErrProof) {
			t.Fatal("accepted invalid proof")
		}
	}
	p.Version = 1
	if _, err := s.SetHandsOff(t.Context(), p, false, now, other); !errors.Is(err, ErrProof) {
		t.Fatal("second token", err)
	}
	req.AzureID = "vm-2"
	if _, err := s.ReleaseExclusion(t.Context(), req, true, now); !errors.Is(err, ErrProof) {
		t.Fatal("wrong pair", err)
	}
	a.MachineID, a.AzureID = "m2", "vm-2"
	if _, err := s.SetHandsOff(t.Context(), p, false, now, a); !errors.Is(err, ErrProof) {
		t.Fatal("reused token", err)
	}
	d := sha256.Sum256(make([]byte, 32))
	for _, bad := range []string{"", "invalid", strings.Repeat("0", 64), hex.EncodeToString(d[:]), strings.ToUpper(other.TokenSHA256)} {
		other.TokenSHA256 = bad
		if _, err := s.PlanHandsOff(t.Context(), p, false, now, other); !errors.Is(err, ErrProof) {
			t.Fatal("accepted placeholder")
		}
	}
}

func TestExclusionShutdown(t *testing.T) {
	s, p, _, req, now := excludedPair(t)
	p.Version = 1
	p.Machines[0].ShutdownProtected = false
	for _, apply := range []bool{false, true} {
		if _, err := s.ChangeHandsOff(t.Context(), p, HandsOffOptions{Apply: apply}, now); err == nil || !strings.Contains(err.Error(), "--withdraw-shutdown") {
			t.Fatal("implicit withdrawal", err)
		}
	}
	got, err := s.ChangeHandsOff(t.Context(), p, HandsOffOptions{Apply: true, WithdrawShutdown: true}, now.Add(time.Hour))
	if err != nil || got.Status[0].State != "blocked" || got.Status[0].Since != Unix(now) || got.Status[0].ExclusionID != req.ExclusionID {
		t.Fatal("tightening", err)
	}
	p.Version = 2
	p.Machines[0].ShutdownProtected = true
	if _, err := s.SetHandsOff(t.Context(), p, false, now); !errors.Is(err, ErrProof) {
		t.Fatal("restored protection without release", err)
	}
}

func TestExclusionReleaseReplay(t *testing.T) {
	s, p, a, req, now := excludedPair(t)
	ctx := t.Context()
	if _, err := s.ReleaseExclusion(ctx, req, false, now); err != nil {
		t.Fatal(err)
	}
	r, err := s.ReleaseExclusion(ctx, req, true, now)
	if err != nil || r.Version != 2 || r.Machines[0].HandsOff || r.Machines[0].Reason != "" || r.Machines[0].IdleS != 900 {
		t.Fatal("release", err)
	}
	p.Version = r.Version
	newer, _ := exampleProof(p.Machines[0], 10)
	got, err := s.SetHandsOff(ctx, p, false, now, newer)
	if err != nil || got.Status[0].ExclusionID == req.ExclusionID {
		t.Fatal("new exclusion", err)
	}
	if _, err = s.DB.Exec("DELETE FROM audit_log"); err != nil {
		t.Fatal(err)
	}
	again, err := s.ReleaseExclusion(ctx, req, true, now)
	if err != nil || again.Outcome != "already_released" || again.CommittedVersion != 2 || again.Version != 3 || again.Affected[0].ExclusionID != req.ExclusionID || again.Status[0].ExclusionID != got.Status[0].ExclusionID || !again.Status[0].HandsOff {
		t.Fatal("late release changed new exclusion", err)
	}
	req.Version = 3
	if _, err := s.ReleaseExclusion(ctx, req, true, now); !errors.Is(err, ErrSpent) {
		t.Fatal("modified retry", err)
	}
	if _, err := s.SetHandsOff(ctx, p, false, now, a); !errors.Is(err, ErrSpent) {
		t.Fatal("spent acquire", err)
	}
}

func TestExclusionSpent(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	for i := range p.Machines {
		p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
	}
	a, _ := exampleProof(p.Machines[0], 0)
	b, token := exampleProof(p.Machines[1], 1)
	r, err := s.SetHandsOff(t.Context(), p, false, now, a, b)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ReleaseExclusion(t.Context(), Release{Version: 1, MachineID: b.MachineID, AzureID: b.AzureID, Token: token, ExclusionID: r.Status[1].ExclusionID}, true, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHandsOff(t.Context(), p, false, now, a, b); !errors.Is(err, ErrSpent) {
		t.Fatal("partially ended batch", err)
	}
}

func TestExclusionEmergency(t *testing.T) {
	s, p, a, req, now := excludedPair(t)
	ctx := t.Context()
	emergency := req
	emergency.Token = ""
	if _, err := s.BreakGlass(ctx, emergency, true, now); err == nil {
		t.Fatal("missing reason")
	}
	emergency.Reason = "lost_proof"
	if _, err := s.BreakGlass(ctx, emergency, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BreakGlass(ctx, emergency, true, now); err != nil {
		t.Fatal(err)
	}
	again, err := s.BreakGlass(ctx, emergency, true, now)
	if err != nil || again.Outcome != "already_released" || !again.Affected[0].Emergency {
		t.Fatal("repeat emergency", err)
	}
	r, err := s.ReleaseExclusion(ctx, req, true, now)
	if !errors.Is(err, ErrEmergency) || r.Version != 2 || !r.Affected[0].Emergency || r.Affected[0].EndedAt != Unix(now) {
		t.Fatal("history", err)
	}
	if _, err := s.SetHandsOff(ctx, p, false, now, a); !errors.Is(err, ErrSpent) {
		t.Fatal("resurrected", err)
	}
	var audit string
	if err := s.DB.QueryRow("SELECT group_concat(detail_json) FROM audit_log").Scan(&audit); err != nil || strings.Count(audit, "lost_proof") != 1 || !strings.Contains(audit, req.ExclusionID) {
		t.Fatal("missing audit", err)
	}
	public, _ := json.Marshal([]any{r, a, req})
	visible := fmt.Sprintf("%+v %#v %s %s", a, req, public, audit)
	if strings.Contains(visible, a.TokenSHA256) || strings.Contains(visible, req.Token) {
		t.Fatal("proof leaked")
	}
}

func TestExclusionPreservesOpen(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	permit, err := s.PermitStop(ctx, "m1", "vm-1", h.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	a, token := exampleProof(p.Machines[0], 0)
	got, err := s.SetHandsOff(ctx, p, false, now, a)
	if err != nil || got.Status[0].State != "protected_pending" {
		t.Fatal("not pending", err)
	}
	r, err := s.ReleaseExclusion(ctx, Release{Version: got.Version, MachineID: "m1", AzureID: "vm-1", Token: token, ExclusionID: got.Status[0].ExclusionID}, true, now)
	if err != nil || len(r.Status[0].Open) != 2 || !slices.Contains(r.Status[0].Open, "permit") || permit.ID == "" {
		t.Fatal("release changed power work", err)
	}
}

func fileInventory(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestExclusionRestore(t *testing.T) {
	ctx := t.Context()
	_, p, set, now := handsoffFixture(t)
	path := filepath.Join(t.TempDir(), "store.db")
	s := fileInventory(t, path)
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("VACUUM INTO ?", path+".before"); err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "repair"
	a, token := exampleProof(p.Machines[0], 0)
	initial, err := s.SetHandsOff(ctx, p, false, now, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = fileInventory(t, path)
	replay, err := s.SetHandsOff(ctx, p, false, now, a)
	if err != nil || replay.Outcome != "replayed" || replay.Affected[0] != initial.Affected[0] {
		t.Fatal("restart", err)
	}
	if info, err := os.Stat(path + ".handsoff"); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("private checkpoint")
	}
	snapshot, closeSnapshot, err := OpenSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSnapshot()
	if _, err := snapshot.HandsOff(ctx); err != nil {
		t.Fatal("diagnostic snapshot", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".before", path); err != nil {
		t.Fatal(err)
	}
	s = fileInventory(t, path)
	out, err := s.ReadHandsOff(ctx)
	if !errors.Is(err, ErrRollback) || !out.Unreadable || out.RecoveryVersion != 1 || out.Status[0].State != "blocked" {
		t.Fatal("rollback not detected", err)
	}
	if _, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil); !errors.Is(err, ErrRollback) {
		t.Fatal("admitted after rollback", err)
	}
	if _, err := s.SetHandsOff(ctx, p, false, now, a); !errors.Is(err, ErrRollback) {
		t.Fatal("overwrote checkpoint", err)
	}
	if _, err := s.RepairHandsOff(ctx, 1, true, now); err == nil {
		t.Fatal("silent repair")
	}
	recover := func(v int64, apply bool) (HandsOffStatus, error) { return s.ReconcileHandsOff(ctx, v, apply, now) }
	if _, err := recover(2, true); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal("stale recovery", err)
	}
	set.StopEnabled = true
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := recover(1, true); err == nil {
		t.Fatal("switch on")
	}
	set.StopEnabled = false
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if r, err := recover(1, false); err != nil || len(r.Status) != 0 {
		t.Fatal("preview", err)
	}
	got, err := recover(1, true)
	if err != nil || got.Controller != "owner" || got.Version != 2 || len(got.Status) != 2 {
		t.Fatal("reconcile", err)
	}
	for _, m := range got.Status {
		if !m.HandsOff || m.Reason != "verify_inventory" || m.State != "blocked" || m.TokenRequired || m.ExclusionID == "" {
			t.Fatal("unsafe recovery", m)
		}
	}
	if _, err := s.ReleaseExclusion(ctx, Release{Version: 2, MachineID: a.MachineID, AzureID: a.AzureID, ExclusionID: initial.Status[0].ExclusionID, Token: token}, true, now); !errors.Is(err, ErrProof) {
		t.Fatal("stale id", err)
	}
	if err := os.Remove(path + ".handsoff"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandsOff(ctx); !errors.Is(err, ErrRollback) {
		t.Fatal("missing checkpoint", err)
	}
}

// The last published file can be ahead of an enrolled database, either after
// restoring an older snapshot or after losing the last SQLite commit.
func TestExclusionEnrolledRestore(t *testing.T) {
	ctx := t.Context()
	_, p, set, now := handsoffFixture(t)
	path := filepath.Join(t.TempDir(), "store.db")
	s := fileInventory(t, path)
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "repair"
	proof, token := exampleProof(p.Machines[0], 0)
	first, err := s.SetHandsOff(ctx, p, false, now, proof)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("VACUUM INTO ?", path+".before"); err != nil {
		t.Fatal(err)
	}
	old := Release{Version: first.Version, MachineID: proof.MachineID, AzureID: proof.AzureID, ExclusionID: first.Status[0].ExclusionID, Token: token}
	if _, err := s.ReleaseExclusion(ctx, old, true, now); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".before", path); err != nil {
		t.Fatal(err)
	}
	s = fileInventory(t, path)
	if status, err := s.ReadHandsOff(ctx); !errors.Is(err, ErrRollback) || !status.Unreadable || status.RecoveryVersion != 2 {
		t.Fatal("checkpoint ahead of enrolled database missed", err)
	}
	if _, err := s.AskHold(ctx, "m2", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil); !errors.Is(err, ErrRollback) {
		t.Fatal("new work on a previously available machine", err)
	}
	recovered, err := s.ReconcileHandsOff(ctx, 2, true, now)
	if err != nil || recovered.Version != 3 || recovered.Controller != "owner" || len(recovered.Status) != 2 {
		t.Fatal("reconciliation", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = fileInventory(t, path)
	got, err := s.ReadHandsOff(ctx)
	if err != nil || got.Version != 3 || len(got.Status) != 2 {
		t.Fatal("reopen", err)
	}
	notices, err := s.ExclusionNotices(ctx, now.Add(-time.Hour))
	if err != nil || len(notices) != 3 || !notices[0].Repair || !notices[1].Repair || notices[0].MachineID == notices[1].MachineID || !notices[2].Ended {
		t.Fatal("reconciliation must notify for both recovered pairs and retain the earlier notice", err)
	}
	for i, m := range got.Status {
		if !m.HandsOff || got.Machines[i].ShutdownProtected || m.Reason != "verify_inventory" || m.State != "blocked" || m.TokenRequired || m.ExclusionID == "" || m.ExclusionID == old.ExclusionID || m.ExclusionID != recovered.Status[i].ExclusionID {
			t.Fatal("lost recovery protection", m)
		}
	}
	if _, err := s.SetHandsOff(ctx, p, false, now, proof); !errors.Is(err, ErrSpent) {
		t.Fatal("lost spent proof history", err)
	}
	old.Version = got.Version
	if _, err := s.ReleaseExclusion(ctx, old, true, now); err == nil {
		t.Fatal("old proof released the new protection")
	}
}

func checkNoticeDefaults(t *testing.T, s *Store, want int) {
	t.Helper()
	var n int
	if err := s.DB.QueryRow("SELECT count(*) FROM scaler_exclusions WHERE recorded=0 AND by_uid=-1 AND by_name='' AND reason=''").Scan(&n); err != nil || n != want {
		t.Fatal("unexpected notice metadata", n, err)
	}
}

func TestExclusionUpgrade(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "prevent_restart"
	p.Version = 8
	ctx := t.Context()
	if err := s.PutSetting(ctx, handsOffKey, HandsOffRecord{HandsOff: p, Changed: Unix(now), Since: map[string]int64{"m1": Unix(now)}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSetting(ctx, handsOffVersion, p.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("DROP TABLE scaler_history; DROP TABLE scaler_exclusions; DROP TABLE scaler_checkpoint; DROP TABLE alarms; ALTER TABLE dropped_runners DROP COLUMN machine_id; ALTER TABLE runners DROP COLUMN no_default_labels; ALTER TABLE runners DROP COLUMN busy_since; DELETE FROM schema_migrations WHERE version>=45"); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadHandsOff(ctx)
	if err != nil || got.Version != 8 || got.Status[0].State != "blocked" || got.Status[0].TokenRequired || got.Status[0].Proof != "missing_recovery_required" || got.Status[0].ExclusionID == "" {
		t.Fatal("lost v44 exclusion", err)
	}
	checkNoticeDefaults(t, s, 1)
	_, token := exampleProof(p.Machines[0], 0)
	req := Release{MachineID: "m1", AzureID: "vm-1", Version: 8, Token: token, ExclusionID: got.Status[0].ExclusionID}
	if _, err := s.ReleaseExclusion(ctx, req, true, now); !errors.Is(err, ErrProof) {
		t.Fatal("unproven release", err)
	}
	req.Token, req.Reason = "", "legacy_verified"
	if _, err := s.BreakGlass(ctx, req, true, now); err != nil {
		t.Fatal(err)
	}
}

func TestExclusionCheckpointFailure(t *testing.T) {
	_, p, set, now := handsoffFixture(t)
	path := filepath.Join(t.TempDir(), "database")
	s := fileInventory(t, path)
	if err := s.PutSetting(t.Context(), SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("CREATE TRIGGER reject_checkpoint BEFORE INSERT ON scaler_checkpoint BEGIN SELECT RAISE(ABORT,'injected failure'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHandsOff(t.Context(), p, false, now); err == nil {
		t.Fatal("accepted failed checkpoint")
	}
	if r, err := s.ReadHandsOff(t.Context()); err != nil || r.Version != 0 {
		t.Fatal("partial commit", err)
	}
	if err := os.WriteFile(path+".handsoff", []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if r, err := s.ReadHandsOff(t.Context()); !errors.Is(err, ErrRollback) || r.RecoveryVersion != 0 {
		t.Fatal("unverifiable evidence", err)
	}
	if _, err := s.ReconcileHandsOff(t.Context(), 1, true, now); !errors.Is(err, ErrRollback) {
		t.Fatal("accepted corrupt checkpoint", err)
	}
}
