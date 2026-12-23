package analytics

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// UsageGroup collects what a group's jobs used (SPEC.md §6 "Job usage").
type UsageGroup struct {
	avg, peak, mem, written []float64
}

// Add counts one measured job; partial records are left out.
func (g *UsageGroup) Add(u api.JobUsageStats) {
	if u.Partial {
		return
	}
	g.avg, g.peak, g.mem = append(g.avg, u.AvgCores), append(g.peak, u.PeakCores), append(g.mem, float64(u.MemPeak))
	if u.DiskWrittenBytes != nil {
		g.written = append(g.written, float64(*u.DiskWrittenBytes))
	}
}

// Demand is nil when no job was measured.
func (g *UsageGroup) Demand() *api.UsageDemand {
	if g == nil || len(g.avg) == 0 {
		return nil
	}
	size := func(values []float64, q float64) *uint64 {
		p := Percentile(values, q)
		if p == nil {
			return nil
		}
		v := uint64(math.Round(*p))
		return &v
	}
	return &api.UsageDemand{N: len(g.avg), AvgCoresP50: *Percentile(g.avg, .50), AvgCoresP95: *Percentile(g.avg, .95),
		PeakCoresP95: *Percentile(g.peak, .95), MemPeakP95: *size(g.mem, .95),
		DiskWrittenP50: size(g.written, .50), DiskWrittenP95: size(g.written, .95)}
}

// LabelUsage groups what the fleet's jobs used by routing.LabelKey.
func LabelUsage(jobs []store.JobRecord, usage map[int64]api.JobUsageStats) map[string]*UsageGroup {
	out := map[string]*UsageGroup{}
	for _, j := range jobs {
		u, ok := usage[j.ID]
		if !ok || j.RanOn != api.RanOnFleet {
			continue
		}
		key := routing.LabelKey(j.Labels)
		if out[key] == nil {
			out[key] = &UsageGroup{}
		}
		out[key].Add(u)
	}
	return out
}

// maxUsageRows caps each list of a JobUsageReport.
const maxUsageRows = 100

// JobUsage is demand per label set and per job (repo, workflow, name) over
// the finished fleet jobs, most jobs first.
func JobUsage(jobs []store.JobRecord, usage map[int64]api.JobUsageStats, window string) api.JobUsageReport {
	type group[T any] struct {
		UsageGroup
		row T
		key string
		n   int
	}
	sets, names := map[string]*group[[]string]{}, map[[3]string]*group[api.JobNameUsage]{}
	for _, j := range jobs {
		if j.RanOn != api.RanOnFleet || j.Status != "completed" || !j.Counted() {
			continue
		}
		key, id := routing.LabelKey(j.Labels), [3]string{j.Repo, j.Workflow, j.Name}
		if sets[key] == nil {
			sets[key] = &group[[]string]{row: append([]string{}, j.Labels...), key: key}
		}
		if names[id] == nil {
			names[id] = &group[api.JobNameUsage]{row: api.JobNameUsage{Repo: j.Repo, Workflow: j.Workflow, Name: j.Name}, key: strings.Join(id[:], "\x00")}
		}
		set, name := sets[key], names[id]
		set.n++
		name.n++
		if u, ok := usage[j.ID]; ok {
			set.Add(u)
			name.Add(u)
		}
	}
	out := api.JobUsageReport{Window: window, LabelSets: []api.LabelSetUsage{}, Jobs: []api.JobNameUsage{}}
	for _, g := range sets {
		out.LabelSets = append(out.LabelSets, api.LabelSetUsage{Labels: g.row, Jobs: g.n, Usage: g.Demand()})
	}
	for _, g := range names {
		g.row.Jobs, g.row.Usage = g.n, g.Demand()
		out.Jobs = append(out.Jobs, g.row)
	}
	slices.SortFunc(out.LabelSets, func(a, b api.LabelSetUsage) int {
		return cmp.Or(cmp.Compare(b.Jobs, a.Jobs), strings.Compare(routing.LabelKey(a.Labels), routing.LabelKey(b.Labels)))
	})
	slices.SortFunc(out.Jobs, func(a, b api.JobNameUsage) int {
		return cmp.Or(cmp.Compare(b.Jobs, a.Jobs), cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Workflow, b.Workflow), cmp.Compare(a.Name, b.Name))
	})
	if n := len(out.LabelSets) - maxUsageRows; n > 0 {
		out.LabelSets, out.LabelSetsMore = out.LabelSets[:maxUsageRows], n
	}
	if n := len(out.Jobs) - maxUsageRows; n > 0 {
		out.Jobs, out.JobsMore = out.Jobs[:maxUsageRows], n
	}
	return out
}
