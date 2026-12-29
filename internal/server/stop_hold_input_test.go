//go:build !windows

package server

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

var stopHeld = []string{"Stop-Hold"} // GitHub compares labels without case

// ask writes down that machine i is held, with the labels its runners have.
func (l *liveFixture) ask(i int) (hold int64) {
	l.t.Helper()
	h, err := l.e.st.AskHold(l.t.Context(), l.id[i], l.roster(i), l.e.now())
	if err != nil {
		l.t.Fatal(err)
	}
	return h.ID
}

// relabel is GitHub listing machine i's runners with these labels from now on.
func (l *liveFixture) relabel(i int, labels []string) {
	l.t.Helper()
	l.hub(func() { l.labels[i] = labels })
	l.sync()
}

// input is what a decision made now starts from.
func (l *liveFixture) input() (scaler.Input, waitPicture) {
	l.t.Helper()
	in, p, _, err := l.e.srv.inputNow(l.t.Context(), nil, time.Time{})
	if err != nil {
		l.t.Fatal(err)
	}
	return in, p
}

// differ is each field of got that is not as in want.
func differ(got, want scaler.Machine) (out []string) {
	a, b := reflect.ValueOf(got), reflect.ValueOf(want)
	for i := range a.NumField() {
		if x, y := a.Field(i).Interface(), b.Field(i).Interface(); !reflect.DeepEqual(x, y) {
			out = append(out, fmt.Sprintf("%s is %v, want %v", a.Type().Field(i).Name, x, y))
		}
	}
	return out
}

// While a machine is held its runners show only stop-hold. All that the scaler
// decides then goes by the labels from before: what waits for the machine, what
// it must stay on for, what reserves or holds it, and what may wake it. Once the
// hold is let go, the labels that GitHub shows count.
func TestHeldMachineCountsWithItsOwnLabels(t *testing.T) {
	for name, c := range map[string]struct {
		more string // one more label
		set  func(*api.ScalerSettings)
		repo bool
	}{
		"plain":               {},
		"reserved":            {more: "acme-release"},
		"held by the owner":   {more: "keep-off"},
		"shared":              {set: func(s *api.ScalerSettings) { s.Machines[0].LinuxWakeLabels = []string{"size-s"} }},
		"repository runners":  {repo: true},
		"stop-hold holds too": {set: func(s *api.ScalerSettings) { s.HoldLabels = []string{"stop-hold", "keep-off"} }},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveFixture(t)
			l.repoRunners, l.second = c.repo, nil
			own := slices.Clone(sizeS)
			if c.more != "" {
				own = append(own, c.more)
			}
			l.hub(func() { l.labels[0] = own })
			l.set(func(s *api.ScalerSettings) {
				l.setUp(s)
				s.StopEnabled, s.StartEnabled = true, true
				s.MinOn = []api.ScalerMinOn{{Labels: sizeS, On: 1}}
				if c.set != nil {
					c.set(s)
				}
			})
			for range 3 {
				l.minute()
			}
			l.job("queued", "", 30*time.Second)
			l.sync()
			before, _ := l.input()
			if len(before.Machines[0].Covers) == 0 || before.Machines[0].Leaving {
				t.Fatalf("before the hold: %+v", before.Machines[0])
			}

			hold := l.ask(0)
			l.relabel(0, stopHeld)
			held, p := l.input()
			before.Machines[0].Leaving = true
			for i := range before.Machines {
				if got := differ(held.Machines[i], before.Machines[i]); len(got) > 0 {
					t.Errorf("machine %d with its labels off: %s", i, got)
				}
			}
			if got := p.machines[0].runners[0].labels; !slices.Equal(got, own) {
				t.Errorf("the last look goes by %q", got)
			}
			// Whatever else somebody puts on counts besides.
			l.relabel(0, append(slices.Clone(stopHeld), "docs", "keep-off"))
			in, p := l.input()
			if got := p.machines[0].runners[0].labels; !in.Machines[0].Leaving || in.Machines[0].Hold == "" || !slices.Contains(got, "docs") || !slices.Contains(got, own[0]) {
				t.Errorf("with two labels more: hold %q, labels %q", in.Machines[0].Hold, got)
			}
			l.relabel(0, stopHeld)

			if err := l.e.st.ReleaseHold(t.Context(), hold, l.e.now(), "test"); err != nil {
				t.Fatal(err)
			}
			if in, _ := l.input(); in.Machines[0].Leaving || len(in.Machines[0].Covers) != 0 || len(in.Machines[0].Slots[0].Serves) != 0 {
				t.Errorf("let go with its labels still off: %+v", in.Machines[0])
			}
			l.relabel(0, own)
			if in, _ := l.input(); !reflect.DeepEqual(in.Machines[0].Covers, before.Machines[0].Covers) || in.Machines[0].Leaving {
				t.Errorf("its labels are back: %+v", in.Machines[0])
			}
		})
	}
}

// A runner that shows only stop-hold is there for no job, whoever put the label
// on: also one that was just registered so, and one without an agent. Not even
// a job without labels counts on it.
func TestOnlyStopHoldIsNoCapacity(t *testing.T) {
	l := newLiveFixture(t)
	l.hub(func() { l.labels[0], l.labels[1] = stopHeld, append(slices.Clone(stopHeld), "size-s") })
	id := l.job("queued", "", time.Minute)
	l.exec(`UPDATE jobs SET labels_json = '[]' WHERE id = ?`, id)
	l.minute()
	in, _ := l.input()
	if len(in.Demand) != 1 {
		t.Fatalf("demand %+v", in.Demand)
	}
	if got := in.Machines[0].Slots[0].Serves; len(got) != 0 {
		t.Errorf("a runner with only stop-hold serves %v", got)
	}
	if got := in.Machines[1].Slots[0].Serves; !got[in.Demand[0].Requires] {
		t.Errorf("one with another label serves only %v", got)
	}
}
