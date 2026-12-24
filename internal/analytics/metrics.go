package analytics

import (
	"math"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func Percentile(values []float64, quantile float64) *float64 {
	values = slices.Clone(values)
	slices.Sort(values)
	return SortedPercentile(values, quantile)
}

// SortedPercentile interpolates over values already sorted in ascending order.
func SortedPercentile(values []float64, quantile float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	rank := float64(len(values)-1) * quantile
	lower, upper := int(math.Floor(rank)), int(math.Ceil(rank))
	value := values[lower] + (values[upper]-values[lower])*(rank-float64(lower))
	return &value
}

type Population struct {
	Count, Success, Decided int
	CancelledJobs           int // of Count, cancelled on their runner
	Seconds                 float64
	Queues, Durations       []float64
	Cancelled               api.CancelledWaiting
}

// AddWaits adds queue times. They are a set of their own (store.Waits, by
// when the wait ended), beside the jobs Add counts.
func (p *Population) AddWaits(waits []store.Wait) {
	for _, w := range waits {
		p.Queues = append(p.Queues, w.Seconds)
		CountCancelled(&p.Cancelled, w)
	}
}

// CountCancelled adds w to c when its job was cancelled while it waited for a
// runner.
func CountCancelled(c *api.CancelledWaiting, w store.Wait) {
	if !w.Job.NeverStarted() {
		return
	}
	c.Count++
	if w.Job.Superseded {
		c.Superseded++
	} else {
		c.NotSuperseded++
	}
}

// Add counts a job, its result, duration and minutes; its queue time is
// AddWaits'.
func (p *Population) Add(job api.Job) {
	if !job.Counted() {
		return
	}
	p.Count++
	switch job.Conclusion {
	case "success":
		p.Success++
		p.Decided++
	case "failure", "timed_out":
		p.Decided++
	case "cancelled":
		p.CancelledJobs++
	}
	if job.DurationS != nil {
		p.Durations = append(p.Durations, *job.DurationS)
		p.Seconds += *job.DurationS
	}
}

// longWaitS is the wait the over_5m numbers count from: longer than it.
const longWaitS = 5 * 60

// Over5m is how many of the queue times are over 5 minutes, and their share
// of all of them; the share is nil with none.
func Over5m(queues []float64) (int, *float64) {
	n := 0
	for _, q := range queues {
		if q > longWaitS {
			n++
		}
	}
	return n, Percent(float64(n), float64(len(queues)))
}

func (p Population) Summary() api.JobSummary {
	queues, durations := slices.Clone(p.Queues), slices.Clone(p.Durations)
	slices.Sort(queues)
	slices.Sort(durations)
	over, overPct := Over5m(queues)
	return api.JobSummary{
		QueueJobs: len(queues), QueueOver5m: over, QueueOver5mPct: overPct, DurationMaxS: SortedPercentile(durations, 1),
		DurationJobs: len(durations), Failed: p.Decided - p.Success, Cancelled: p.CancelledJobs,
		Count: p.Count, SuccessPct: Percent(float64(p.Success), float64(p.Decided)), Minutes: p.Seconds / 60,
		QueueP5S: SortedPercentile(queues, .05), QueueP10S: SortedPercentile(queues, .10),
		QueueP50S: SortedPercentile(queues, .50), QueueP95S: SortedPercentile(queues, .95),
		QueueP99S: SortedPercentile(queues, .99), QueueMeanS: Mean(queues), CancelledWaiting: p.Cancelled,
		DurationP5S: SortedPercentile(durations, .05), DurationP10S: SortedPercentile(durations, .10),
		DurationP50S: SortedPercentile(durations, .50), DurationP95S: SortedPercentile(durations, .95),
		DurationP99S: SortedPercentile(durations, .99), DurationMeanS: Mean(durations),
	}
}

// Mean is the arithmetic mean, nil for no values.
func Mean(values []float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	mean := sum / float64(len(values))
	return &mean
}

func Percent(n, d float64) *float64 {
	if d <= 0 {
		return nil
	}
	value := 100 * n / d
	return &value
}

type SampleTotals struct {
	Observed, Online, Busy float64
	Machines               int
	// Drained is the drain time inside the window, summed over Machines;
	// it leaves the coverage denominator (SPEC.md §6).
	Drained float64
}

func (s SampleTotals) Utilization() *float64 { return Percent(s.Busy, s.Online) }

// Coverage is observed machine-seconds ÷ (window × machines − drained
// machine-seconds), at most 100; 0 when no machine-second is eligible.
func (s SampleTotals) Coverage(window time.Duration) float64 {
	p := Percent(s.Observed, window.Seconds()*float64(s.Machines)-s.Drained)
	if p == nil {
		return 0
	}
	return min(100, *p)
}

// ExcludeDrains sets Machines to the machines given and Drained to their
// drain time inside [to − window, to).
func (s *SampleTotals) ExcludeDrains(machines []string, drains Drains, to time.Time, window time.Duration) {
	s.Machines, s.Drained = len(machines), 0
	for _, id := range machines {
		s.Drained += drains.Inside(id, to.Add(-window), to)
	}
}

type WeightedSample struct {
	store.JobSample
	// ObservedSeconds and RunnerSeconds leave out drain time; HostSeconds is
	// the whole span, for the host charts (CPU), which drains do not clip.
	ObservedSeconds float64
	RunnerSeconds   float64
	HostSeconds     float64
}

// Weights derives gaps independently for each machine. Unknown runner counts
// still observe the host but do not advance the runner utilization series.
func Weights(samples []store.JobSample) []WeightedSample {
	return WeightsClipped(samples, nil)
}

// WeightsClipped is Weights with each span's part inside one of its
// machine's drain intervals dropped, by time, before weighting.
func WeightsClipped(samples []store.JobSample, drains Drains) []WeightedSample {
	return WindowWeights(samples, drains, time.Time{})
}

// WindowWeights is WeightsClipped for a window that starts at from: the span
// of a machine's first sample never reaches before from, so it is clipped to
// the window start before drains are subtracted. HostSeconds, for the host
// charts, stays whole. A zero from means no window start.
func WindowWeights(samples []store.JobSample, drains Drains, from time.Time) []WeightedSample {
	previous := make(map[string]time.Time)
	previousRunner := make(map[string]time.Time)
	out := make([]WeightedSample, 0, len(samples))
	for _, sample := range samples {
		host := sampleSeconds(previous[sample.MachineID], sample.T)
		observed := windowSpan(previous[sample.MachineID], sample.T, from)
		weighted := WeightedSample{JobSample: sample, HostSeconds: host, ObservedSeconds: drains.eligible(sample.MachineID, sample.T, observed)}
		previous[sample.MachineID] = sample.T
		if sample.Online != nil && sample.Busy != nil {
			weighted.RunnerSeconds = drains.eligible(sample.MachineID, sample.T, windowSpan(previousRunner[sample.MachineID], sample.T, from))
			previousRunner[sample.MachineID] = sample.T
		}
		out = append(out, weighted)
	}
	return out
}

// windowSpan is sampleSeconds with a first span clipped to the window start.
func windowSpan(previous, current, from time.Time) float64 {
	span := sampleSeconds(previous, current)
	if previous.IsZero() && !from.IsZero() {
		span = min(span, max(0, current.Sub(from).Seconds()))
	}
	return span
}

func sampleSeconds(previous, current time.Time) float64 {
	if previous.IsZero() {
		return 10
	}
	return min(30, max(0, current.Sub(previous).Seconds()))
}

func Totals(samples []WeightedSample) SampleTotals {
	var out SampleTotals
	seen := make(map[string]bool)
	for _, sample := range samples {
		seen[sample.MachineID] = true
		out.Observed += sample.ObservedSeconds
		if sample.Online != nil && sample.Busy != nil {
			out.Online += float64(*sample.Online) * sample.RunnerSeconds
			out.Busy += float64(*sample.Busy) * sample.RunnerSeconds
		}
	}
	out.Machines = len(seen)
	return out
}
