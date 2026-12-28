//go:build !windows

package server

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

func roomFixture(t *testing.T) *liveFixture {
	t.Helper()
	l := newLiveFixture(t)
	l.live(false, false)
	l.off(1)
	l.hub(func() { l.labels[0] = []string{"self-hosted", "linux", "docs"} })
	for range 9 {
		l.minute()
	}
	l.exec("DELETE FROM scaler_actions")
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
	l.job("queued", "", time.Hour)
	l.stopJobs(map[string]any{"id": 1, "status": "queued", "labels": []string{"self-hosted", "linux", "size-s"}})
	l.az.set(func() { l.az.quiet = true })
	return l
}

func TestScalerRoomForWait(t *testing.T) {
	l := roomFixture(t)
	l.minute()
	l.wantSent("deallocate 1")
	if !slices.Contains(l.alerts(), "making_room 1") {
		t.Fatalf("missing explanation: %+v", l.read().Alerts)
	}
	l.minute()
	l.wantSent("deallocate 1")
	l.off(0)
	l.look()
	l.minute()
	l.wantSent("deallocate 1", "start 2")
}

func TestScalerRoomReserve(t *testing.T) {
	l := roomFixture(t)
	l.live(true, true)
	l.prices(1, 1)
	in, _, _, err := l.e.srv.inputNow(t.Context(), nil, l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	// Enough for either machine, but not both. Include the conservative
	// charge from midnight for any unrecorded machines in the fixture.
	hours := in.Now.Sub(in.Now.UTC().Truncate(24 * time.Hour)).Hours()
	l.limit(in.Spend.USD + float64(len(in.Spend.NotRecorded))*hours + 1.5)
	l.minute()
	l.wantSent("deallocate 1")
	status := l.read()
	if !slices.ContainsFunc(status.Alerts, func(a api.ScalerAlert) bool {
		return a.Code == "making_room" && strings.Contains(a.Text, "one more hour")
	}) || slices.Contains(l.alerts(), "limit_reached") {
		t.Fatalf("wrong explanation: %+v", status.Alerts)
	}
}

func TestScalerRoomRecheck(t *testing.T) {
	for name, change := range map[string]func(*liveFixture){
		"new compatible request at GitHub": func(l *liveFixture) {
			l.stopJobs(map[string]any{"id": 2, "status": "queued", "labels": []string{"docs"}})
		},
		"job assigned elsewhere on run list": func(l *liveFixture) {
			l.stopJobs(map[string]any{"id": 1, "status": "queued", "runner_id": 102, "labels": []string{"self-hosted", "linux", "size-s"}})
		},
		"missing hold": func(l *liveFixture) { l.e.srv.scaler.holdOf = l.e.srv.openHold },
		"job picked up": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.hub(func() { l.gh.job[1] = "in_progress" }) } })
		},
		"limit raised": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.live(true, true) } })
		},
		"now fits": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.hub(func() { l.gh.labels[101] = sizeS }) } })
		},
		"no group evidence": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.exec("DELETE FROM github_runner_groups") } })
		},
		"old group despite a fresh runner list": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.groups(l.e.now().Add(-2 * time.Minute)) } })
		},
		"grant lost before commit": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec("DELETE FROM github_runner_groups")
				}
			}
		},
		"trigger taken before commit": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec("UPDATE jobs SET status='in_progress',runner_id=102 WHERE id=1")
				}
			}
		},
		"compatible job just before write": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					id := l.job("queued", "", time.Second)
					l.exec(`UPDATE jobs SET labels_json='["docs"]' WHERE id=?`, id)
				}
			}
		},
		"assignment just before write": func(l *liveFixture) {
			// No change to the queued jobs. Only recheckStop sees this.
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					id := l.job("in_progress", "", time.Second)
					l.exec("UPDATE jobs SET runner_id=101 WHERE id=?", id)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := roomFixture(t)
			change(l)
			l.minute()
			l.wantSent()
			if len(l.auto()) != 0 {
				t.Fatal(l.auto())
			}
			if _, ok := l.e.srv.scaler.refused[refusedKey{l.id[0], true}]; !ok {
				t.Fatal("never tried the final check")
			}
		})
	}
}

// Exercise the write boundary independently of the planner. The machine
// is ordinary, so the old shared-only guard would commit this stop.
func TestScalerRoomTransaction(t *testing.T) {
	l := roomFixture(t)
	ctx := t.Context()
	hold, err := l.held(ctx, l.id[0])
	if err != nil {
		t.Fatal(err)
	}
	now := l.e.now()
	a := api.ScalerAction{MachineID: l.id[0], AzureID: testVM(0), At: now, Action: "stop", Detail: scaler.MaxOn,
		Requires: newNeed("acme/web", []string{"self-hosted", "linux", "size-s"}).String(), Demand: []string{"1"}}
	policy, err := l.e.st.ScalerSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check := store.ScalerCheck{Hold: hold, Policy: &policy, Listeners: []store.StopListener{{ID: 101, Name: l.names[0], Root: strings.Repeat("a", 12), Repos: []string{"acme/web"}, Labels: l.labels[0]}}}
	id := l.job("queued", "", time.Second)
	l.exec(`UPDATE jobs SET labels_json='["docs"]' WHERE id=?`, id)
	if err := l.e.st.SendScalerAction(ctx, now, &a, check); !errors.Is(err, store.ErrScalerWork) || a.ID != 0 {
		t.Fatalf("late compatible work must veto the stop, got row %d, error %v", a.ID, err)
	}
}
