package analytics

// Drain intervals in the capacity maths (SPEC.md §6, "Draining"). A sample
// stands for the span from the previous sample to itself (capped at 30 s;
// 10 s for the first). The part of that span inside one of its machine's
// drain intervals is dropped, by time, before weighting. Samples carry their
// own time, so late ones clip the same way. Job minutes and the host charts
// (CPU, memory, disk) are kept whole.

import (
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// span is a half-open time range [from, to).
type span struct{ from, to time.Time }

// Drains holds each machine's drain intervals, merged into disjoint,
// ordered spans. The zero value has no drains.
type Drains map[string][]span

// NewDrains merges intervals per machine. An open interval (To nil) runs to
// end.
func NewDrains(intervals []store.DrainInterval, end time.Time) Drains {
	out := make(Drains)
	for _, iv := range intervals {
		to := end
		if iv.To != nil {
			to = *iv.To
		}
		if !to.After(iv.From) {
			continue
		}
		out[iv.MachineID] = append(out[iv.MachineID], span{iv.From, to})
	}
	for id, spans := range out {
		slices.SortFunc(spans, func(a, b span) int { return a.from.Compare(b.from) })
		merged := spans[:1]
		for _, s := range spans[1:] {
			last := &merged[len(merged)-1]
			if !s.from.After(last.to) {
				if s.to.After(last.to) {
					last.to = s.to
				}
				continue
			}
			merged = append(merged, s)
		}
		out[id] = merged
	}
	return out
}

// Inside returns the seconds of [from, to) that fall inside the machine's
// drain intervals.
func (d Drains) Inside(machine string, from, to time.Time) float64 {
	var secs float64
	for _, s := range d[machine] {
		lo, hi := maxTime(s.from, from), minTime(s.to, to)
		if hi.After(lo) {
			secs += hi.Sub(lo).Seconds()
		}
	}
	return secs
}

// eligible is the part of a sample's span (t − seconds, t] that is outside
// the machine's drains.
func (d Drains) eligible(machine string, t time.Time, seconds float64) float64 {
	if seconds <= 0 || len(d[machine]) == 0 {
		return seconds
	}
	from := t.Add(-time.Duration(seconds * float64(time.Second)))
	return max(0, seconds-d.Inside(machine, from, t))
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// MachineUtilization is a machine's utilization over its samples (oldest
// first) with its drain intervals left out: busy runner-seconds ÷ online
// runner-seconds as a percentage. Each counted sample is worth the gap to the
// previous counted one, capped at 30 s (10 s for the first), minus the part
// of that span inside a drain. Samples with unknown counts are skipped. Nil
// when no runner-second is eligible. intervals are that machine's; open ones
// run to end.
func MachineUtilization(samples []store.UtilSample, intervals []store.DrainInterval, end time.Time) *float64 {
	return MachineUtilizationIn(samples, intervals, time.Time{}, end)
}

// MachineUtilizationIn is MachineUtilization over the window [from, end):
// the first counted sample's span is clipped to from before drains are
// subtracted.
func MachineUtilizationIn(samples []store.UtilSample, intervals []store.DrainInterval, from, end time.Time) *float64 {
	spans := make([]store.DrainInterval, len(intervals))
	for i, iv := range intervals {
		iv.MachineID = ""
		spans[i] = iv
	}
	drains := NewDrains(spans, end)
	var busy, online float64
	var prev time.Time
	for _, sm := range samples {
		if sm.Online == nil || sm.Busy == nil {
			continue
		}
		t := time.Unix(sm.T, 0).UTC()
		dt := drains.eligible("", t, windowSpan(prev, t, from))
		prev = t
		busy += float64(*sm.Busy) * dt
		online += float64(*sm.Online) * dt
	}
	return Percent(busy, online)
}
