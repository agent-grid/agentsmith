package store

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// stopFixture is a store in which m1 may be stopped under hold.
func stopFixture(t *testing.T) (s *Store, hold int64, now time.Time) {
	t.Helper()
	s, now = openTokens(t), time.Unix(1_750_000_000, 0)
	set := api.DefaultScalerSettings()
	set.Mode, set.StopEnabled, set.StartEnabled = api.ScalerDryRun, true, true
	set.Machines = []api.ScalerMachine{{MachineID: "m1", AzureID: "vm-1"}}
	if err := s.PutSetting(t.Context(), SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	h, err := s.AskHold(t.Context(), "m1", []scaler.Listener{{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"docs"}}}, now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, h.ID, now
}

func permit(t *testing.T, s *Store, hold int64, now time.Time) StopRequest {
	t.Helper()
	r, err := s.PermitStop(t.Context(), "m1", "vm-1", hold, now)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func send(t *testing.T, s *Store, r StopRequest, now time.Time) (api.ScalerAction, error) {
	t.Helper()
	a := api.ScalerAction{At: now, MachineID: "m1", AzureID: "vm-1", Action: "stop", RequestID: r.ID}
	return a, s.SendScalerAction(t.Context(), now, &a, ScalerCheck{Hold: r.HoldID})
}

func wantState(t *testing.T, s *Store, id, state, reason, by string) StopRequest {
	t.Helper()
	r, err := s.StopRequest(t.Context(), id)
	if err != nil || r.State != state || r.Reason != reason || r.EndedBy != by || r.EndedAt.IsZero() == (by != "") {
		t.Fatalf("%+v, %v, want %s, reason %q, by %q", r, err, state, reason, by)
	}
	return r
}

// A start needs the hold of its machine closed, whatever the machine looks like.
func TestStartNeedsClosedHold(t *testing.T) {
	s, hold, now := stopFixture(t)
	var a api.ScalerAction
	start := func() error {
		a = api.ScalerAction{At: now, MachineID: "m1", AzureID: "vm-1", Action: "start", Takes: []string{"1"}}
		return s.SendScalerAction(t.Context(), now, &a, ScalerCheck{})
	}
	if err := start(); !errors.Is(err, ErrHoldOpen) {
		t.Fatalf("while it is wanted: %v", err)
	}
	phase := func(p string) {
		if _, err := s.DB.Exec(`UPDATE scaler_holds SET phase = ? WHERE id = ?`, p, hold); err != nil {
			t.Fatal(err)
		}
	}
	phase(HoldSent)
	if err := start(); !errors.Is(err, ErrHoldOpen) {
		t.Fatalf("while a stop is sent: %v", err)
	}
	phase(HoldWanted)
	if err := s.ReleaseHold(t.Context(), hold, now, ""); err != nil {
		t.Fatal(err)
	}
	if err := start(); !errors.Is(err, ErrHoldOpen) {
		t.Fatalf("after its end: %v", err)
	}
	if err := s.CloseHold(t.Context(), hold, now, ""); err != nil {
		t.Fatal(err)
	}
	if err := start(); err != nil {
		t.Fatalf("once it is closed: %v", err)
	}
	for _, p := range []string{HoldWanted, HoldSent, HoldRelease} { // none can come while a start is under way
		phase(p)
		if again := a; !errors.Is(s.SendScalerAction(t.Context(), now, &again, ScalerCheck{}), ErrHoldOpen) {
			t.Errorf("the start was tried again beside a hold in %s", p)
		}
	}
	phase(HoldClosed)
	if again := a; errors.Is(s.SendScalerAction(t.Context(), now, &again, ScalerCheck{}), ErrHoldOpen) {
		t.Error("a closed hold keeps the start from being tried again")
	}
}

// The abort and the send take the same permit: one of them gets it.
func TestStopAbortAgainstSend(t *testing.T) {
	ctx := t.Context()
	t.Run("abort first", func(t *testing.T) {
		s, hold, now := stopFixture(t)
		r := permit(t, s, hold, now)
		if won, err := s.AbortStop(ctx, r.ID, now, StopByAbort, "job"); err != nil || !won {
			t.Fatal(won, err)
		}
		if _, err := send(t, s, r, now); !errors.Is(err, ErrNoPermit) {
			t.Fatalf("sent after the abort: %v", err)
		}
		if rows, err := s.ScalerActions(ctx, 1); err != nil || len(rows) != 0 {
			t.Fatalf("%+v, %v", rows, err)
		}
		if won, err := s.AbortStop(ctx, r.ID, now, StopByAbort, "again"); err != nil || !won {
			t.Fatal("aborted twice", won, err)
		}
		wantState(t, s, r.ID, StopNeverSent, "job", StopByAbort) // the row stays, and says why
		if err := s.ReleaseHold(ctx, hold, now, "job"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("send first", func(t *testing.T) {
		s, hold, now := stopFixture(t)
		r := permit(t, s, hold, now)
		a, err := send(t, s, r, now)
		if err != nil {
			t.Fatal(err)
		}
		if won, err := s.AbortStop(ctx, r.ID, now, StopByAbort, "job"); err != nil || won {
			t.Fatal("aborted what may have been sent", won, err)
		}
		if got := wantState(t, s, r.ID, StopPossiblySent, "", ""); !got.Open() || got.ActionID != a.ID || !got.SentAt.Equal(now) {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("at once", func(t *testing.T) {
		s, hold, now := stopFixture(t)
		for i := range 20 {
			r := permit(t, s, hold, now)
			won := make(chan bool)
			go func() {
				ok, err := s.AbortStop(ctx, r.ID, now, StopByAbort, "job")
				won <- ok || err != nil
			}()
			_, err := send(t, s, r, now)
			if aborted := <-won; aborted == (err == nil) {
				t.Fatalf("round %d: aborted %v, send %v", i, aborted, err)
			}
			if err == nil {
				return // the machine has its one open stop now
			}
		}
	})
}

// A stop that may have been sent blocks its machine and keeps its hold, however
// old it is and across restarts, until Azure's word ends it.
func TestStopStaysOpen(t *testing.T) {
	ctx := t.Context()
	s, hold, now := stopFixture(t)
	r := permit(t, s, hold, now)
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(r.ID) {
		t.Fatalf("id %q is no GUID", r.ID)
	}
	a, err := send(t, s, r, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetStopOperation(ctx, r.ID, "/op?1"); err != nil {
		t.Fatal(err)
	}
	later := now.Add(ScalerRetention + 24*time.Hour)
	if err := s.AbortStopPermits(ctx, later); err != nil { // a restart
		t.Fatal(err)
	}
	if _, err := s.Janitor(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err := s.EndScalerAction(ctx, a.ID, later, scaler.EndFailed, "no_effect", false); !errors.Is(err, ErrStopOpen) {
		t.Errorf("ended by its age: %v", err)
	}
	if err := s.CancelUnsentStop(ctx, later, r.ID, "slow", ""); err == nil {
		t.Error("canceled, although Azure accepted it")
	}
	if err := s.ReleaseHold(ctx, hold, later, "old"); !errors.Is(err, ErrHoldSent) {
		t.Errorf("hold released: %v", err)
	}
	if _, err := s.PermitStop(ctx, "m1", "vm-1", hold, later); !errors.Is(err, ErrStopOpen) {
		t.Errorf("a second stop: %v", err)
	}
	if again, err := send(t, s, r, later); err == nil {
		t.Errorf("sent again: %+v", again)
	}
	a.RequestID = r.ID
	if err := s.SendScalerAction(ctx, now, &a, ScalerCheck{Hold: hold}); !errors.Is(err, ErrNoPermit) {
		t.Errorf("the same row sent again: %v", err)
	}
	start := api.ScalerAction{At: later, MachineID: "m1", AzureID: "vm-1", Action: "start", Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, later, &start, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) {
		t.Errorf("started: %v", err)
	}
	if stored, err := s.StopRequest(ctx, r.ID); err != nil || strings.Contains(fmt.Sprintf("%v %+v %#v %s", stored, stored, stored, stored), "/op?1") {
		t.Errorf("Azure's reference is printed, or %v", err)
	}
	// The same VM, listed under another machine id since.
	set := api.DefaultScalerSettings()
	set.Mode, set.StopEnabled, set.StartEnabled = api.ScalerDryRun, true, true
	set.Machines = []api.ScalerMachine{{MachineID: "m2", AzureID: "VM-1"}}
	if err := s.PutSetting(ctx, SettingScaler, set); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PermitStop(ctx, "m2", "VM-1", hold, later); !errors.Is(err, ErrStopOpen) {
		t.Errorf("a second stop under another machine id: %v", err)
	}
	// No Azure id is no VM in common.
	if _, err := s.DB.Exec(`UPDATE scaler_stops SET azure_id = '' WHERE id = ?`, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PermitStop(ctx, "m2", "", hold, later); err != nil {
		t.Errorf("blocked by an empty Azure id: %v", err)
	}
	if _, err := s.DB.Exec(`UPDATE scaler_stops SET azure_id = 'vm-1' WHERE id = ?`, r.ID); err != nil {
		t.Fatal(err)
	}
	start = api.ScalerAction{At: later, MachineID: "m2", AzureID: "VM-1", Action: "start", Takes: []string{"1"}}
	if err := s.SendScalerAction(ctx, later, &start, ScalerCheck{}); !errors.Is(err, ErrScalerSwitchedOff) {
		t.Errorf("started under another machine id: %v", err)
	}
	got := wantState(t, s, r.ID, StopPossiblySent, "", "")
	if by, err := s.StopOfAction(ctx, a.ID); err != nil || by != got || got.Operation != "/op?1" {
		t.Fatalf("%+v, %v, want %+v", by, err, got)
	}
}

func TestStopOutcomes(t *testing.T) {
	ctx := t.Context()
	for name, c := range map[string]struct {
		end                      func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error
		state, reason, by, ended string
	}{
		"off": {func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error {
			_, _, err := s.ConfirmScalerAction(ctx, a, now)
			return err
		}, StopOff, "", StopByAzure, "off"},
		"gone": {func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error {
			return s.EndScalerAction(ctx, a.ID, now, scaler.EndGone, "not_found", true)
		}, StopOff, "gone", StopByAzure, "gone"},
		"refused": {func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error {
			return s.RefuseStop(ctx, r.ID, now, "conflict")
		}, StopRefused, "conflict", StopByAzure, "failed"},
		"accepted and failed": {func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error {
			return errors.Join(s.SetStopOperationEnd(ctx, r.ID, now), s.RefuseStop(ctx, r.ID, now, StopOperationFailed))
		}, StopRefused, StopOperationFailed, StopByAzure, "failed"},
		"not sent after all": {func(s *Store, r StopRequest, a api.ScalerAction, now time.Time) error {
			return s.CancelUnsentStop(ctx, now, r.ID, "github_unreadable", "slow")
		}, StopNeverSent, "github_unreadable", StopBySender, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, hold, now := stopFixture(t)
			r := permit(t, s, hold, now)
			a, err := send(t, s, r, now)
			if err != nil {
				t.Fatal(err)
			}
			end := now.Add(time.Minute)
			if err := c.end(s, r, a, end); err != nil {
				t.Fatal(err)
			}
			got := wantState(t, s, r.ID, c.state, c.reason, c.by)
			if !got.EndedAt.Equal(end) || got.OperationEndedAt.IsZero() == (c.reason == StopOperationFailed) {
				t.Errorf("%+v", got)
			}
			rows, err := s.ScalerActions(ctx, 2)
			if err != nil || len(rows) != 1 || rows[0].EndedAt == nil || rows[0].Ended != c.ended {
				t.Fatalf("%+v, %v", rows, err)
			}
			if err := s.RefuseStop(ctx, r.ID, end, "late"); err == nil {
				t.Error("a final state changed")
			}
			if c.state == StopNeverSent { // its hold can be used again
				if _, err := send(t, s, permit(t, s, hold, end), end); err != nil {
					t.Error(err)
				}
			} else if err := s.ReleaseHold(ctx, hold, end, "over"); err != nil {
				t.Error(err)
			}
		})
	}
}

// A crash before the send: the permit is taken back and never used.
func TestStopPermitAfterRestart(t *testing.T) {
	s, hold, now := stopFixture(t)
	old := permit(t, s, hold, now)
	if err := s.AbortStopPermits(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	wantState(t, s, old.ID, StopNeverSent, "restart", StopByAbort)
	first, second := permit(t, s, hold, now), permit(t, s, hold, now)
	wantState(t, s, first.ID, StopNeverSent, "replaced", StopBySender)
	for _, r := range []StopRequest{old, first} {
		if _, err := send(t, s, r, now); !errors.Is(err, ErrNoPermit) {
			t.Errorf("sent with an old permit: %v", err)
		}
	}
	if _, err := send(t, s, second, now); err != nil {
		t.Fatal(err)
	}
}

func TestStopRequestsKept(t *testing.T) {
	ctx := t.Context()
	s, hold, now := stopFixture(t)
	r := permit(t, s, hold, now)
	if _, err := s.AbortStop(ctx, r.ID, now, StopByAbort, "job"); err != nil {
		t.Fatal(err)
	}
	kept := func(at time.Time, want bool) {
		t.Helper()
		if _, err := s.Janitor(ctx, at); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StopRequest(ctx, r.ID); (err == nil) != want {
			t.Fatalf("after %s: %v, want kept %v", at.Sub(now), err, want)
		}
	}
	kept(now.Add(ScalerRetention+time.Hour), true) // its hold is open
	if err := errors.Join(s.ReleaseHold(ctx, hold, now, "job"), s.CloseHold(ctx, hold, now, "")); err != nil {
		t.Fatal(err)
	}
	kept(now.Add(NeverSentRetention), true)
	kept(now.Add(NeverSentRetention+time.Second), false)
}
