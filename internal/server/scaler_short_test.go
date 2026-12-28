//go:build !windows

package server

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// halfBack is build-1 with two runners, started for two jobs. One runner is
// back and has the first job.
func halfBack(t *testing.T, change func(*api.ScalerSettings)) (l *liveFixture, first, second int64) {
	t.Helper()
	l = newLiveFixture(t)
	l.live(false, false)
	l.hub(func() { l.second = &store.RunnerState{OS: "Linux"} })
	l.beat()
	l.off(0)
	l.off(1)
	l.minute()
	l.minute()
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); change(s) })
	first, second = l.job("queued", "", time.Hour), l.job("queued", "", time.Hour)
	l.minute()
	l.wantSent("start 1")
	l.on(0)
	l.hub(func() { l.agent[0], l.runner[0].Busy = true, true })
	l.exec(`UPDATE jobs SET status = 'in_progress', runner_name = ?, machine_id = ?, started_at = ? WHERE id = ?`, l.names[0], l.id[0], l.e.now().Unix(), first)
	return l, first, second
}

// The second job gets another machine at the deadline, and only that one, also
// after a restart.
func TestStartWithOneOfTwoRunners(t *testing.T) {
	l, first, second := halfBack(t, func(*api.ScalerSettings) {})
	id := func(n int64) string { return strconv.FormatInt(n, 10) }
	if got := slices.Sorted(slices.Values(l.auto()[0].Takes)); !slices.Equal(got, []string{id(first), id(second)}) {
		t.Fatalf("takes %q", got)
	}
	for range 8 {
		l.minute()
	}
	l.wantSent("start 1")
	for range 4 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
	rows := l.auto()
	if a := rows[0]; a.Ended != scaler.EndOn || a.Error != scaler.ErrShort || !slices.Equal(a.Takes, []string{id(first)}) || len(a.Demand) != 2 {
		t.Errorf("first start %+v", a)
	}
	if b := rows[1]; !slices.Equal(b.Takes, []string{id(second)}) {
		t.Errorf("second start %+v", b)
	}
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool { return strings.Contains(a.Text, "no free runner for every job") }) {
		t.Errorf("alerts %+v", l.read().Alerts)
	}
	l.on(1)
	l.restart()
	for range 3 {
		l.minute()
	}
	l.wantSent("start 1", "start 2")
}

// With the mode off nothing decides which job is covered: the start is closed as
// done, not as failed, and its jobs are released.
func TestStartWithOneOfTwoRunnersModeOff(t *testing.T) {
	for name, labels := range map[string][]string{"ordinary": nil, "shared": {"size-s"}} {
		t.Run(name, func(t *testing.T) {
			shared := func(s *api.ScalerSettings) { s.Machines[0].LinuxWakeLabels = labels }
			l, _, _ := halfBack(t, shared)
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); shared(s); s.Mode = api.ScalerOff })
			for range 12 {
				l.minute()
			}
			l.wantSent("start 1")
			if a := l.auto()[0]; a.Ended != scaler.EndDone || a.Error != "" {
				t.Errorf("start %+v", a)
			}
		})
	}
}
