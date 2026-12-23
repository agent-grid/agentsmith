package analytics

import (
	"cmp"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provider"
	"github.com/agent-grid/agentsmith/internal/store"
)

// shareKey groups a job's runs for MachineShare: by machine in the fleet,
// by provider outside it.
type shareKey struct{ ID, Name, Provider string }

type jobGroup struct {
	pop  Population
	runs map[int64]bool
}

func group() *jobGroup { return &jobGroup{runs: make(map[int64]bool)} }
func (g *jobGroup) add(job api.Job) {
	g.runs[job.RunID] = true
	g.pop.Add(job)
}
func (g *jobGroup) rollup() api.RollupStats {
	s := g.pop.Summary()
	return api.RollupStats{Runs: len(g.runs), Jobs: s.Count, SuccessPct: s.SuccessPct, P50S: s.DurationP50S,
		P95S: s.DurationP95S, Minutes: s.Minutes, QueueP95S: s.QueueP95S}
}

// Repos is the Repos page: jobs are those created in the window, waits those
// that ended in it (Store.Waits), for the queue p95 only. A wait whose
// workflow or job has no job in the window counts at the levels listed.
func Repos(jobs []store.JobRecord, waits []store.Wait, watched []string) []api.RepoRollup {
	type jobNode struct {
		total    *jobGroup
		machines map[shareKey]*jobGroup
	}
	type workflowNode struct {
		total *jobGroup
		jobs  map[string]*jobNode
	}
	type repoNode struct {
		total     *jobGroup
		workflows map[string]*workflowNode
	}
	repos := make(map[string]*repoNode)
	for _, repo := range watched {
		repos[repo] = &repoNode{group(), make(map[string]*workflowNode)}
	}
	for _, job := range jobs {
		if !job.Counted() {
			continue
		}
		r := repos[job.Repo]
		if r == nil {
			r = &repoNode{group(), make(map[string]*workflowNode)}
			repos[job.Repo] = r
		}
		w := r.workflows[job.Workflow]
		if w == nil {
			w = &workflowNode{group(), make(map[string]*jobNode)}
			r.workflows[job.Workflow] = w
		}
		j := w.jobs[job.Name]
		if j == nil {
			j = &jobNode{group(), make(map[shareKey]*jobGroup)}
			w.jobs[job.Name] = j
		}
		r.total.add(job.Job)
		w.total.add(job.Job)
		j.total.add(job.Job)
		if job.MachineName != "" || job.MachineID != "" {
			m := shareKey{ID: job.MachineID, Name: job.MachineName, Provider: job.Provider}
			if job.MachineID == "" && job.Provider != api.ProviderGitHub && job.Provider != api.ProviderOther {
				m.Name = provider.Name(job.Provider)
			}
			if j.machines[m] == nil {
				j.machines[m] = group()
			}
			j.machines[m].add(job.Job)
		}
	}
	for i, w := range waits {
		one := waits[i : i+1]
		r := repos[w.Job.Repo]
		if r == nil {
			continue
		}
		r.total.pop.AddWaits(one)
		if wf := r.workflows[w.Job.Workflow]; wf != nil {
			wf.total.pop.AddWaits(one)
			if j := wf.jobs[w.Job.Name]; j != nil {
				j.total.pop.AddWaits(one)
			}
		}
	}
	items := make([]api.RepoRollup, 0, len(repos))
	for name, r := range repos {
		repo := api.RepoRollup{Repo: name, Stats: r.total.rollup(), Workflows: make([]api.WorkflowRollup, 0, len(r.workflows))}
		for name, w := range r.workflows {
			workflow := api.WorkflowRollup{Workflow: name, Stats: w.total.rollup(), Jobs: make([]api.JobRollup, 0, len(w.jobs))}
			for name, j := range w.jobs {
				job := api.JobRollup{Name: name, Stats: j.total.rollup(), Machines: make([]api.MachineShare, 0, len(j.machines))}
				for m, g := range j.machines {
					job.Machines = append(job.Machines, api.MachineShare{MachineID: m.ID, MachineName: m.Name, Provider: m.Provider, Count: g.pop.Count, P50S: Percentile(g.pop.Durations, .50)})
				}
				slices.SortFunc(job.Machines, func(a, b api.MachineShare) int {
					if n := cmp.Compare(a.MachineName, b.MachineName); n != 0 {
						return n
					}
					return cmp.Compare(a.MachineID, b.MachineID)
				})
				workflow.Jobs = append(workflow.Jobs, job)
			}
			slices.SortFunc(workflow.Jobs, func(a, b api.JobRollup) int { return cmp.Compare(a.Name, b.Name) })
			repo.Workflows = append(repo.Workflows, workflow)
		}
		slices.SortFunc(repo.Workflows, func(a, b api.WorkflowRollup) int { return cmp.Compare(a.Workflow, b.Workflow) })
		items = append(items, repo)
	}
	slices.SortFunc(items, func(a, b api.RepoRollup) int { return cmp.Compare(a.Repo, b.Repo) })
	return items
}

func Benchmarks(jobs []store.JobRecord, window, repo, workflow string) api.Benchmarks {
	const minRuns = 3
	type pair struct{ repo, workflow string }
	type cell struct {
		pop       Population
		durations []float64
		queues    []float64
	}
	type dataset struct {
		count int
		jobs  map[string]map[string]*cell
	}
	data := make(map[pair]*dataset)
	machines := make(map[string]api.MachineRef)
	for _, job := range jobs {
		if job.Provider == "" && job.RanOn == api.RanOnFleet {
			job.Provider = api.ProviderFleet
		}
		if job.Provider == "" || !job.Counted() {
			continue
		}
		// Fleet columns are machines; outside the fleet, see externalColumn.
		col := api.MachineRef{ID: job.MachineID, DisplayName: job.MachineName, OS: job.OS, Provider: api.ProviderFleet}
		if job.Provider != api.ProviderFleet {
			col = externalColumn(job.Job)
		} else if job.MachineID == "" {
			continue
		}
		key := pair{job.Repo, job.Workflow}
		d := data[key]
		if d == nil {
			d = &dataset{jobs: make(map[string]map[string]*cell)}
			data[key] = d
		}
		d.count++
		row := d.jobs[job.Name]
		if row == nil {
			row = make(map[string]*cell)
			d.jobs[job.Name] = row
		}
		c := row[col.ID]
		if c == nil {
			c = &cell{}
			row[col.ID] = c
		}
		if job.QueueS != nil {
			c.queues = append(c.queues, *job.QueueS)
		}
		c.pop.Add(job.Job)
		if job.Conclusion == "success" && job.DurationS != nil {
			c.durations = append(c.durations, *job.DurationS)
		}
		machines[col.ID] = col
	}
	out := api.Benchmarks{Window: window, Repo: repo, Workflow: workflow, Options: []api.BenchOption{}, Machines: []api.MachineRef{}, Rows: []api.BenchmarkRow{}}
	best := 0
	for key, d := range data {
		enough := false
		for _, row := range d.jobs {
			for _, c := range row {
				enough = enough || len(c.durations) >= minRuns
			}
		}
		if enough {
			if (repo == "" || repo == key.repo) && (workflow == "" || workflow == key.workflow) &&
				(d.count > best || (d.count == best && (key.repo < out.Repo || (key.repo == out.Repo && key.workflow < out.Workflow)))) {
				best, out.Repo, out.Workflow = d.count, key.repo, key.workflow
			}
			out.Options = append(out.Options, api.BenchOption{Repo: key.repo, Workflow: key.workflow, Jobs: d.count})
		}
	}
	slices.SortFunc(out.Options, func(a, b api.BenchOption) int {
		if n := cmp.Compare(a.Repo, b.Repo); n != 0 {
			return n
		}
		return cmp.Compare(a.Workflow, b.Workflow)
	})
	d := data[pair{out.Repo, out.Workflow}]
	if d == nil {
		return out
	}
	used := make(map[string]bool)
	for name, cells := range d.jobs {
		row := api.BenchmarkRow{Job: name, Cells: make(map[string]api.BenchmarkCell)}
		var fastest float64
		for id, c := range cells {
			if len(c.durations) < minRuns {
				continue
			}
			p50 := *Percentile(c.durations, .50)
			p90 := *Percentile(c.durations, .90)
			row.Cells[id] = api.BenchmarkCell{N: len(c.durations), P50S: p50, P90S: p90, QueueP50S: Percentile(c.queues, .50), SuccessPct: Percent(float64(c.pop.Success), float64(c.pop.Decided))}
			if row.Fastest == "" || p50 < fastest || (p50 == fastest && id < row.Fastest) {
				row.Fastest, fastest = id, p50
			}
			used[id] = true
		}
		if len(row.Cells) == 0 {
			continue
		}
		if fastest > 0 {
			for id, c := range row.Cells {
				ratio := c.P50S / fastest
				c.Ratio = &ratio
				row.Cells[id] = c
			}
		}
		out.Rows = append(out.Rows, row)
	}
	// Only send small samples at intersections of qualifying rows and columns.
	for i := range out.Rows {
		row := &out.Rows[i]
		for id, c := range d.jobs[row.Job] {
			if n := len(c.durations); used[id] && n > 0 && n < minRuns {
				if row.UnderThreshold == nil {
					row.UnderThreshold = make(map[string]int)
				}
				row.UnderThreshold[id] = n
			}
		}
	}
	for id := range used {
		out.Machines = append(out.Machines, machines[id])
	}
	slices.SortFunc(out.Machines, func(a, b api.MachineRef) int {
		if n := cmp.Compare(provider.Order(a.Provider), provider.Order(b.Provider)); n != 0 {
			return n
		}
		if n := cmp.Compare(a.ProviderName, b.ProviderName); n != 0 {
			return n
		}
		if n := cmp.Compare(a.DisplayName, b.DisplayName); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	slices.SortFunc(out.Rows, func(a, b api.BenchmarkRow) int { return cmp.Compare(a.Job, b.Job) })
	return out
}

// externalColumn is the Benchmarks column of a job outside the fleet
// (SPEC.md §6 "Benchmark"). A hosted service (GitHub-hosted, GitHub larger
// runners, a recognised third-party service) gets one column per runs-on
// label set, so each image and size is its own comparison point; a
// self-hosted runner without an agent, or one nobody can name (other), gets
// one per runner name; a user rule (custom:<name>) is one group. Without a
// key the column is the provider's.
func externalColumn(job api.Job) api.MachineRef {
	name := provider.Name(job.Provider)
	key := ""
	switch {
	case strings.HasPrefix(job.Provider, api.ProviderCustomPrefix):
	case job.Provider == api.ProviderOther, job.Provider == api.ProviderOwnNoAgent:
		// A runner name keeps its case, as GitHub shows it; labels are
		// case-insensitive in runs-on, so they are lower-cased.
		key = strings.TrimSpace(job.RunnerName)
	default:
		labels := make([]string, 0, len(job.Labels))
		for _, l := range job.Labels {
			l = strings.ToLower(strings.TrimSpace(l))
			if l != "" && l != "self-hosted" && !slices.Contains(labels, l) {
				labels = append(labels, l)
			}
		}
		slices.Sort(labels)
		key = strings.Join(labels, " ")
	}
	if key == "" {
		return api.MachineRef{ID: "provider:" + job.Provider, DisplayName: name, Provider: job.Provider, ProviderName: name}
	}
	return api.MachineRef{ID: "provider:" + job.Provider + ":" + key, DisplayName: key, Provider: job.Provider, ProviderName: name}
}
