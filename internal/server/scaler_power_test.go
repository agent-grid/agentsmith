//go:build !windows

package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// lost: machine 1's agent is silent and GitHub's list lacks its runner, so
// nobody can say whether it is on.
func (l *liveFixture) lost() {
	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = false, "", true })
}

// missed is how often a missed stop of machine 1 is recorded.
func (l *liveFixture) missed() (n int) {
	for _, r := range l.rows() {
		if strings.HasPrefix(r, "stop 1 power_unknown") {
			n++
		}
	}
	return n
}

func (l *liveFixture) wantMissed(when string, rows, alerts int) {
	l.t.Helper()
	card, att := l.alertsOf(scaler.PowerUnknown)
	if n := l.missed(); n != rows || len(card) != alerts || len(att) != alerts {
		l.t.Errorf("%s: %d rows, card %q, attention %q, want %d and %d", when, n, card, att, rows, alerts)
	}
}

func (l *liveFixture) minutes(n int) {
	l.t.Helper()
	for range n {
		l.minute()
	}
}

// The stop is recorded once and an alarm names the machine, also when it is
// marked as stopped on purpose. Time alone never stops it.
func TestMissedStop(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.minute()
	l.lost()
	l.exec(`UPDATE machines SET stopped_at = ?, stopped_by = 'user' WHERE id = ?`, l.e.now().Unix(), l.id[0])
	l.minutes(9)
	l.wantMissed("before the time is over", 0, 0)
	l.minutes(4)
	l.wantMissed("after it", 1, 1)
	card, att := l.alertsOf(scaler.PowerUnknown)
	for _, text := range append(card, att...) {
		for _, part := range []string{"build-1 ", "may still be running and costing money", "Not stopped", "power unknown for 12 minutes (runner not listed)."} {
			if !strings.Contains(text, part) {
				t.Errorf("%q lacks %q", text, part)
			}
		}
	}
	if l.e.srv = l.restart(); l.e.srv != nil {
		l.holdsAtOnce()
	}
	l.minutes(2)
	l.wantMissed("after a restart", 1, 1)

	// Another reason is no other stop.
	l.job("in_progress", "build-1-a", time.Minute)
	l.minutes(2)
	l.wantMissed("another detail", 1, 1)
	l.exec(`UPDATE jobs SET status = 'completed'`)

	l.e.advance(24 * time.Hour)
	l.renewTestToken()
	l.minutes(2)
	l.wantMissed("a day later", 1, 1)
	l.wantSent()

	l.hub(func() { l.up[0], l.names[0], l.gh.gone[101] = true, "build-1-a", false })
	l.minutes(2)
	l.wantMissed("it reports again", 1, 0)
}

// A runner that GitHub shows online for a moment hides nothing.
func TestMissedStopComesAndGoes(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.minute()
	l.lost()
	for range 4 {
		l.minutes(2)
		l.hub(func() { l.names[0], l.gh.gone[101] = "build-1-a", false })
		l.minute()
		l.lost()
	}
	l.minutes(2)
	if card, _ := l.alertsOf(scaler.PowerUnknown); len(card) != 1 {
		t.Errorf("silent all the time: %q", card)
	}
	l.hub(func() { l.names[0], l.gh.gone[101] = "build-1-a", false })
	l.minute()
	if card, _ := l.alertsOf("cant_read"); len(card) != 1 {
		t.Errorf("a list shows its runner online: %q", card)
	}
}

// A machine that was seen off stays off while GitHub only has nothing to say.
func TestSeenOffIsNoMissedStop(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	l.off(0)
	l.minutes(3)
	if got := l.state(0); got != "off" {
		t.Fatalf("state %s", got)
	}
	l.lost()
	l.minutes(15)
	if got := l.state(0); got != "power_unknown" {
		t.Errorf("state %s", got)
	}
	l.wantMissed("it was off", 0, 0)

	// Somebody turned it on, and only GitHub saw it.
	l.hub(func() { l.names[0], l.runner[0].Online, l.gh.gone[101] = "build-1-a", true, false })
	l.minutes(2)
	l.lost()
	l.minutes(9)
	l.wantMissed("seen on since, too early", 0, 0)
	l.minutes(4)
	l.wantMissed("seen on since", 1, 1)
}

// One that was dropped right before it was sent is recorded at the next
// decision, not after ten minutes.
func TestDroppedStopIsRecorded(t *testing.T) {
	l := idling(t)
	tried := false
	l.az.set(func() {
		l.az.during = func(string) {
			if !tried {
				tried = true
				l.lost()
				l.e.advance(31 * time.Second)
			}
		}
	})
	for range 5 {
		if l.minute(); tried {
			break
		}
	}
	l.minute()
	l.wantSent()
	l.wantMissed("dropped", 1, 0)
	l.minutes(5)
	l.wantMissed("later", 1, 0)
}

// Draining: a person knows about it.
func TestMissedStopOfADrainedMachine(t *testing.T) {
	l := newLiveFixture(t)
	l.agent[1], l.runner[1].Busy = true, true
	if _, err := l.e.st.SetDrain(t.Context(), l.id[0], api.UntilUndrain, store.DrainActor{Actor: "admin"}, l.e.now(), false); err != nil {
		t.Fatal(err)
	}
	l.minute()
	l.lost()
	l.minutes(13)
	l.wantMissed("draining", 0, 0)
	if !slices.Contains(l.rows(), "stop 1 draining") {
		t.Errorf("rows %q", l.rows())
	}
}
