//go:build !windows

package server

import (
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// lostListener is a shared machine started for a job, before the first check
// after its agent is back without a listener.
func lostListener(t *testing.T, repoRunners bool) *liveFixture {
	t.Helper()
	l := newLiveFixtureN(t, 3)
	l.hub(func() { l.repoRunners = repoRunners })
	l.prices(.01, .02, .03)
	l.live(false, false)
	l.minute()
	for i := range 3 {
		l.off(i)
	}
	l.minute()
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.up[0], l.down[0] = true, true
	return l
}

func (l *liveFixture) lose(i int) { l.hub(func() { l.names[i] = "" }) }

// Every minute is a full sync, so it loses the registration with its labels and
// access before the first check. What it served was recorded with the start.
func TestLostRegistrationIsReplaced(t *testing.T) {
	for scope, repoRunners := range map[string]bool{"organization": false, "repository": true} {
		t.Run(scope, func(t *testing.T) {
			l := lostListener(t, repoRunners)
			name := l.names[0]
			l.lose(0)
			l.minute()
			l.wantSent("start 1") // the first check keeps the job
			l.quiet(20 * time.Second)
			l.restart()
			l.sync()
			l.decideNow()
			l.wantSent("start 1") // too soon for the second
			l.quiet(40 * time.Second)
			l.sync()
			l.decideNow()
			l.wantSent("start 1", "start 2")
			if rows := l.auto(); len(rows) != 2 || rows[0].Error != scaler.EndMissing || !slices.Equal(rows[0].Takes, rows[1].Takes) {
				t.Fatalf("replacement %+v", rows)
			}
			l.hub(func() { l.names[0] = name })
			l.down[0] = false
			l.on(0)
			for range 11 { // and the second never calls
				l.minute()
			}
			l.wantSent("start 1", "start 2")
		})
	}
}

// Without proof of what the lost registration served, the job waits for the
// start's own deadline.
func TestLostRegistrationWithoutProof(t *testing.T) {
	for name, change := range map[string]func(*liveFixture){
		"labels changed before it was lost": func(l *liveFixture) {
			l.hub(func() { l.labels[0] = []string{"self-hosted", "linux", "docs"} })
			l.minute()
			l.lose(0)
		},
		"nothing recorded": func(l *liveFixture) {
			l.lose(0)
			l.exec(`UPDATE state SET value_json = json_remove(value_json, '$.listener_routes') WHERE key = 'scaler'`)
		},
		"registered again under another id": func(l *liveFixture) {
			l.hub(func() { l.names = append(l.names, l.names[0]); l.labels = append(l.labels, l.labels[0]) })
			l.runner = append(l.runner, l.runner[0])
			l.lose(0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := lostListener(t, false)
			change(l)
			for range 4 {
				l.minute()
			}
			l.wantSent("start 1")
			for range 8 {
				l.minute()
			}
			l.wantSent("start 1", "start 2")
			if rows := l.auto(); rows[0].Error == scaler.EndMissing {
				t.Errorf("released early: %+v", rows[0])
			}
		})
	}
}

// What was recorded lasts as long as the start it was recorded for.
func TestRouteFactsEnd(t *testing.T) {
	l := lostListener(t, false)
	l.lose(0)
	facts := func() int {
		var last scalerLast
		if _, err := l.e.st.ScalerState(t.Context(), &last); err != nil {
			t.Fatal(err)
		}
		return len(last.Routes)
	}
	l.minute()
	if facts() != 1 {
		t.Fatal("lost while the start is under way")
	}
	for range 3 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	if facts() != 0 {
		t.Error("kept after the start ended")
	}
}
