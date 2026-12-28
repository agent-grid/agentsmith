//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// A refusal and even a terminal operation do not describe the VM. Keep
// its guest silent so that a heartbeat cannot disguise an accounting error.
func TestHandsoffFailedPower(t *testing.T) {
	for _, source := range []string{"operation", "refusal"} {
		for _, power := range []azurePowerState{vmRunning, vmDeallocated, vmStarting, vmStopped, vmStopping, vmUnknown, "unreadable"} {
			t.Run(source+"/"+string(power), func(t *testing.T) {
				l := waiting(t)
				p := l.inventory()
				l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
				l.az.set(func() {
					l.az.operation, l.az.state = "private-ref", azureOperationFailed
					if source == "refusal" {
						l.az.fail["start"] = &azureError{Code: "conflict", Definite: true}
					}
				})
				l.scalerFixture.minute()
				l.e.srv.Wait()
				if power == "unreadable" {
					l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureUnavailable} })
				} else {
					l.az.power(0, power)
				}
				l.look()
				a := l.auto()[0]
				p.Machines[0].HandsOff, p.Machines[0].Reason = true, "inspection"
				status := l.publish(&p).Status[0]
				k, err := l.e.st.ScalerPowers(t.Context(), l.e.now())
				if err != nil {
					t.Fatal(err)
				}
				if power == vmDeallocated {
					if a.Ended != "failed" || k[l.id[0]].OffAt.IsZero() || status.State != "protected_clear" {
						t.Fatal(a, status, k)
					}
				} else {
					if a.EndedAt != nil || !k[l.id[0]].OffAt.IsZero() || status.State != "protected_pending" {
						t.Fatal(a, status, k)
					}
					if power == vmRunning && (a.ConfirmedAt == nil || !slices.Equal(l.powers(), []string{"on 1"})) {
						t.Fatal(a, l.powers())
					}
					l.restart()
					l.minute()
					if got := l.read(); got.On != 1 || got.USDToday <= 0 && !slices.Contains(got.NotRecorded, l.id[0]) {
						t.Fatalf("missing charge: on=%d spend=%v missing=%v", got.On, got.USDToday, got.NotRecorded)
					}
					l.az.set(func() { delete(l.az.fail, "read") })
					l.az.power(0, vmDeallocated)
					l.look()
					if l.auto()[0].Ended != "failed" {
						t.Fatal(l.auto())
					}
				}
				l.wantSent("start 1")
			})
		}
	}
}

func TestHandsoffPowerWarning(t *testing.T) {
	for _, source := range []string{"failed", "confirmed", "lost reply"} {
		t.Run(source, func(t *testing.T) {
			l := waiting(t)
			p := l.inventory()
			if source == "failed" {
				l.az.set(func() { l.az.operation = "private-ref"; l.az.state = azureOperationFailed; l.az.over = l.e.now() })
			} else if source == "lost reply" {
				l.az.set(func() { l.az.fail["start"] = &azureError{Code: azureUnavailable} })
			}
			l.scalerFixture.minute()
			l.e.srv.Wait()
			if source == "confirmed" {
				l.look()
			}
			p.Machines[0].HandsOff, p.Machines[0].Reason = true, "private_reason"
			l.publish(&p)
			l.live(false, false)
			check := func(state, action string, since time.Time) {
				t.Helper()
				att, err := l.e.srv.attention(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(att.Items, func(it mcp.AttentionItem) bool {
					return it.Evidence.ScalerCode == "start_unresolved" && it.Subject.Machine != nil && it.Subject.Machine.ID == l.id[0] && it.Subject.Machine.Name == buildN(0) &&
						it.Since != nil && time.Time(*it.Since).Unix() == since.Unix() && strings.Contains(it.Summary, state) && strings.Contains(it.Summary, action) &&
						strings.Contains(it.Summary, "cost") && !strings.Contains(it.Summary, "private") && !strings.Contains(it.Summary, "…")
				}) {
					for _, it := range att.Items {
						if it.Evidence.ScalerCode == "start_unresolved" {
							t.Log(it.Summary, it.Subject.Machine, it.Since)
						}
					}
					t.Fatalf("expected %s since %v with recovery steps", state, since)
				}
				if v, err := l.e.st.ReadHandsOff(t.Context()); err != nil || v.Status[0].State != "protected_pending" {
					t.Fatal(v, err)
				}
			}
			l.az.power(0, vmStopped)
			stopped := l.e.now()
			l.look()
			l.e.advance(16 * time.Minute)
			l.restart()
			check("stopped", "deallocate and settle", stopped)
			l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureUnavailable} })
			unknown := l.e.now()
			l.look()
			l.e.advance(time.Minute)
			l.restart()
			check("unknown", "check Azure before settling", unknown)
			l.az.set(func() { delete(l.az.fail, "read") })
			l.az.power(0, vmDeallocated)
			l.look()
			if open := l.auto()[0].EndedAt == nil; open != (source == "lost reply") {
				t.Fatal(l.auto())
			}
			l.wantSent("start 1")
		})
	}
}

func TestHandsoffMissingOperation(t *testing.T) {
	for _, code := range []string{azureNotFound, azureInvalid, azureForbidden, azureUnavailable} {
		t.Run(code, func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() {
				l.az.operation = "private-ref"
				l.az.quiet = true
				l.az.fail["operation"] = &azureError{Code: code}
			})
			l.minute()
			if l.auto()[0].EndedAt != nil {
				t.Fatal("missing operation did not prove failure")
			}
			l.az.power(0, vmRunning)
			l.restart()
			if (l.auto()[0].ConfirmedAt != nil) != (code != azureUnavailable) {
				t.Fatal(l.auto())
			}
			l.wantSent("start 1")
		})
	}
}

func TestHandsoffRetryUnsent(t *testing.T) {
	for _, cause := range []string{"expired", "callback", "credential"} {
		t.Run(cause, func(t *testing.T) {
			l := waiting(t)
			l.inventory()
			l.az.set(func() { l.az.quiet = true })
			l.minute()
			from := l.e.now()
			// The first job can move, but its machine must remain reserved.
			l.e.advance(11 * time.Minute)
			l.look()
			if cause == "expired" {
				l.e.srv.scaler.written = func() { l.e.advance(scalerSendAge + time.Second) }
			} else {
				l.az.set(func() {
					l.az.beforePost = func() error {
						if cause == "credential" {
							return &azureError{Code: azureCredential}
						}
						l.e.advance(scalerSendAge + time.Second)
						return nil
					}
				})
			}
			l.minute()
			l.wantSent("start 1")
			now := l.e.now()
			times, err := l.e.st.MachineTimings(t.Context(), l.id[1], from, now, now)
			if err != nil {
				t.Fatal(err)
			}
			if cause == "credential" {
				if len(times) != 1 || times[0].Outcome != "failed" || times[0].SentAt != nil || times[0].AttemptAt == nil {
					t.Errorf("sign-in lost: %+v", times)
				}
			} else if len(times) != 0 {
				t.Errorf("counted safety expiry: %+v", times)
			}
			k, err := l.e.st.ScalerPowers(t.Context(), now)
			if err != nil || !k[l.id[1]].OffAt.IsZero() || !k[l.id[1]].StartedAt.IsZero() {
				t.Errorf("unsent changed power: %v %v", k, err)
			}
			l.e.srv.scaler.written = nil
			l.az.set(func() { l.az.beforePost = nil })
			for range 4 {
				l.minute()
			}
			l.wantSent("start 1", "start 2")
			for range 12 {
				l.minute()
			}
			l.wantSent("start 1", "start 2")
		})
	}
}
