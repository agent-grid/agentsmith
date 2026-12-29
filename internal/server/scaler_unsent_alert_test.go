//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// alertsOf is the texts about machine 1 with this code, on the settings card
// and in MCP's list.
func (l *liveFixture) alertsOf(code string) (card, attention []string) {
	l.t.Helper()
	for _, a := range l.read().Alerts {
		if a.Code == code && a.MachineID == l.id[0] {
			card = append(card, a.Text)
		}
	}
	att, err := l.e.srv.attention(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	for _, it := range att.Items {
		if m := it.Subject.Machine; it.Evidence.ScalerCode == code && m != nil && m.ID == l.id[0] {
			attention = append(attention, it.Summary)
		}
	}
	return card, attention
}

// A start that never went out leaves the alert about the one before it. The
// next one that did go out replaces it.
func TestUnsentStartKeepsAlert(t *testing.T) {
	l := waiting(t)
	l.hub(func() { l.labels[1] = append(slices.Clone(sizeS), "keep-off") })
	l.inventory()
	want := func(when string, n int) {
		t.Helper()
		if card, att := l.alertsOf("no_effect"); len(card) != n || len(att) != n {
			t.Errorf("%s: card %q, attention %q, want %d", when, card, att, n)
		}
	}
	l.az.set(func() { l.az.fail["start"] = &azureError{Code: azureForbidden, Definite: true} })
	l.minute()
	l.wantSent("start 1")
	want("refused by Azure", 1)

	l.az.set(func() { delete(l.az.fail, "start") })
	l.e.srv.scaler.written = func() { l.e.advance(scalerSendAge + time.Second) }
	for i := 0; i < 90 && len(l.auto()) < 2; i++ { // it is left alone for an hour
		l.renewTestToken()
		l.minute()
	}
	if rows, err := l.e.st.ScalerActions(t.Context(), 1); err != nil || len(rows) != 1 || rows[0].StartState != store.StartUnsent {
		t.Fatalf("no unsent start: %+v, %v", rows, err)
	}
	l.wantSent("start 1")
	want("then one was not sent", 1)

	l.e.srv.scaler.written = nil
	for i := 0; i < 5 && len(l.az.calls()) < 2; i++ {
		l.minute()
	}
	l.wantSent("start 1", "start 1")
	want("then one was sent", 0)
	if n := len(l.auto()); n < 3 {
		t.Errorf("%d rows: the history lost an attempt", n)
	}
}

// Whatever is known of an unresolved start, the whole text reaches MCP.
func TestUnresolvedStartText(t *testing.T) {
	l := waiting(t)
	l.inventory()
	l.az.set(func() {
		l.az.quiet, l.az.operation, l.az.state = true, "private-ref", azureOperationOpen
	})
	l.minute()
	l.wantSent("start 1")
	l.exec(`UPDATE machines SET display_name = ? WHERE id = ?`, strings.Repeat("build-", 20)+"1", l.id[0])
	sent := *l.auto()[0].SentAt
	for _, waited := range []time.Duration{15 * time.Minute, 119 * time.Minute, 47 * time.Hour, 10 * 24 * time.Hour} {
		l.e.advance(sent.Add(waited).Sub(l.e.now()))
		for _, state := range []string{store.StartSending, store.StartUnknown, store.StartRunning, store.StartFailed} {
			for _, power := range []azurePowerState{"", vmDeallocated, vmStarting, vmStopping, vmStopped, vmUnknown} {
				since := int64(0)
				if power != "" {
					since = sent.Unix()
				}
				l.exec(`UPDATE scaler_actions SET start_state = ?, start_power = ?, start_power_since = ? WHERE kind = ?`, state, power, since, api.ScalerAuto)
				card, att := l.alertsOf("start_unresolved")
				if len(card) != 1 || !slices.Equal(card, att) || strings.Contains(card[0], "…") || !strings.Contains(card[0], humanDur(waited)) ||
					power != vmStopped && power != vmUnknown && !strings.Contains(card[0], "("+state+")") {
					t.Errorf("%s, power %q, after %v:\n%q\n%q", state, power, waited, card, att)
				}
			}
		}
		// Azure had it on, and now says that it is on the way up or down.
		for _, power := range []azurePowerState{vmStarting, vmStopping} {
			l.exec(`UPDATE scaler_actions SET stage = ?, confirmed_at = ?, start_state = ?, start_power = ?, start_power_since = ? WHERE kind = ?`,
				store.ScalerConfirmed, sent.Unix(), store.StartRunning, power, sent.Unix(), api.ScalerAuto)
			card, att := l.alertsOf("start_unresolved")
			if len(card) != 1 || !slices.Equal(card, att) || strings.Contains(card[0], "…") || !strings.Contains(card[0], "VM "+string(power)+" for "+humanDur(waited)) {
				t.Errorf("confirmed, power %q, after %v:\n%q\n%q", power, waited, card, att)
			}
		}
		l.exec(`UPDATE scaler_actions SET stage = ?, confirmed_at = 0 WHERE kind = ?`, store.ScalerSent, api.ScalerAuto)
	}
}
