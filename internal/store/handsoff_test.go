package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

func handsoffFixture(t *testing.T) (*Store, HandsOff, api.ScalerSettings, time.Time) {
	t.Helper()
	s, now := openTokens(t), time.Unix(1750000000, 0)
	set := api.DefaultScalerSettings()
	set.Mode = api.ScalerDryRun
	set.Machines = []api.ScalerMachine{{MachineID: "m1", AzureID: "vm-1"}, {MachineID: "m2", AzureID: "vm-2"}}
	if err := s.PutSetting(t.Context(), SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	p := HandsOff{Controller: "owner", Machines: []Restriction{
		{MachineID: "m1", AzureID: "vm-1", ShutdownProtected: true, IdleS: 900},
		{MachineID: "m2", AzureID: "vm-2", ShutdownProtected: true},
	}}
	return s, p, set, now
}

func publishRules(t *testing.T, s *Store, p *HandsOff, now time.Time) HandsOffStatus {
	t.Helper()
	old, err := s.HandsOff(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var proofs []Acquisition
	for i, m := range p.Machines {
		prev, _ := old.pair(m.MachineID, m.AzureID)
		if m.HandsOff && !prev.HandsOff {
			a, _ := exampleProof(m, byte(i))
			proofs = append(proofs, a)
		}
	}
	out, err := s.SetHandsOff(t.Context(), *p, false, now, proofs...)
	if err != nil || out.Version != p.Version+1 {
		t.Fatalf("receipt %+v, %v", out, err)
	}
	p.Version = out.Version
	return out
}

func controlled(t *testing.T) (*Store, HandsOff, time.Time) {
	t.Helper()
	s, p, set, now := handsoffFixture(t)
	seedVerification(t, s, p)
	publishRules(t, s, &p, now)
	p.Controller = "scaler"
	publishRules(t, s, &p, now)
	set.StartEnabled, set.StopEnabled = true, true
	if err := s.PutSetting(t.Context(), SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	return s, p, now
}

func TestHandsoffTransfer(t *testing.T) {
	s, p, set, now := handsoffFixture(t)
	ctx := t.Context()
	rejected := func() {
		t.Helper()
		if _, err := s.SetHandsOff(ctx, p, false, now); err == nil {
			t.Fatalf("accepted %+v", p)
		}
	}
	p.Controller = "scaler"
	rejected()
	p.Controller = "owner"
	publishRules(t, s, &p, now)
	if err := s.UpdateScalerSettings(ctx, "", ActorCLI, now, func(cur api.ScalerSettings, _ []api.ScalerAction) (api.ScalerSettings, error) {
		cur.StartEnabled = true
		return cur, nil
	}); !errors.Is(err, ErrHandsOff) {
		t.Fatalf("start while owner controls power: %v", err)
	}
	p.Controller = "scaler"
	p.Machines[0].IdleS++
	rejected()
	p.Machines[0].IdleS--
	publishRules(t, s, &p, now)
	p.Controller = "owner"
	set.StopEnabled = true
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	rejected()
	set.StopEnabled = false
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	rejected()
	if err := s.ReleaseHold(ctx, h.ID, now, "test"); err != nil {
		t.Fatal(err)
	}
	rejected()
	if err := s.CloseHold(ctx, h.ID, now, ""); err != nil {
		t.Fatal(err)
	}
	publishRules(t, s, &p, now)
	if got, err := s.ScalerSettings(ctx); err != nil || got.StopEnabled || got.StartEnabled {
		t.Fatalf("switches changed: %+v %v", got, err)
	}
}

func TestHandsoffVersion(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	prev := p
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	publishRules(t, s, &p, now)
	if _, err := s.SetHandsOff(ctx, prev, false, now); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal("old writer", err)
	}
	p.Machines[1].IdleS = 1400
	r := publishRules(t, s, &p, now.Add(48*time.Hour))
	if r.Since["m1"] != now.Unix() || r.Status[0].State != "protected_clear" || r.Status[0].EffectiveIdleS != 900 {
		t.Fatal(r)
	}
	p.Machines = p.Machines[1:]
	if _, err := s.SetHandsOff(ctx, p, false, now); err == nil {
		t.Fatal("silent drop")
	}
	if _, err := s.SetHandsOff(ctx, p, true, now); !errors.Is(err, ErrProof) {
		t.Fatal("dropped protected pair", err)
	}
	_, token := exampleProof(r.Machines[0], 0)
	released, err := s.ReleaseExclusion(ctx, Release{Version: p.Version, MachineID: "m1", AzureID: "vm-1", ExclusionID: r.Status[0].ExclusionID, Token: token}, true, now)
	if err != nil {
		t.Fatal(err)
	}
	p.Version = released.Version
	if got, err := s.ChangeHandsOff(ctx, p, HandsOffOptions{Apply: true, AllowDrop: true, WithdrawShutdown: true}, now); err != nil || got.Status[0].State != "blocked" || got.Status[1].State != "available" {
		t.Fatal(got, err)
	}
}

func TestHandsoffRoster(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	for _, id := range []string{"", "vm-2", "VM-1"} {
		if _, err := s.PermitStop(ctx, "m1", id, 1, now); !errors.Is(err, ErrHandsOff) {
			t.Fatalf("permit for %q: %v", id, err)
		}
	}
	set, err := s.ScalerSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set.Machines[0].AzureID = "vm-new"
	set.Machines = append(set.Machines, api.ScalerMachine{MachineID: "m3", AzureID: "vm-1"})
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	p = afterRosterChange(t, s, p)
	for _, m := range set.Machines {
		_, err := s.AskHold(ctx, m.MachineID, []scaler.Listener{{ID: 2, Labels: []string{"docs"}}}, now, nil)
		if m.MachineID == "m2" && err != nil || m.MachineID != "m2" && !errors.Is(err, ErrHandsOff) {
			t.Errorf("%s: %v", m.MachineID, err)
		}
	}
	p.Machines[1].ShutdownProtected = false
	if _, err := s.ChangeHandsOff(ctx, p, HandsOffOptions{Apply: true, WithdrawShutdown: true}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PermitStop(ctx, "m2", "vm-2", 1, now); !errors.Is(err, ErrHandsOff) {
		t.Fatal(err)
	}
}

// Removing a verified pair voids its history and advances the inventory
// version. An owner needs a new read even to edit an unrelated pair.
func afterRosterChange(t *testing.T, s *Store, old HandsOff) HandsOff {
	t.Helper()
	if _, err := s.PlanHandsOff(t.Context(), old, false, time.Now()); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal("stale inventory survived roster change", err)
	}
	current, err := s.ReadHandsOff(t.Context())
	if err != nil || current.Version != old.Version+1 || !slices.Equal(current.Machines, old.Machines) {
		t.Fatal("expected only the inventory version to advance", current.Version, err)
	}
	return current.HandsOff
}

func TestHandsoffUnreadable(t *testing.T) {
	s, _, now := controlled(t)
	for _, q := range []string{`UPDATE settings SET value_json='{}' WHERE key=?`, `DELETE FROM settings WHERE key=?`} {
		if _, err := s.DB.Exec(q, handsOffKey); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AskHold(t.Context(), "m2", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil); !errors.Is(err, ErrHandsOffRead) {
			t.Fatal(err)
		}
	}
}

func TestHandsoffLegacy(t *testing.T) {
	s, hold, now := stopFixture(t)
	if r, err := s.ReadHandsOff(t.Context()); err != nil || r.Version != 0 {
		t.Fatalf("unexpected enrollment: %+v %v", r, err)
	}
	if _, err := send(t, s, permit(t, s, hold, now), now); err != nil {
		t.Fatal(err)
	}
}

func TestHandsoffIdleAtWrite(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := permit(t, s, h.ID, now)
	a := api.ScalerAction{Action: "stop", MachineID: "m1", AzureID: "vm-1", At: now, RequestID: r.ID}
	check := ScalerCheck{Hold: h.ID, HandsOffVersion: p.Version, IdleFrom: now.Add(-15 * time.Minute)}
	p.Machines[0].IdleS = 1200
	publishRules(t, s, &p, now)
	if err := s.SendScalerAction(ctx, now, &a, check); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal("old decision", err)
	}
	check.HandsOffVersion = p.Version
	if err := s.SendScalerAction(ctx, now, &a, check); !errors.Is(err, ErrScalerWork) {
		t.Fatal("short wait", err)
	}
	wantState(t, s, r.ID, StopPermit, "", "")
	check.IdleFrom = now.Add(-20 * time.Minute)
	if err := s.SendScalerAction(ctx, now, &a, check); err != nil {
		t.Fatal("wait met", err)
	}
}

func TestHandsoffAlias(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	a := api.ScalerAction{Action: "start", MachineID: "m1", AzureID: "vm-1", At: now, Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{HandsOffVersion: p.Version}); err != nil {
		t.Fatal(err)
	}
	set, err := s.ScalerSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set.Machines[0].MachineID = "replacement"
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	status, err := s.ReadHandsOff(ctx)
	if err != nil || status.Status[0].State != "blocked" || !slices.Contains(status.Status[0].Open, "start") {
		t.Fatal(status, err)
	}
	p.Machines[0].MachineID = "replacement"
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "repair"
	if _, err := s.SetHandsOff(ctx, p, true, now); err == nil {
		t.Fatal("dropped inventory pair during an open start")
	}
}

func TestHandsoffHold(t *testing.T) {
	ctx := t.Context()
	for _, at := range []string{"hold", "permit", "stop", "after send"} {
		t.Run(at, func(t *testing.T) {
			s, p, now := controlled(t)
			exclude := func() Protection {
				p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
				return publishRules(t, s, &p, now).Status[0]
			}
			if at == "hold" {
				exclude()
			}
			h, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil)
			if at == "hold" {
				if !errors.Is(err, ErrHandsOff) {
					t.Fatal("new hold", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if at == "permit" && exclude().State != "protected_pending" {
				t.Fatal("cleared with open hold")
			}
			r, err := s.PermitStop(ctx, "m1", "vm-1", h.ID, now)
			if at == "permit" {
				if !errors.Is(err, ErrHandsOff) {
					t.Fatal("new permit", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				check := ScalerCheck{Hold: h.ID, HandsOffVersion: p.Version, IdleFrom: now.Add(-time.Hour)}
				a := api.ScalerAction{Action: "stop", MachineID: "m1", AzureID: "vm-1", At: now, RequestID: r.ID}
				if at == "stop" && !slices.Contains(exclude().Open, StopPermit) {
					t.Fatal("missing permit")
				}
				err = s.SendScalerAction(ctx, now, &a, check)
				if at == "stop" {
					if !errors.Is(err, ErrHandsOff) || a.ID != 0 {
						t.Fatal("new stop", a, err)
					}
					wantState(t, s, r.ID, StopPermit, "", "")
					if won, err := s.AbortStop(ctx, r.ID, now, StopBySender, "hands_off"); err != nil || !won {
						t.Fatal(won, err)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					got := exclude()
					if got.State != "protected_pending" || !slices.Contains(got.Open, StopPossiblySent) {
						t.Fatal(got)
					}
					if err := s.RefuseStop(ctx, r.ID, now, "test"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := s.ReleaseHold(ctx, h.ID, now, "test"); err != nil {
				t.Fatal(err)
			}
			if v, err := s.ReadHandsOff(ctx); err != nil || v.Status[0].State != "protected_pending" {
				t.Fatal(v, err)
			}
			if err := s.CloseHold(ctx, h.ID, now, ""); err != nil {
				t.Fatal(err)
			}
			if v, err := s.ReadHandsOff(ctx); err != nil || v.Status[0].State != "protected_clear" {
				t.Fatal(v, err)
			}
		})
	}
}

func TestHandsoffOpen(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	a := api.ScalerAction{Action: "start", MachineID: "m1", AzureID: "vm-1", At: now, Takes: []string{"1"}}
	send := func() error { return s.SendScalerAction(ctx, now, &a, ScalerCheck{HandsOffVersion: p.Version}) }
	if err := send(); err != nil {
		t.Fatal(err)
	}
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	got := publishRules(t, s, &p, now).Status[0]
	if got.State != "protected_pending" || !slices.Contains(got.Open, "start") {
		t.Fatal(got)
	}
	if err := send(); !errors.Is(err, ErrHandsOff) {
		t.Fatal("start retry", err)
	}
	r, err := s.PendingStart(ctx, a.RequestID)
	if err != nil || r.State != StartSending || r.SentAt != now.Unix() {
		t.Fatal(r, err)
	}
	r.Power = "deallocated"
	if err := s.RecordStart(ctx, r, StartFailed, "operation_failed", now, now, false); err != nil {
		t.Fatal(err)
	}
	if v, err := s.ReadHandsOff(ctx); err != nil || v.Status[0].State != "protected_clear" {
		t.Fatal(v, err)
	}
}

// An earlier off reading cannot settle a later operation failure.
func TestStartPollNeedsFreshOff(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	a := api.ScalerAction{Action: "start", MachineID: "m1", AzureID: "vm-1", At: now, Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{HandsOffVersion: p.Version}); err != nil {
		t.Fatal(err)
	}
	r := StartRequest{RequestID: a.RequestID, State: StartSending, Power: "deallocated"}
	if err := s.RecordStart(ctx, r, StartUnknown, "", now, time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	r, err := s.PendingStart(ctx, a.RequestID)
	if err != nil || r.previousPower != "deallocated" {
		t.Fatal(r, err)
	}
	r.Power = "" // this poll has no new observation
	later := now.Add(time.Minute)
	if err := s.RecordStart(ctx, r, StartFailed, "operation_failed", later, later, false); err != nil {
		t.Fatal(err)
	}
	r, err = s.PendingStart(ctx, a.RequestID)
	if err != nil || r.State != StartFailed || r.Power != "deallocated" || r.PowerSince != now.Unix() {
		t.Fatal("lost pending failure or earlier observation", r, err)
	}
}

func TestHandsoffRepair(t *testing.T) {
	s, p, set, now := handsoffFixture(t)
	ctx := t.Context()
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	publishRules(t, s, &p, now)
	apply := func(v int64, yes bool) (HandsOffStatus, error) {
		return s.RepairHandsOff(ctx, v, yes, now.Add(time.Hour))
	}
	if _, err := apply(p.Version, true); err == nil {
		t.Fatal("healthy repair")
	}
	corrupt := func() {
		if _, err := s.DB.Exec("DELETE FROM settings WHERE key=?", handsOffKey); err != nil {
			t.Fatal(err)
		}
	}
	corrupt()
	if _, err := apply(p.Version-1, true); !errors.Is(err, ErrHandsOffVersion) {
		t.Fatal(err)
	}
	set.StartEnabled = true
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(p.Version, true); err == nil {
		t.Fatal("start enabled")
	}
	set.StartEnabled = false
	set.Machines = append(set.Machines, api.ScalerMachine{MachineID: "m3", AzureID: "vm-3"})
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	preview, err := apply(p.Version, false)
	if err != nil || len(preview.Status) != 0 {
		t.Fatal(preview, err)
	}
	out, err := apply(p.Version, true)
	if err != nil || out.Version != 2 || out.Controller != "owner" || out.Since["m1"] != now.Unix() || !out.Machines[0].HandsOff || out.Machines[1].HandsOff || !out.Machines[2].HandsOff || out.Machines[2].ShutdownProtected {
		t.Fatal(out, err)
	}
	corrupt()
	if _, err = s.DB.Exec("DELETE FROM settings WHERE key=?", handsOffVersion); err != nil {
		t.Fatal(err)
	}
	if _, err = s.HandsOff(ctx); !errors.Is(err, ErrHandsOffRead) {
		t.Fatal(err)
	}
	out, err = apply(2, true)
	if err != nil || out.Version != 3 || slices.ContainsFunc(out.Machines, func(m Restriction) bool { return !m.HandsOff }) {
		t.Fatal(out, err)
	}
	var n int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM audit_log WHERE action='scaler_handsoff'").Scan(&n); err != nil || n != 3 {
		t.Fatal(n, err)
	}
}

func TestHandsoffRetained(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{ID: 1, Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	set, err := s.ScalerSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	set.Machines[0].MachineID = "replacement"
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	p = afterRosterChange(t, s, p)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "repair"
	out := publishRules(t, s, &p, now)
	if len(out.Status) != 3 || len(out.Status[0].Open) != 1 || out.Status[2].MachineID != "m1" || len(out.Status[2].Open) != 1 || out.Status[2].State != "protected_pending" {
		t.Fatal(out)
	}
	if err := s.ReleaseHold(ctx, h.ID, now, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("UPDATE settings SET value_json='{}' WHERE key=?", handsOffKey); err != nil {
		t.Fatal(err)
	}
	if out, err = s.ReadHandsOff(ctx); !errors.Is(err, ErrHandsOffRead) || !out.Unreadable || !slices.ContainsFunc(out.Status, func(x Protection) bool { return x.MachineID == "m1" && len(x.Open) > 0 && x.State == "blocked" }) {
		t.Fatal(out, err)
	}
	set.StartEnabled, set.StopEnabled = false, false
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RepairHandsOff(ctx, p.Version, true, now); err == nil {
		t.Fatal("repaired over an open hold")
	}
}

func TestHandsoffReleased(t *testing.T) {
	s, p, now := controlled(t)
	ctx := t.Context()
	send := func(id, vm string, released map[int64][]string) (int64, error) {
		a := api.ScalerAction{Action: "start", MachineID: id, AzureID: vm, At: now, Takes: []string{"1"}}
		err := s.SendScalerAction(ctx, now, &a, ScalerCheck{HandsOffVersion: p.Version, ReleasedStarts: released})
		return a.ID, err
	}
	id, err := send("m1", "vm-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec("UPDATE scaler_actions SET start_released=1 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err = send("m2", "vm-2", nil); !errors.Is(err, ErrScalerClaimed) {
		t.Errorf("missing last proof: %v", err)
	}
	if _, err = s.DB.Exec("UPDATE scaler_actions SET ended_at=?, ended='on' WHERE id=?", Unix(now), id); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.ScalerWoken(ctx, now, true)
	if err != nil || !got["1"] {
		t.Error("lost successful return", got, err)
	}
	if _, err = send("m2", "vm-2", map[int64][]string{id: {"1"}}); !errors.Is(err, ErrScalerClaimed) {
		t.Fatalf("duplicate after success: %v", err)
	}
}

// A current version proves that B saw A's exclusion. It is not permission
// to end it. This uses the same owner flow on each side of the migration.
func TestHandsoffFreshWriter(t *testing.T) {
	s, p, _, now := handsoffFixture(t)
	seedVerification(t, s, p)
	p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
	if got := publishRules(t, s, &p, now); got.Status[0].State != "protected_clear" {
		t.Fatal("first writer never got clearance")
	}
	second, err := s.ReadHandsOff(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	second.Machines[0].HandsOff = false
	second.Machines[0].Reason = ""
	second.Machines[1].IdleS = 3600
	if _, err = s.SetHandsOff(t.Context(), second.HandsOff, false, now); err == nil {
		t.Fatal("fresh writer cleared an exclusion without release")
	}
	current, err := s.ReadHandsOff(t.Context())
	if err != nil || current.Version != p.Version || !current.Machines[0].HandsOff || current.Machines[1].IdleS == 3600 {
		t.Fatal("mixed write changed inventory", err)
	}
}
