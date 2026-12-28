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
// must not keep the sign-in alert alive. The power warning still applies.
func TestStartReadPoll(t *testing.T) {
	l := waiting(t)
	l.inventory()
	l.az.set(func() {
		l.az.operation, l.az.state = "private-ref", azureOperationOpen
		l.az.fail["operation"] = &azureError{Code: azureForbidden}
	})
	l.scalerFixture.minute()
	l.e.srv.Wait()
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureCredential} })
	since := l.e.now()
	l.look()
	l.wantStartAlerts(vmUnknown, since, 1)
	l.e.advance(time.Minute)
	l.az.set(func() { delete(l.az.fail, "operation") })
	l.look()
	l.wantStartAlerts(vmUnknown, since, 0)
	l.wantStartReserved(l.e.srv)
}
