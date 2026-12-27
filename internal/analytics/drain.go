package analytics

// Drain intervals in the capacity maths (SPEC.md §6, "Draining"). A sample
// stands for the span from the previous sample to itself (capped at 30 s;
// 10 s for the first). The part of that span inside one of its machine's
// drain intervals is dropped, by time, before weighting. Samples carry their
// own time, so late ones clip the same way. Job minutes and the host charts
// (CPU, memory, disk) are kept whole.

import (
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// Drains uses the same intervals as the store's hourly runner history.
type Drains = store.Drains

// NewDrains merges drain intervals by machine.
func NewDrains(intervals []store.DrainInterval, end time.Time) Drains {
	return store.NewDrains(intervals, end)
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
		dt := drains.Eligible("", t, windowSpan(prev, t, from))
		prev = t
		busy += float64(*sm.Busy) * dt
		online += float64(*sm.Online) * dt
	}
	return Percent(busy, online)
}
