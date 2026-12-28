//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Check the actual three consumers, including the absence of the warning
// when the reading recovers. Other alerts can coexist with this one.
func (l *liveFixture) wantStartAlerts(power azurePowerState, since time.Time, wantSignIn int) {
	l.t.Helper()
	l.startAlerts(power, since, wantSignIn, false, false)
}

// wantStartPolled: only the operation was asked for since power was read;
// failed: and Azure did not answer.
func (l *liveFixture) wantStartPolled(power azurePowerState, since time.Time, wantSignIn int, failed bool) {
	l.t.Helper()
	l.startAlerts(power, since, wantSignIn, true, failed)
}

func (l *liveFixture) startAlerts(power azurePowerState, since time.Time, wantSignIn int, polled, failed bool) {
	l.t.Helper()
	overview := decode[api.Overview](l.t, l.e.mustStatus(200, "GET", "/api/ui/overview", nil))
	att, err := l.e.srv.attention(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	var items []api.ScalerAlert
	for _, it := range att.Items {
		if it.Kind != mcp.KindScaler {
			continue
		}
		a := api.ScalerAlert{Code: it.Evidence.ScalerCode, Since: (*time.Time)(it.Since), Text: it.Summary, Severity: it.Severity}
		if m := it.Subject.Machine; m != nil {
			a.MachineID, a.Machine = m.ID, m.Name
		}
		items = append(items, a)
	}
	for where, alerts := range map[string][]api.ScalerAlert{"settings": l.read().Alerts, "overview": overview.ScalerAlerts, "attention": items} {
		found, signIn := 0, 0
		for _, a := range alerts {
			if a.Code == "azure_sign_in" {
				signIn++
				if a.Severity != mcp.SeverityCritical || !strings.Contains(a.Text, "certificate") || strings.Contains(a.Text, "private-ref") {
					l.t.Errorf("%s: wrong sign-in alert: %+v", where, a)
				}
			}
			if a.Code != "start_unresolved" || a.MachineID != l.id[0] {
				continue
			}
			found++
			next := "activity log in Azure"
			switch power {
			case vmStopped:
				next = "deallocate and settle"
			case vmUnknown:
				next = "Restore read access"
				if polled && !failed {
					next = "Check it in Azure"
				}
			}
			if (power == vmStopped || power == vmUnknown) && a.Text != startPowerText(string(power), humanDur(l.e.now().Sub(since)), polled, failed) {
				l.t.Errorf("%s: polled %v, failed %v, got %q", where, polled, failed, a.Text)
			}
			if power == "" || a.Machine != buildN(0) || a.Severity != mcp.SeverityWarning || a.Since == nil ||
				a.Since.Unix() != since.Unix() || !strings.Contains(a.Text, string(power)) ||
				!strings.Contains(a.Text, humanDur(l.e.now().Sub(since))) || !strings.Contains(a.Text, next) ||
				!strings.Contains(a.Text, "cost") || strings.Contains(a.Text, "private-ref") || strings.Contains(a.Text, "…") {
				l.t.Errorf("%s: want %q since %v with next action, got %+v", where, power, since, a)
			}
		}
		if power != "" && found != 1 {
			l.t.Errorf("%s: got %d unresolved warnings, want one for %s", where, found, power)
		}
		if signIn != wantSignIn {
			l.t.Errorf("%s: got %d critical sign-in alerts, want %d", where, signIn, wantSignIn)
		}
	}
}

// Off mode has no current decision on its card. Check the input that
// would be used on resumption, without ever dispatching another action.
func (l *liveFixture) wantStartReserved(srv *Server) {
	l.t.Helper()
	// After the clock jump an old runner list would count both machines
	// as unknown. With both runners freshly offline only the open start
	// should consume a slot.
	fresh := map[string][]runnerNow{l.scope(): {
		{id: 101, name: l.names[0], labels: l.labels[0]},
		{id: 102, name: l.names[1], labels: l.labels[1]},
	}}
	in, _, _, err := srv.inputNow(l.t.Context(), fresh, l.e.now())
	if err != nil {
		l.t.Fatal(err)
	}
	in.Stale = true // count existing reservations without planning new starts
	d := scaler.Decide(in)
	if len(in.Open) != 1 || !in.Open[0].PendingRequest || in.Open[0].Machine != l.id[0] ||
		!slices.Contains(in.Spend.NotRecorded, l.id[0]) || d.On != 1 || len(d.Ended) != 0 {
		l.t.Fatalf("lost open start or reservation: open=%v spend=%+v on=%d ended=%v", in.Open, in.Spend, d.On, d.Ended)
	}
	l.wantSent("start 1")
}

func TestHandsoffPollWarning(t *testing.T) {
	for _, power := range []azurePowerState{vmStopped, vmUnknown} {
		t.Run(string(power), func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() {
				l.az.operation, l.az.state = "private-ref", azureOperationOpen
				l.az.fail["operation"] = &azureError{Code: azureForbidden}
			})
			l.scalerFixture.minute()
			l.e.srv.Wait()
			if power == vmUnknown {
				l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureUnavailable} })
			} else {
				l.az.power(0, power)
			}
			since := l.e.now()
			l.look()
			l.wantStartAlerts(power, since, 0)
			for _, poll := range []struct {
				code, state string
				signIn      int
			}{
				{azureUnavailable, store.StartUnknown, 0},
				{azureCredential, store.StartUnknown, 1},
				{"", store.StartRunning, 0},
				{azureForbidden, store.StartUnknown, 0},
			} {
				l.e.advance(6 * time.Minute)
				l.az.set(func() {
					delete(l.az.fail, "operation")
					if poll.code != "" {
						l.az.fail["operation"] = &azureError{Code: poll.code}
					}
				})
				srv := l.restart()
				if poll.code == azureForbidden { // then the VM is read
					l.wantStartAlerts(power, since, poll.signIn)
				} else {
					l.wantStartPolled(power, since, poll.signIn, poll.code != "")
				}
				l.wantStartReserved(srv)
				status, err := l.e.st.ReadHandsOff(t.Context())
				if err != nil || len(status.Starts) != 1 || status.Starts[0].State != poll.state ||
					status.Starts[0].Power != string(power) || status.Starts[0].PowerSince != since.Unix() {
					t.Fatalf("want %s and %s since %v on poll %q: %+v, %v", poll.state, power, since, poll.code, status.Starts, err)
				}
			}
			// A successful operation confirms the request, but isn't a VM read.
			l.az.set(func() {
				delete(l.az.fail, "operation")
				delete(l.az.fail, "read")
				l.az.state, l.az.over = azureOperationSucceeded, l.e.now()
			})
			l.look()
			if l.auto()[0].ConfirmedAt == nil {
				t.Fatal("operation success did not confirm the start")
			}
			l.wantStartPolled(power, since, 0, false)
			l.wantStartReserved(l.e.srv)
			l.az.power(0, vmRunning)
			l.look()
			l.wantStartAlerts("", time.Time{}, 0)
			l.wantSent("start 1")
		})
	}
}

func TestHandsoffPollOff(t *testing.T) {
	l := waiting(t)
	l.inventory()
	l.az.set(func() {
		l.az.quiet, l.az.operation, l.az.state = true, "private-ref", azureOperationOpen
		l.az.fail["operation"] = &azureError{Code: azureForbidden}
	})
	l.minute()
	for _, code := range []string{azureUnavailable, ""} {
		l.az.set(func() {
			delete(l.az.fail, "operation")
			if code != "" {
				l.az.fail["operation"] = &azureError{Code: code}
			}
		})
		l.e.advance(time.Minute)
		l.look()
		status, err := l.e.st.ReadHandsOff(t.Context())
		if err != nil || len(status.Starts) != 1 || status.Starts[0].Power != string(vmDeallocated) {
			t.Fatalf("lost unresolved off reading: %+v, %v", status.Starts, err)
		}
	}
	l.az.set(func() {
		l.az.state, l.az.over = azureOperationFailed, l.e.now()
		l.az.fail["read"] = &azureError{Code: azureUnavailable}
	})
	l.look()
	l.wantStartAlerts(vmUnknown, l.e.now(), 0)
	l.wantStartReserved(l.e.srv)
	l.az.set(func() { delete(l.az.fail, "read") })
	l.look()
	if l.auto()[0].Ended != "failed" {
		t.Fatal("fresh off reading did not settle the failed start")
	}
	l.wantStartAlerts("", time.Time{}, 0)
	l.wantSent("start 1")
}

func TestHandsoffTransitionWarning(t *testing.T) {
	for _, tc := range []struct {
		name            string
		power, recovery azurePowerState
	}{
		{"starting", vmStarting, vmDeallocated},
		{"stopping", vmStopping, vmDeallocated},
		{"running", vmStopping, vmRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			power := tc.power
			l := waiting(t)
			l.inventory()
			l.minute()
			a := l.auto()[0]
			if a.ConfirmedAt == nil {
				t.Fatal("expected confirmed start")
			}
			l.e.advance(time.Minute)
			l.az.power(0, power)
			since := l.e.now()
			l.look()
			l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`)
			l.e.advance(a.ConfirmedAt.Add(15*time.Minute - time.Second).Sub(l.e.now()))
			l.look()
			l.wantStartAlerts("", time.Time{}, 0)
			l.e.advance(time.Second)
			l.wantStartAlerts(power, since, 0)
			l.e.advance(time.Minute)
			srv := l.restart()
			l.wantStartReserved(srv)
			l.wantStartAlerts(power, since, 0)

			other := vmStarting
			if power == vmStarting {
				other = vmStopping
			}
			l.az.power(0, other)
			l.look()
			l.wantStartAlerts(other, l.e.now(), 0)
			l.az.power(0, tc.recovery)
			l.look()
			if tc.recovery == vmRunning {
				if l.auto()[0].EndedAt != nil {
					t.Fatal("running must leave the listener check to the next pass")
				}
				l.wantStartAlerts("", time.Time{}, 0)
				l.look()
			}
			if l.auto()[0].EndedAt == nil {
				t.Fatal("start still open after recovery", tc.recovery)
			}
			l.restart()
			l.wantStartAlerts("", time.Time{}, 0)
			l.wantSent("start 1")
		})
	}
}

func TestStartPowerTextFits(t *testing.T) {
	seen := map[string]bool{}
	for _, power := range []azurePowerState{vmStopped, vmUnknown} {
		for _, c := range []struct{ polled, failed bool }{{}, {true, false}, {true, true}} {
			text := startPowerText(string(power), humanDur(119*time.Minute), c.polled, c.failed)
			if seen[text] = true; len(text) > mcp.MaxText {
				t.Errorf("%d bytes: %q", len(text), text)
			}
			want := []string{}
			if c.failed {
				want = append(want, "Restore read access")
			}
			if c.polled && power == vmStopped { // it may be running by now
				want = append(want, "last read", "If still so, deallocate")
			}
			if c.polled && !c.failed {
				want = append(want, map[azurePowerState]string{vmStopped: "Not read since", vmUnknown: "not read again since"}[power])
			}
			if !c.polled && power == vmStopped {
				want = append(want, "Check for work, then deallocate")
			}
			for _, w := range want {
				if !strings.Contains(text, w) {
					t.Errorf("no %q in %q", w, text)
				}
			}
		}
	}
	if len(seen) != 5 { // unknown and unreadable reads the same either way
		t.Errorf("%d texts", len(seen))
	}
}
