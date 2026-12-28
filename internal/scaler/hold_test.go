package scaler

import (
	"slices"
	"testing"
	"time"
)

const stop7 = HoldLabel + "7"

func heldRoster() []Listener {
	return []Listener{
		{Scope: "acme", ID: 1, Name: "build-1-a", Labels: []string{"ci", "chromium"}},
		{Scope: "acme", ID: 2, Name: "build-1-b", Labels: []string{"light"}, Defaults: []string{"self-hosted", "Linux", "X64"}},
	}
}

// heldNow is the roster as the owner's script leaves it.
func heldNow(change ...func([]Listener) []Listener) []Listener {
	out := heldRoster()
	for i := range out {
		out[i].Labels = []string{stop7}
	}
	for _, c := range change {
		out = c(out)
	}
	return out
}

func TestHoldSeen(t *testing.T) {
	at := func(i int, f func(*Listener)) func([]Listener) []Listener {
		return func(l []Listener) []Listener { f(&l[i]); return l }
	}
	for name, c := range map[string]struct {
		change func([]Listener) []Listener
		want   string
	}{
		"held":                    {func(l []Listener) []Listener { return l }, ""},
		"in another order":        {func(l []Listener) []Listener { slices.Reverse(l); return l }, ""},
		"scope in other case":     {at(0, func(l *Listener) { l.Scope = "Acme" }), ""},
		"still online":            {at(1, func(l *Listener) { l.Online = true }), HoldWaits},
		"not labelled yet":        {at(0, func(l *Listener) { l.Labels = []string{"ci", "chromium"} }), HoldWaits},
		"one own label is left":   {at(0, func(l *Listener) { l.Labels = []string{stop7, "CI"} }), HoldWaits},
		"no label at all":         {at(0, func(l *Listener) { l.Labels = nil }), HoldWaits},
		"the label of stop 70":    {at(0, func(l *Listener) { l.Labels = []string{stop7 + "0"} }), HoldForeign},
		"an operator's hold":      {at(1, func(l *Listener) { l.Labels = append(l.Labels, "keep-off") }), HoldForeign},
		"busy":                    {at(0, func(l *Listener) { l.Busy = true }), HoldNotIdle},
		"busy before it was held": {at(0, func(l *Listener) { l.Busy, l.Online, l.Labels = true, true, []string{"ci"} }), HoldNotIdle},
		"one is gone":             {func(l []Listener) []Listener { return l[:1] }, HoldRoster},
		"none listed":             {func([]Listener) []Listener { return nil }, HoldRoster},
		"a new one": {func(l []Listener) []Listener {
			return append(l, Listener{Scope: "acme", ID: 3, Name: "build-1-c", Labels: []string{stop7}})
		}, HoldRoster},
		"registered anew":  {at(0, func(l *Listener) { l.ID = 9 }), HoldRoster},
		"the id in a repo": {at(0, func(l *Listener) { l.Scope = "acme/web" }), HoldRoster},
		"renamed":          {at(0, func(l *Listener) { l.Name = "build-2-a" }), HoldRoster},
		"listed twice":     {func(l []Listener) []Listener { return append(l, l[0]) }, HoldRoster},
		"without an id":    {at(0, func(l *Listener) { l.ID = 0 }), HoldRoster},
	} {
		if why, _ := HoldSeen(heldRoster(), stop7, Look{Listeners: heldNow(c.change)}); why != c.want {
			t.Errorf("%s: %q, want %q", name, why, c.want)
		}
	}
	if why, _ := HoldSeen(nil, stop7, Look{}); why != HoldRoster {
		t.Errorf("no runners: %q", why)
	}
	if why, _ := HoldSeen(heldRoster(), "", Look{Listeners: heldNow()}); why != HoldRoster {
		t.Errorf("no label: %q", why)
	}
}

func TestHoldProven(t *testing.T) {
	over := t0.Add(2 * time.Second)
	for name, c := range map[string]struct {
		change func(first, second *Look, r *[2]Report)
		want   string
	}{
		"proven":                         {func(_, _ *Look, _ *[2]Report) {}, ""},
		"no first look":                  {func(f, _ *Look, _ *[2]Report) { *f = Look{} }, HoldRoster},
		"online in the first":            {func(f, _ *Look, _ *[2]Report) { f.Listeners[0].Online = true }, HoldWaits},
		"online again in the second":     {func(_, s *Look, _ *[2]Report) { s.Listeners[0].Online = true }, HoldWaits},
		"work in the second":             {func(_, s *Look, _ *[2]Report) { s.Listeners[1].Busy = true }, HoldNotIdle},
		"second begun before the report": {func(_, s *Look, r *[2]Report) { s.Began = r[1].At }, HoldUnproven},
		"agent from before the hold":     {func(_, _ *Look, r *[2]Report) { r[0].At = over }, HoldUnproven},
		"one report only":                {func(_, _ *Look, r *[2]Report) { r[0] = r[1] }, HoldUnproven},
		"reports too close":              {func(_, _ *Look, r *[2]Report) { r[0].At = r[0].At.Add(time.Second) }, HoldUnproven},
		"agent can't see everything":     {func(_, _ *Look, r *[2]Report) { r[1].Complete = false }, HoldUnproven},
		"agent saw a job":                {func(_, _ *Look, r *[2]Report) { r[0].Working = true }, HoldNotIdle},
	} {
		at := over.Add(time.Second)
		r := [2]Report{{At: at, Complete: true}, {At: at.Add(holdReports), Complete: true}}
		first, second := Look{t0, heldNow()}, Look{r[1].At.Add(time.Second), heldNow()}
		c.change(&first, &second, &r)
		if why, _ := HoldProven(heldRoster(), stop7, first, over, r, second); why != c.want {
			t.Errorf("%s: %q, want %q", name, why, c.want)
		}
	}
}

func TestHoldReleased(t *testing.T) {
	for name, c := range map[string]struct {
		change func([]Listener)
		want   string
	}{
		"back":                      {func([]Listener) {}, ""},
		"back in another case":      {func(l []Listener) { l[0].Labels = []string{"Chromium", "CI"} }, ""},
		"an operator's hold stays":  {func(l []Listener) { l[0].Labels = append(l[0].Labels, "keep-off") }, ""},
		"still held":                {func(l []Listener) { l[1].Labels = []string{stop7} }, HoldLabels},
		"ours and the hold as well": {func(l []Listener) { l[1].Labels = append(l[1].Labels, stop7) }, HoldLabels},
		"one label is missing":      {func(l []Listener) { l[0].Labels = l[0].Labels[:1] }, HoldLabels},
		"another runner":            {func(l []Listener) { l[0].ID = 9 }, HoldRoster},
	} {
		now := heldRoster()
		c.change(now)
		if why, _ := HoldReleased(heldRoster(), stop7, Look{Listeners: now}); why != c.want {
			t.Errorf("%s: %q, want %q", name, why, c.want)
		}
	}
}
