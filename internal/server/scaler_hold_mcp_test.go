//go:build !windows

package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// holdsTool is scaler_holds as a program outside gets it.
func (l *liveFixture) holdsTool() map[string]any {
	l.t.Helper()
	return l.e.mcpCall(l.apiKey(), "scaler_holds", nil)
}

func (l *liveFixture) apiKey() string {
	l.t.Helper()
	_, tok := l.e.apiToken("holds")
	return tok
}

// The tool has every open hold with the labels exactly as they were written
// down, and nothing else of the machine.
func TestScalerHoldsTool(t *testing.T) {
	l := idling(t)
	if got := l.holdsTool(); len(got["holds"].([]any)) != 0 || got["complete"] != true || got["hold_label"] != scaler.StopHoldLabel {
		t.Fatalf("no hold: %v", got)
	}
	labels := []string{"Self Hosted ‮", "192.0.2.1", "/home/runner", strings.Repeat("x", 200)}
	at := l.e.now()
	h, err := l.e.st.AskHold(t.Context(), l.id[1], []scaler.Listener{{Scope: "Acme/Web", ID: 7, Name: "Build 1", Labels: labels}, {Scope: "acme", ID: 7, Name: "b", Labels: []string{"docs"}}}, at, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.e.advance(time.Minute)
	got := l.holdsTool()
	if got["as_of"] != l.e.now().UTC().Format(time.RFC3339) || got["complete"] != true || got["hold_label"] != "stop-hold" {
		t.Errorf("%v", got)
	}
	var want any
	raw, err := json.Marshal([]any{map[string]any{"id": fmt.Sprint(h.ID), "machine_id": l.id[1], "phase": "hold", "since": at.UTC().Format(time.RFC3339), "runners": []any{
		map[string]any{"github_id": 7, "name": "Build 1", "scope": "Acme/Web", "labels": labels},
		map[string]any{"github_id": 7, "name": "b", "scope": "acme", "labels": []string{"docs"}}}}})
	if err != nil || json.Unmarshal(raw, &want) != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got["holds"], want) {
		t.Errorf("holds %v\nwant %v", got["holds"], want)
	}
	for _, f := range []func() error{func() error { return l.e.st.ReleaseHold(t.Context(), h.ID, l.e.now(), "test") }, func() error { return l.e.st.CloseHold(t.Context(), h.ID, l.e.now(), "") }} {
		if err := f(); err != nil {
			t.Fatal(err)
		}
	}
	if got := l.holdsTool(); len(got["holds"].([]any)) != 0 {
		t.Errorf("a closed hold is listed: %v", got)
	}
}

// What can't be given whole is an error: it must never pass for "no holds".
func TestScalerHoldsToolFails(t *testing.T) {
	good := []scaler.Listener{{Scope: "acme", ID: 1, Name: "a", Labels: []string{"docs"}}}
	for name, c := range map[string]struct {
		roster []scaler.Listener
		spoil  string
		text   string
	}{
		"unreadable":         {good, `UPDATE scaler_holds SET roster = 'x' WHERE id = 1`, "internal error"},
		"labels not known":   {good, `UPDATE scaler_holds SET roster = json_remove(roster, '$[0].labels') WHERE id = 1`, "internal error"},
		"larger than 64 KiB": {[]scaler.Listener{{Scope: "acme", ID: 1, Name: "a", Labels: []string{strings.Repeat("x", 64<<10)}}}, `SELECT 1`, "64 KiB"},
	} {
		l := idling(t)
		for i, roster := range [][]scaler.Listener{c.roster, good} {
			if _, err := l.e.st.AskHold(t.Context(), l.id[i], roster, l.e.now(), nil); err != nil {
				t.Fatal(err)
			}
		}
		if name != "larger than 64 KiB" {
			if got := l.holdsTool(); len(got["holds"].([]any)) != 2 {
				t.Fatalf("%s: before: %v", name, got)
			}
		}
		l.exec(c.spoil)
		res := l.e.mcpResult(l.apiKey(), "scaler_holds", nil)
		if raw, _ := json.Marshal(res); res["isError"] != true || res["structuredContent"] != nil || !strings.Contains(string(raw), c.text) {
			t.Errorf("%s: %s", name, raw)
		}
	}
}

// last_decision_at is the time of the last decision that had read all it needs.
// One that was skipped, failed or lacked something leaves it where it was.
func TestScalerLastDecisionAt(t *testing.T) {
	ask := func(s *Server) *mcp.Time {
		t.Helper()
		res, _, err := s.mcpHoldsTool().Call(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.(*mcp.ScalerHolds).LastDecisionAt
	}
	l := idling(t)
	if got := ask(l.restart()); got != nil {
		t.Errorf("no decision since the start: %v", got)
	}
	l.minute()
	if got := ask(l.e.srv); got == nil || !time.Time(*got).Equal(l.e.now().Truncate(time.Second)) {
		t.Fatalf("%v, want %v", got, l.e.now())
	}
	if got, want := l.holdsTool()["last_decision_at"], l.e.now().UTC().Format(time.RFC3339); got != want {
		t.Errorf("the tool says %v, want %s", got, want)
	}

	soon := func(l *liveFixture) {
		l.quiet(time.Minute + time.Second)
		l.exec(`UPDATE jobs SET synced_at = ? WHERE status <> 'completed'`, l.e.now().Unix())
		l.queueRead(l.e.now())
		l.groups(l.e.now())
	}
	for name, c := range map[string]struct {
		start       func(*testing.T) *liveFixture
		spoil, mend func(*liveFixture)
	}{
		"the scaler is off": {idling, func(l *liveFixture) { l.set(func(s *api.ScalerSettings) { s.Mode = api.ScalerOff }) }, func(l *liveFixture) { l.live(true, true) }},
		"the waiting jobs were read too long ago": {idling, func(l *liveFixture) {
			l.queueRead(l.e.now().Add(-store.QueueStaleAfter - time.Minute))
		}, func(*liveFixture) {}},
		"the read of the queue is paused": {idling, func(l *liveFixture) {
			at := l.e.now()
			l.queueState(api.QueueRead{ReadAt: &at, PauseReason: "budget"})
		}, func(*liveFixture) {}},
		"the runners can't be read": {idling, func(l *liveFixture) {
			l.hub(func() { l.gh.down = true })
			l.groups(l.e.now().Add(-scalerListAge - time.Second))
		}, func(l *liveFixture) { l.hub(func() { l.gh.down = false }) }},
		"a job can't be read": {waiting, func(l *liveFixture) { l.hub(func() { l.gh.noJobs = true }) }, func(l *liveFixture) { l.hub(func() { l.gh.noJobs = false }) }},
		"too many jobs were asked for": {waiting, func(l *liveFixture) {
			l.e.srv.scaler.asks = slices.Repeat([]time.Time{l.e.now()}, scalerAsks)
		}, func(l *liveFixture) { l.e.srv.scaler.asks = nil }},
		"what jobs asked for can't be read": {idling, func(l *liveFixture) {
			l.exec(`UPDATE jobs SET labels_json = 'x' WHERE id = ?`, l.job("completed", "", 0))
		}, func(l *liveFixture) { l.exec(`DELETE FROM jobs`) }},
		"what the machines cost can't be read": {idling, func(l *liveFixture) { l.exec(`ALTER TABLE machine_hours RENAME TO away`) },
			func(l *liveFixture) { l.exec(`ALTER TABLE away RENAME TO machine_hours`) }},
		"the owner's rules can't be read": {idling, func(l *liveFixture) {
			l.exec(`INSERT INTO settings (key, value_json, updated_at) VALUES ('scaler_handsoff', '{}', 0)`)
		}, func(l *liveFixture) { l.exec(`DELETE FROM settings WHERE key = 'scaler_handsoff'`) }},
	} {
		l := c.start(t) // the next decision has something due
		was := ask(l.e.srv)
		soon(l)
		c.spoil(l)
		l.decideNow()
		if got := ask(l.e.srv); got == nil || was == nil || !time.Time(*got).Equal(time.Time(*was)) {
			t.Errorf("%s: moved from %v to %v", name, was, got)
		}
		c.mend(l)
		soon(l)
		l.decideNow()
		if got := ask(l.e.srv); got == nil || !time.Time(*got).Equal(l.e.now().Truncate(time.Second)) {
			t.Errorf("%s: %v after it was mended, want %v", name, got, l.e.now())
		}
	}
}
