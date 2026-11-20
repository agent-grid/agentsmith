package analytics

import (
	"math"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func Percentile(values []float64, quantile float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	values = slices.Clone(values)
	slices.Sort(values)
	rank := float64(len(values)-1) * quantile
	lower, upper := int(math.Floor(rank)), int(math.Ceil(rank))
	value := values[lower] + (values[upper]-values[lower])*(rank-float64(lower))
	return &value
}

type Population struct {
	Count, Success, Decided int
	Seconds                 float64
	Queues, Durations       []float64
}

func (p *Population) Add(job api.Job) {
	if job.Conclusion == "skipped" {
		return
	}
	p.Count++
	switch job.Conclusion {
	case "success":
		p.Success++
		p.Decided++
	case "failure", "timed_out":
		p.Decided++
	}
	if job.QueueS != nil {
		p.Queues = append(p.Queues, *job.QueueS)
	}
	if job.DurationS != nil {
		p.Durations = append(p.Durations, *job.DurationS)
		p.Seconds += *job.DurationS
	}
}

func (p Population) Summary() api.JobSummary {
	return api.JobSummary{
		Count: p.Count, SuccessPct: Percent(float64(p.Success), float64(p.Decided)), Minutes: p.Seconds / 60,
		QueueP50S: Percentile(p.Queues, .50), QueueP95S: Percentile(p.Queues, .95),
		DurationP50S: Percentile(p.Durations, .50), DurationP95S: Percentile(p.Durations, .95),
	}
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
}

func (s SampleTotals) Utilization() *float64 { return Percent(s.Busy, s.Online) }
func (s SampleTotals) Coverage(window time.Duration) float64 {
	p := Percent(s.Observed, window.Seconds()*float64(s.Machines))
	if p == nil {
		return 0
	}
	return min(100, *p)
}

type WeightedSample struct {
	store.JobSample
	Seconds float64
}

// Weights derives time gaps independently for each machine. Samples must be
// chronological within a machine. Unknown runner counts still observe the host.
func Weights(samples []store.JobSample) []WeightedSample {
	previous := make(map[string]time.Time)
	out := make([]WeightedSample, 0, len(samples))
	for _, sample := range samples {
		dt := 10.0
		if prev, ok := previous[sample.MachineID]; ok {
			dt = min(30, max(0, sample.T.Sub(prev).Seconds()))
		}
		previous[sample.MachineID] = sample.T
		out = append(out, WeightedSample{JobSample: sample, Seconds: dt})
	}
	return out
}

func Totals(samples []WeightedSample) SampleTotals {
	var out SampleTotals
	seen := make(map[string]bool)
	for _, sample := range samples {
		seen[sample.MachineID] = true
		out.Observed += sample.Seconds
		if sample.Online != nil && sample.Busy != nil {
			out.Online += float64(*sample.Online) * sample.Seconds
			out.Busy += float64(*sample.Busy) * sample.Seconds
		}
	}
	out.Machines = len(seen)
	return out
}

func CloudCost(job store.JobRecord, prices map[string]float64) float64 {
	if job.RanOn != api.RanOnFleet || job.DurationS == nil || job.Conclusion == "skipped" {
		return 0
	}
	os := job.OS
	if os == "darwin" {
		os = "macos"
	}
	return math.Ceil(*job.DurationS/60) * prices[os]
}
