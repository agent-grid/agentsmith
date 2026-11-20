package analytics

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

type CapacityInput struct {
	Window    string
	JobWindow time.Duration
	Jobs      []store.JobRecord
	Samples   []store.JobSample
	Machines  []api.MachineRef
	Attempts  []store.WorkflowAttempt
	Merges    int
	Target    float64
}

func Capacity(in CapacityInput) api.Capacity {
	days := in.JobWindow.Hours() / 24
	if days <= 0 {
		days = 1
	}
	observed := float64(in.Merges) / days
	target := in.Target
	if target == 0 {
		target = observed
	}
	out := api.Capacity{Window: in.Window, MergesPerDayTarget: target, Pools: []api.CapacityPool{}, Hints: []api.Hint{}}
	weights := Weights(in.Samples)
	var fleetMinutes, externalMinutes float64
	poolMinutes := make(map[string]float64)
	poolWeights := make(map[string][]WeightedSample)
	poolMachines := make(map[string]int)
	var queues Population
	for _, machine := range in.Machines {
		poolMachines[machine.OS]++
	}
	for _, sample := range weights {
		poolWeights[sample.OS] = append(poolWeights[sample.OS], sample)
	}
	for _, job := range in.Jobs {
		if job.Conclusion == "skipped" {
			continue
		}
		queues.Add(job.Job)
		if job.DurationS == nil {
			continue
		}
		minutes := *job.DurationS / 60
		switch job.RanOn {
		case api.RanOnFleet:
			fleetMinutes += minutes
			poolMinutes[job.OS] += minutes
		case api.RanOnHosted, api.RanOnOther:
			externalMinutes += minutes
		}
	}
	out.Fleet = capacityPool("fleet", len(in.Machines), fleetMinutes, days, observed, target, weights)
	for os, n := range poolMachines {
		out.Pools = append(out.Pools, capacityPool(os, n, poolMinutes[os], days, observed, target, poolWeights[os]))
	}
	slices.SortFunc(out.Pools, func(a, b api.CapacityPool) int { return cmp.Compare(a.Name, b.Name) })
	out.WallWorkflow, out.WallP95S = wallTime(in.Attempts)
	out.QueueByLabels = labelQueues(in.Jobs)
	for _, p := range append([]api.CapacityPool{out.Fleet}, out.Pools...) {
		if exceeds(p.LoadPct, 70) {
			out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: fmt.Sprintf("The %s pool exceeds 70%% estimated load at the target merge rate.", p.Name)})
		}
		if exceeds(p.PeakHourUtilizationPct, 85) {
			out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: fmt.Sprintf("The %s pool exceeds 85%% utilization in its busiest hour.", p.Name)})
		}
		if p.Name != "fleet" && p.Machines == 1 {
			out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: fmt.Sprintf("The %s pool has only one machine.", p.Name)})
		}
	}
	if exceeds(Percentile(queues.Queues, .95), 120) {
		out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: "The p95 queue time exceeds two minutes."})
	}
	if exceeds(out.WallP95S, 600) {
		out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: "The busiest pull request workflow has a p95 wall time above ten minutes."})
	}
	if externalMinutes > 0 {
		out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: "Some jobs ran on GitHub-hosted or unclassified runners."})
	}
	return out
}

func capacityPool(name string, n int, minutes, days, observed, target float64, samples []WeightedSample) api.CapacityPool {
	p := api.CapacityPool{Name: name, Machines: n, MergesPerDayObserved: observed, RunnerMinutesPerDay: minutes / days,
		UtilizationPct: Totals(samples).Utilization()}
	type totals struct{ seconds, online float64 }
	machines := make(map[string]totals)
	hours := make(map[time.Time]SampleTotals)
	for _, sample := range samples {
		if sample.Online == nil || sample.Busy == nil {
			continue
		}
		m := machines[sample.MachineID]
		m.seconds += sample.RunnerSeconds
		m.online += float64(*sample.Online) * sample.RunnerSeconds
		machines[sample.MachineID] = m
		hour := sample.T.Truncate(time.Hour)
		h := hours[hour]
		h.Online += float64(*sample.Online) * sample.RunnerSeconds
		h.Busy += float64(*sample.Busy) * sample.RunnerSeconds
		hours[hour] = h
	}
	for _, m := range machines {
		if m.seconds > 0 {
			p.RunnersOnlineAvg += m.online / m.seconds
		}
	}
	for _, h := range hours {
		v := h.Utilization()
		if v != nil && (p.PeakHourUtilizationPct == nil || *v > *p.PeakHourUtilizationPct) {
			p.PeakHourUtilizationPct = v
		}
	}
	p.RunnerMinutesAvailable = p.RunnersOnlineAvg * 1440
	if observed > 0 {
		perMerge := p.RunnerMinutesPerDay / observed
		p.RunnerMinutesPerMerge = &perMerge
		p.LoadPct = Percent(target*perMerge, p.RunnerMinutesAvailable)
		if perMerge > 0 && p.RunnerMinutesAvailable > 0 {
			headroom := 0.7*p.RunnerMinutesAvailable/perMerge - target
			p.HeadroomMergesPerDay = &headroom
		}
	}
	return p
}

func wallTime(attempts []store.WorkflowAttempt) (string, *float64) {
	type workflow struct{ repo, name string }
	grouped := make(map[workflow][]float64)
	for _, attempt := range attempts {
		key := workflow{attempt.Repo, attempt.Workflow}
		grouped[key] = append(grouped[key], attempt.Seconds)
	}
	var best workflow
	var sample []float64
	for key, values := range grouped {
		if len(values) > len(sample) || (len(values) == len(sample) && (key.repo < best.repo || (key.repo == best.repo && key.name < best.name))) {
			best, sample = key, values
		}
	}
	return best.name, Percentile(sample, .95)
}

func labelQueues(jobs []store.JobRecord) []api.LabelQueue {
	type group struct {
		labels []string
		values []float64
	}
	groups := make(map[string]*group)
	for _, job := range jobs {
		if job.QueueS == nil || job.Conclusion == "skipped" {
			continue
		}
		labels := append([]string{}, job.Labels...)
		slices.Sort(labels)
		labels = slices.Compact(labels)
		raw, _ := json.Marshal(labels)
		key := string(raw)
		if groups[key] == nil {
			groups[key] = &group{labels: labels}
		}
		groups[key].values = append(groups[key].values, *job.QueueS)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	out := make([]api.LabelQueue, 0, len(keys))
	for _, key := range keys {
		g := groups[key]
		out = append(out, api.LabelQueue{Labels: g.labels, Jobs: len(g.values), QueueP50S: Percentile(g.values, .50), QueueP95S: Percentile(g.values, .95)})
	}
	return out
}

func exceeds(value *float64, threshold float64) bool { return value != nil && *value > threshold }
