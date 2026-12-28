package store

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

func TestScalerHold(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	roster := []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a"}}
	if _, err := s.AskHold(ctx, "m1", nil, now); err == nil {
		t.Error("a hold without runners was asked for")
	}
	h, err := s.AskHold(ctx, "m1", roster, now)
	if err != nil {
		t.Fatal(h, err)
	}
	if _, err := s.AskHold(ctx, "m1", roster, now); !errors.Is(err, ErrHoldOpen) {
		t.Errorf("a second hold of the machine: %v", err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], h) {
		t.Fatalf("%+v, %v\nwant %+v", got, err, h)
	}
	if err := s.CloseHold(ctx, h.ID, now); err == nil {
		t.Error("closed before it was released")
	}

	// The stop and the tie to its hold are written together, or neither is.
	bind := func(hold int64, machine string, action int64, now time.Time) error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := holdForStop(ctx, tx, hold, machine, action, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	id := addStop(t, s, "m1", now)
	for name, err := range map[string]error{
		"no hold":         bind(0, "m1", id, now),
		"another machine": bind(h.ID, "m2", id, now),
		"too old":         bind(h.ID, "m1", id, now.Add(HoldSendFor+time.Second)),
		"not asked yet":   bind(h.ID, "m1", id, now.Add(-time.Second)),
	} {
		if !errors.Is(err, ErrNoHold) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for range 2 { // the first try and another one
		if err := bind(h.ID, "m1", id, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := bind(h.ID, "m1", id+1, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("a second stop under the same hold: %v", err)
	}
	if err := s.ReleaseHold(ctx, h.ID, now, "work"); !errors.Is(err, ErrHoldSent) {
		t.Errorf("released while the stop is under way: %v", err)
	}
	if err := s.EndScalerAction(ctx, id, now, scaler.EndFailed, "no_effect", false); err != nil {
		t.Fatal(err)
	}
	for _, why := range []string{"failed", "work"} {
		if err := s.ReleaseHold(ctx, h.ID, now.Add(time.Minute), why); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || got[0].Phase != HoldRelease || got[0].Reason != "failed" || !got[0].ReleaseAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("%+v, %v", got, err)
	}
	if err := bind(h.ID, "m1", id, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("sent under a released hold: %v", err)
	}
	if err := s.CloseHold(ctx, h.ID, now); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%+v, %v", got, err)
	}
	if next, err := s.AskHold(ctx, "m1", roster, now); err != nil || next.ID <= h.ID {
		t.Fatalf("the number was used again: %+v, %v", next, err)
	}
	addStop(t, s, "m2", now)
	if _, err := s.AskHold(ctx, "m2", roster, now); !errors.Is(err, ErrHoldOpen) {
		t.Errorf("asked for while a stop is under way: %v", err)
	}
	if err := s.ReleaseHold(ctx, 99, now, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("an unknown hold: %v", err)
	}
}

// A stop that was written down and not sent gives its hold back.
func TestScalerHoldOfUnsentStop(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	h, err := s.AskHold(ctx, "m1", []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	a := api.ScalerAction{ID: addStop(t, s, "m1", now), MachineID: "m1", Action: "stop", Tries: 1, TriedAt: &now}
	if _, err := s.DB.ExecContext(ctx, `UPDATE scaler_holds SET action_id = ? WHERE id = ?`, a.ID, h.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelUnsentStop(ctx, now, a, api.ScalerAction{}, "slow"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || got[0].ActionID != 0 || got[0].Phase != HoldWanted {
		t.Fatalf("%+v, %v", got, err)
	}
}

func addStop(t *testing.T, s *Store, machine string, now time.Time) int64 {
	t.Helper()
	tx, err := s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	id, err := addScalerRow(t.Context(), tx, api.ScalerAction{At: now, MachineID: machine, Action: "stop", Kind: api.ScalerAuto, Stage: ScalerSent, SentAt: &now, TriedAt: &now, Tries: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return id
}
