package store

// The raw Overview and the hourly archive use the same weights (§6).
import (
	"slices"
	"time"
)

// SampleSeconds gives a reading the gap to its predecessor, capped at 30 s.
// A machine's first reading gets 10 s.
func SampleSeconds(previous, current time.Time) float64 {
	if previous.IsZero() {
		return 10
	}
	return min(30, max(0, current.Sub(previous).Seconds()))
}

// span is a half-open time range [from, to).
type span struct{ from, to time.Time }

// Drains holds each machine's drain intervals, merged into disjoint,
// ordered spans. The zero value has no drains.
type Drains map[string][]span

// NewDrains merges intervals per machine. An open interval (To nil) runs to
// end.
func NewDrains(intervals []DrainInterval, end time.Time) Drains {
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

// Eligible is the part of a sample's span (t − seconds, t] that is outside
// the machine's drains.
func (d Drains) Eligible(machine string, t time.Time, seconds float64) float64 {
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
