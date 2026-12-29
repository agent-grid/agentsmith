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

// bindHold is the part of a stop's transaction that ties it to its hold.
func bindHold(t *testing.T, s *Store, check ScalerCheck, machine string, action int64, now time.Time) error {
	t.Helper()
	tx, err := s.DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := check.holdForStop(t.Context(), tx, machine, action, now); err != nil {
		return err
	}
	return tx.Commit()
}

func TestScalerHold(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	roster := []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"Docs", "linux"}}}
	if _, err := s.AskHold(ctx, "m1", nil, now, nil); err == nil {
		t.Error("a hold without runners was asked for")
	}
	h, err := s.AskHold(ctx, "m1", roster, now, nil)
	if err != nil {
		t.Fatal(h, err)
	}
	if _, err := s.AskHold(ctx, "m1", roster, now, nil); !errors.Is(err, ErrHoldOpen) {
		t.Errorf("a second hold of the machine: %v", err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0], h) {
		t.Fatalf("%+v, %v\nwant %+v", got, err, h)
	}
	if err := s.CloseHold(ctx, h.ID, now, ""); err == nil {
		t.Error("closed before it was released")
	}

	// The stop and the tie to its hold are written together, or neither is.
	bind := func(hold int64, machine string, action int64, now time.Time) error {
		return bindHold(t, s, ScalerCheck{Hold: hold}, machine, action, now)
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
	if err := bind(h.ID, "m1", id, now); err != nil {
		t.Fatal(err)
	}
	if err := bind(h.ID, "m1", id, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("the same stop sent again under its hold: %v", err)
	}
	if err := bind(h.ID, "m1", id+1, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("a second stop under the same hold: %v", err)
	}
	if err := s.ReleaseHold(ctx, h.ID, now, "work"); !errors.Is(err, ErrHoldSent) {
		t.Errorf("released while the stop is under way: %v", err)
	}
	if err := s.EndScalerAction(ctx, id, now, scaler.EndFailed, "no_effect", false); !errors.Is(err, ErrStopOpen) {
		t.Errorf("a stop ended without a word of Azure's: %v", err)
	}
	if err := s.EndScalerAction(ctx, id, now, scaler.EndGone, "not_found", true); err != nil {
		t.Fatal(err)
	}
	for _, why := range []string{"failed", "work"} {
		if err := s.ReleaseHold(ctx, h.ID, now.Add(time.Minute), why); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || got[0].Phase != HoldRelease || got[0].Reason != "failed" || !got[0].PhaseAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("%+v, %v", got, err)
	}
	if err := bind(h.ID, "m1", id, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("sent under a released hold: %v", err)
	}
	if err := s.CloseHold(ctx, h.ID, now, "failed, gone"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%+v, %v", got, err)
	}
	// How it ended stays known for the machine, whoever asks for the next one.
	ended, err := s.EndedHolds(ctx, now.Add(time.Minute))
	if e := ended["m1"]; err != nil || len(ended) != 1 || e.ID != h.ID || e.Reason != "failed, gone" || !e.PhaseAt.Equal(now.Add(time.Minute)) || e.ActionID != id {
		t.Errorf("%+v, %v", ended, err)
	}
	if ended, err := s.EndedHolds(ctx, now.Add(time.Minute+time.Second)); err != nil || len(ended) != 0 {
		t.Errorf("let go before that: %+v, %v", ended, err)
	}
	next, err := s.AskHold(ctx, "m1", roster, now, nil)
	if err != nil || next.ID <= h.ID {
		t.Fatalf("the number was used again: %+v, %v", next, err)
	}
	if err := s.ReleaseHold(ctx, next.ID, now, "work"); err != nil {
		t.Fatal(err)
	}
	if err := bind(next.ID, "m1", id, now); !errors.Is(err, ErrNoHold) {
		t.Errorf("sent under one that was let go without a stop: %v", err)
	}
	addStop(t, s, "m2", now)
	if _, err := s.AskHold(ctx, "m2", roster, now, nil); !errors.Is(err, ErrHoldOpen) {
		t.Errorf("asked for while a stop is under way: %v", err)
	}
	if err := s.ReleaseHold(ctx, 99, now, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("an unknown hold: %v", err)
	}
}

// What programs outside see of a hold: from the row of its stop on it is
// stop_sent, for as long as the outcome isn't known, and since when.
func TestScalerHoldPhases(t *testing.T) {
	s, hold, asked := stopFixture(t)
	ctx, at := t.Context(), asked
	want := func(when, phase string, since time.Time) {
		t.Helper()
		if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 1 || got[0].Phase != phase || !got[0].PhaseAt.Equal(since) || !got[0].Since.Equal(asked) {
			t.Fatalf("%s: %+v, %v, want %s since %v", when, got, err, phase, since)
		}
	}
	want("asked for", HoldWanted, asked)

	at = at.Add(time.Minute)
	r := permit(t, s, hold, at)
	want("a permit is no stop", HoldWanted, asked)
	unsent := at.Add(time.Second)
	if _, err := send(t, s, r, unsent); err != nil {
		t.Fatal(err)
	}
	want("sent", HoldSent, unsent)
	if err := s.CancelUnsentStop(ctx, unsent, r.ID, "azure_unreachable", ""); err != nil {
		t.Fatal(err)
	}
	want("proven never sent", HoldWanted, asked)

	sent := at.Add(time.Minute)
	r = permit(t, s, hold, sent)
	a, err := send(t, s, r, sent)
	if err != nil {
		t.Fatal(err)
	}
	at = sent.Add(3 * time.Hour)
	if err := s.ReleaseHold(ctx, hold, at, "old"); !errors.Is(err, ErrHoldSent) {
		t.Errorf("released while nobody knows how the stop ended: %v", err)
	}
	want("not known for hours", HoldSent, sent)
	// Its row alone says that it is over, the request doesn't: still not known.
	if _, err := s.DB.Exec(`UPDATE scaler_actions SET ended_at = ?, ended = 'failed' WHERE id = ?`, Unix(at), a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseHold(ctx, hold, at, "old"); !errors.Is(err, ErrHoldSent) {
		t.Errorf("released with an open request: %v", err)
	}
	want("an open request", HoldSent, sent)
	if _, err := s.DB.Exec(`UPDATE scaler_actions SET ended_at = 0, ended = '' WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RefuseStop(ctx, r.ID, at, "conflict"); err != nil {
		t.Fatal(err)
	}
	want("over, and not released yet", HoldSent, sent)
	over := at.Add(time.Second)
	if err := s.ReleaseHold(ctx, hold, over, "refused"); err != nil {
		t.Fatal(err)
	}
	want("released", HoldRelease, over)
	if err := s.CloseHold(ctx, hold, over, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerHolds(ctx); err != nil || len(got) != 0 {
		t.Errorf("closed: %+v, %v", got, err)
	}
}

// One hold that can't be read is an error, never a shorter list.
func TestScalerHoldUnreadable(t *testing.T) {
	s, _, _ := stopFixture(t)
	if _, err := s.DB.Exec(`UPDATE scaler_holds SET roster = '[{'`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ScalerHolds(t.Context()); err == nil || len(got) != 0 {
		t.Errorf("%+v, %v", got, err)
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

// What allow says is said of the settings and the open holds of all machines at
// that moment, and nothing is written against it.
func TestAskHoldAllowed(t *testing.T) {
	s := openTokens(t)
	ctx, now := t.Context(), time.Unix(1_750_000_000, 0)
	roster := []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"docs"}}}
	full := errors.New("full")
	ask := func(machine string) error {
		_, err := s.AskHold(ctx, machine, roster, now, func(set api.ScalerSettings, open int) error {
			if open >= set.MaxHeld+1 {
				return full
			}
			return nil
		})
		return err
	}
	for i, want := range []error{nil, nil, full} { // max_held is 1 by default
		if err := ask([]string{"m1", "m2", "m3"}[i]); !errors.Is(err, want) {
			t.Errorf("hold %d: %v, want %v", i+1, err, want)
		}
	}
	holds, err := s.ScalerHolds(ctx)
	if err != nil || len(holds) != 2 {
		t.Fatalf("%+v, %v", holds, err)
	}
	if err := s.ReleaseHold(ctx, holds[0].ID, now, "work"); err != nil {
		t.Fatal(err)
	}
	if err := ask("m3"); !errors.Is(err, full) {
		t.Errorf("with one let go, but not closed: %v", err)
	}
	if err := s.CloseHold(ctx, holds[0].ID, now.Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}
	if err := ask("m3"); err != nil {
		t.Errorf("with one closed: %v", err)
	}
}
