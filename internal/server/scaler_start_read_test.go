//go:build !windows

package server

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestStartReadSignIn(t *testing.T) {
	for _, tc := range []struct {
		name, refusal, state, result string
	}{
		{"confirmed", "", store.StartSucceeded, ""},
		{"operation failed", "", store.StartFailed, "operation_failed"},
		{"refused", azureForbidden, store.StartFailed, azureForbidden},
		{"sign-in refused", azureCredential, store.StartFailed, azureCredential},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() {
				if tc.refusal != "" {
					l.az.fail["start"] = &azureError{Code: tc.refusal, Definite: true}
				} else if tc.state == store.StartFailed {
					l.az.operation, l.az.state, l.az.over = "private-ref", azureOperationFailed, l.e.now()
				}
			})
			l.scalerFixture.minute()
			l.e.srv.Wait()
			if tc.state == store.StartSucceeded {
				l.look() // running, but no listener yet
			}
			if tc.refusal == azureCredential {
				l.wantStartAlerts("", time.Time{}, 1)
			}
			id := l.auto()[0].ID
			check := func() {
				t.Helper()
				rows, err := l.e.st.OpenScalerActions(t.Context(), l.e.now())
				i := slices.IndexFunc(rows, func(a api.ScalerAction) bool { return a.ID == id })
				if err != nil || i < 0 || rows[i].StartState != tc.state ||
					rows[i].Error != tc.result || rows[i].EndedAt != nil ||
					(rows[i].ConfirmedAt != nil) != (tc.state == store.StartSucceeded) {
					t.Fatalf("read changed the start result: %+v, %v", rows, err)
				}
				l.wantStartReserved(l.e.srv)
			}

			// Keep power unknown even on a successful read. Only its cause
			// changes, so a power-only comparison would miss both edges.
			l.az.power(0, vmUnknown)
			since := l.e.now()
			for _, read := range []struct {
				code   string
				signIn int
			}{
				{azureCredential, 1}, {azureCredential, 1},
				{azureUnavailable, 0}, {azureCredential, 1},
				{azureForbidden, 0}, {azureCredential, 1},
				{"", 0}, {azureCredential, 1},
			} {
				l.az.set(func() {
					delete(l.az.fail, "read")
					if read.code != "" {
						l.az.fail["read"] = &azureError{Code: read.code}
					}
				})
				l.restart()
				l.wantStartAlerts(vmUnknown, since, read.signIn)
				check()
				l.e.advance(time.Minute)
			}
			l.live(false, false)
			l.wantStartAlerts(vmUnknown, since, 0)
			l.live(true, false)
			l.wantStartAlerts(vmUnknown, since, 1)
			l.live(false, true)
			l.wantStartAlerts(vmUnknown, since, 1)

			l.az.set(func() { delete(l.az.fail, "read") })
			l.az.power(0, vmStopped)
			l.look()
			l.wantStartAlerts(vmStopped, l.e.now(), 0)
			check()
			l.az.power(0, vmDeallocated)
			l.look()
			if a := l.auto()[0]; a.Ended != "failed" || tc.state == store.StartFailed && a.Error != tc.result {
				t.Fatal("unexpected end after deallocation", a)
			}
			l.wantStartAlerts("", time.Time{}, 0)
			l.wantSent("start 1")
		})
	}
}

// If the operation itself can be read again, an earlier VM read error
// must not keep the sign-in alert alive. The power warning still applies, with
// the time of its reading, and says that the VM was not read since.
func TestStartReadPoll(t *testing.T) {
	for _, tc := range []struct {
		name  string
		power azurePowerState // of the VM when last read; unknown is a refused sign-in
		now   func(az *fakePower)
		state string
	}{
		{"still running", vmUnknown, func(az *fakePower) {}, store.StartRunning},
		{"still running, stopped", vmStopped, func(az *fakePower) {}, store.StartRunning},
		{"succeeded", vmUnknown, func(az *fakePower) { az.state = azureOperationSucceeded }, store.StartSucceeded},
		{"no answer", vmUnknown, func(az *fakePower) { az.fail["operation"] = &azureError{Code: azureUnavailable} }, store.StartUnknown},
		{"no answer, stopped", vmStopped, func(az *fakePower) { az.fail["operation"] = &azureError{Code: azureUnavailable} }, store.StartUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() {
				l.az.operation, l.az.state = "private-ref", azureOperationOpen
				l.az.fail["operation"] = &azureError{Code: azureForbidden}
			})
			l.scalerFixture.minute()
			l.e.srv.Wait()
			signIn := 0
			if tc.power == vmUnknown {
				signIn = 1
				l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureCredential} })
			} else {
				l.az.power(0, tc.power)
			}
			since := l.e.now()
			l.look()
			l.wantStartAlerts(tc.power, since, signIn)

			l.az.set(func() { clear(l.az.fail); tc.now(l.az) })
			l.az.power(0, vmRunning) // nobody reads that
			for range 2 {
				l.e.advance(time.Minute)
				if tc.state == store.StartSucceeded { // the next look reads the VM again
					l.look()
					break
				}
				l.restart()
			}
			l.wantStartPolled(tc.power, since, 0, tc.state == store.StartUnknown)
			a := l.auto()[0]
			rows, err := l.e.st.OpenScalerActions(t.Context(), l.e.now())
			if err != nil || len(rows) != 1 || rows[0].StartState != tc.state || rows[0].StartReadError != nil ||
				(a.ConfirmedAt != nil) != (tc.state == store.StartSucceeded) || a.EndedAt != nil {
				t.Errorf("%+v, %v", rows, err)
			}
			l.wantStartReserved(l.e.srv)
		})
	}
}

// The follow-up may have read the row before the sender saved Azure's refusal,
// and get the machine after. The refusal stays, apart from what the VM says.
func TestStartRefusalOutlivesAnOlderRow(t *testing.T) {
	l := waiting(t)
	l.inventory()
	var old []api.ScalerAction
	l.az.set(func() {
		l.az.beforePost = func() (err error) {
			old, err = l.e.st.OpenScalerActions(t.Context(), l.e.now())
			return err
		}
		l.az.fail["start"] = &azureError{Code: azureForbidden, Definite: true}
	})
	l.scalerFixture.minute()
	l.e.srv.Wait()
	if len(old) != 1 || old[0].StartState != store.StartSending || old[0].Error != "" {
		t.Fatalf("not from before the answer: %+v", old)
	}
	row := func() api.ScalerAction {
		t.Helper()
		rows, err := l.e.st.ScalerActions(t.Context(), 1)
		if err != nil || len(rows) != 1 || rows[0].StartState != store.StartFailed || rows[0].Error != azureForbidden {
			t.Fatalf("lost the refusal: %+v, %v", rows, err)
		}
		return rows[0]
	}
	for _, c := range []struct {
		power azurePowerState
		code  string
	}{{vmUnknown, azureCredential}, {vmUnknown, ""}, {vmStopped, ""}} {
		l.az.set(func() {
			delete(l.az.fail, "read")
			if c.code != "" {
				l.az.fail["read"] = &azureError{Code: c.code}
			}
		})
		l.az.power(0, c.power)
		l.e.srv.followAction(t.Context(), old[0])
		if a := row(); a.EndedAt != nil || a.StartPower != string(c.power) || a.StartReadError == nil || *a.StartReadError != c.code {
			t.Errorf("%s %q: %+v", c.power, c.code, a)
		}
		l.wantStartReserved(l.e.srv)
	}
	l.az.power(0, vmDeallocated)
	l.e.srv.followAction(t.Context(), old[0])
	over := row()
	if over.Ended != "failed" {
		t.Fatalf("still open: %+v", over)
	}
	l.az.power(0, vmRunning)
	l.e.advance(time.Minute)
	l.e.srv.followAction(t.Context(), old[0])
	if a := row(); !a.EndedAt.Equal(*over.EndedAt) || a.StartPower != over.StartPower || a.ConfirmedAt != nil {
		t.Errorf("a late look changed it: %+v", a)
	}
	l.wantSent("start 1")
}
