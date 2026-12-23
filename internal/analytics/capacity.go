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
	// End is the window's end (now); the sample window is [End − JobWindow,
	// End]. Drains are the drain intervals overlapping it, left out of the
	// sample-based numbers; an open one runs to End. Draining is the present
	// intent per machine id: those machines leave the pool machine counts.
	End      time.Time
	Drains   []store.DrainInterval
	Draining map[string]bool
	// Earlier are fleet jobs created before the window that were still
	// running when it opened or started in it: read by Demand only.
	// NoDemand skips Demand, for callers that don't read it.
	Earlier  []store.JobRecord
	NoDemand bool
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
	drains := NewDrains(in.Drains, in.End)
	weights := WindowWeights(in.Samples, drains, in.End.Add(-in.JobWindow))
	windowS := days * 86400
	drained := make(map[string]float64)
	for id := range drains {
		drained[id] = drains.Inside(id, in.End.Add(-in.JobWindow), in.End)
	}
	var fleetMinutes, externalMinutes, ownNoAgentMinutes float64
	poolMinutes := make(map[string]float64)
	poolWeights := make(map[string][]WeightedSample)
	poolMachines := make(map[string]int)
	poolDraining := make(map[string]int)
	var queues Population
	fleetMachines, fleetDraining := 0, 0
	for _, machine := range in.Machines {
		if in.Draining[machine.ID] {
			poolDraining[machine.OS]++
			fleetDraining++
			continue
		}
		poolMachines[machine.OS]++
		fleetMachines++
	}
	for _, sample := range weights {
		poolWeights[sample.OS] = append(poolWeights[sample.OS], sample)
	}
	for _, job := range in.Jobs {
		if !job.Counted() {
			continue
		}
		if job.RanOn == api.RanOnFleet {
			queues.Add(job.Job)
		} else if job.FleetWait() {
			queues.AddWait(job)
		}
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
		case api.RanOnOwnNoAgent:
			ownNoAgentMinutes += minutes
		}
	}
	pool := func(name string, n, draining int, minutes float64, samples []WeightedSample) api.CapacityPool {
		p := capacityPool(name, n, minutes, days, observed, target, samples, windowS, drained)
		p.MachinesDraining = draining
		return p
	}
	out.Fleet = pool("fleet", fleetMachines, fleetDraining, fleetMinutes, weights)
	// A pool whose machines all drain stays listed, with 0 machines.
	for os := range poolDraining {
		if _, ok := poolMachines[os]; !ok {
			poolMachines[os] = 0
		}
	}
	for os, n := range poolMachines {
		out.Pools = append(out.Pools, pool(os, n, poolDraining[os], poolMinutes[os], poolWeights[os]))
	}
	slices.SortFunc(out.Pools, func(a, b api.CapacityPool) int { return cmp.Compare(a.Name, b.Name) })
	out.WallWorkflow, out.WallP95S = wallTime(in.Attempts)
	out.QueueByLabels = labelQueues(in.Jobs)
	if !in.NoDemand {
		out.Demand = Demand(append(slices.Clone(in.Earlier), in.Jobs...), weights, in.End.Add(-in.JobWindow), in.End)
	}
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
	if ownNoAgentMinutes > 0 {
		out.Hints = append(out.Hints, api.Hint{Level: "warn", Text: "Some jobs ran on your runners without an agent; these numbers leave them out."})
	}
	return out
}

// capacityPool builds one pool from its clipped samples. RunnersOnlineAvg is
// the sum over the pool's machines of each machine's online runner-seconds ÷
// its eligible time (the window minus its drain intervals), so a drain
// neither counts as lost capacity nor as capacity; offline time still counts
// as no runners online. A machine with no eligible time adds nothing.
func capacityPool(name string, n int, minutes, days, observed, target float64, samples []WeightedSample, windowS float64, drained map[string]float64) api.CapacityPool {
	totals := Totals(samples)
	p := api.CapacityPool{Name: name, Machines: n, MergesPerDayObserved: observed, RunnerMinutesPerDay: minutes / days,
		UtilizationPct: totals.Utilization()}
	online := make(map[string]float64)
	for _, sample := range samples {
		if sample.Online != nil && sample.Busy != nil {
			online[sample.MachineID] += float64(*sample.Online) * sample.RunnerSeconds
		}
	}
	for id, seconds := range online {
		if eligible := windowS - drained[id]; eligible > 0 {
			p.RunnersOnlineAvg += seconds / eligible
		}
	}
	hours := make(map[time.Time]SampleTotals)
	for _, sample := range samples {
		if sample.Online == nil || sample.Busy == nil {
			continue
		}
		hour := sample.T.Truncate(time.Hour)
		h := hours[hour]
		h.Online += float64(*sample.Online) * sample.RunnerSeconds
		h.Busy += float64(*sample.Busy) * sample.RunnerSeconds
		hours[hour] = h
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
		if job.QueueS == nil || !job.Counted() {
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
