package server

// What jobs used (SPEC.md §3.3 "Usage per job", §6 "Job usage").

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// withUsage sets Job.usage on the jobs that were measured.
func (s *Server) withUsage(ctx context.Context, items []api.Job) ([]api.Job, error) {
	var ids []int64
	for _, j := range items {
		if j.RanOn == api.RanOnFleet {
			ids = append(ids, j.ID)
		}
	}
	usage, err := s.Store.JobUsage(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if u, ok := usage[items[i].ID]; ok {
			items[i].Usage = &u
		}
	}
	return items, nil
}

// jobUsageReport covers the fleet jobs created in the last d that keep
// accepts (nil: all).
func (s *Server) jobUsageReport(ctx context.Context, window string, d time.Duration, repos []string, keep func(store.JobRecord) bool) (api.JobUsageReport, error) {
	now := s.requestNow(ctx)
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now, RanOn: api.RanOnFleet, Repos: repos})
	if err != nil {
		return api.JobUsageReport{}, err
	}
	usage, err := s.Store.JobUsageSince(ctx, now.Add(-d))
	if err != nil {
		return api.JobUsageReport{}, err
	}
	if keep != nil {
		jobs = slices.DeleteFunc(jobs, func(j store.JobRecord) bool { return !keep(j) })
	}
	return analytics.JobUsage(jobs, usage, window), nil
}

// jobUsage: GET /api/ui/job-usage.
func (s *Server) jobUsage(w http.ResponseWriter, r *http.Request) {
	window, d, ok := parseWindow(w, r, "7d")
	if !ok {
		return
	}
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	out, err := s.jobUsageReport(r.Context(), window, d, repos, nil)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) toolJobDemand(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window   string   `json:"window"`
		LabelSet []string `json:"label_set"`
		JobName  string   `json:"job_name"`
		Repo     string   `json:"repo"`
		Repos    []string `json:"repos"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, a.Repo, a.Repos)
	if err != nil {
		return nil, 0, err
	}
	if a.Repo != "" {
		repos = []string{a.Repo}
	}
	window, d := windowOr(a.Window, "7d")
	set := routing.LabelKey(a.LabelSet)
	rep, err := s.jobUsageReport(ctx, window, d, repos, func(j store.JobRecord) bool {
		return (len(a.LabelSet) == 0 || routing.LabelKey(j.Labels) == set) && (a.JobName == "" || j.Name == a.JobName)
	})
	if err != nil {
		return nil, 0, err
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.JobDemand{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Window: window, LabelSets: []mcp.LabelSetDemand{}, Jobs: []mcp.JobNameDemand{},
		Truncated: rep.LabelSetsMore+rep.JobsMore > 0}
	for _, l := range rep.LabelSets {
		labels, more := mcpGroupLabels(l.Labels)
		out.LabelSets = append(out.LabelSets, mcp.LabelSetDemand{Labels: labels, MoreLabels: more, Jobs: l.Jobs, Usage: mcpDemand(l.Usage)})
	}
	for _, j := range rep.Jobs {
		out.Jobs = append(out.Jobs, mcp.JobNameDemand{Repo: mcp.Clean(j.Repo), Workflow: mcp.Clean(j.Workflow), Name: mcp.Clean(j.Name),
			Jobs: j.Jobs, Usage: mcpDemand(j.Usage)})
	}
	return &out, len(out.LabelSets) + len(out.Jobs), nil
}

func mcpDemand(d *api.UsageDemand) *mcp.UsageDemand {
	if d == nil {
		return nil
	}
	return &mcp.UsageDemand{N: d.N, AvgCoresP50: mcp.Dec(d.AvgCoresP50), AvgCoresP95: mcp.Dec(d.AvgCoresP95), PeakCoresP95: mcp.Dec(d.PeakCoresP95),
		MemPeakP95: d.MemPeakP95, DiskWrittenP50: d.DiskWrittenP50, DiskWrittenP95: d.DiskWrittenP95}
}

func mcpJobUsage(u api.JobUsageStats) *mcp.JobUsage {
	return &mcp.JobUsage{StartedAt: mcp.Time(u.StartedAt), EndedAt: mcp.Time(u.EndedAt), CPUS: mcp.Dec(u.CPUS), AvgCores: mcp.Dec(u.AvgCores),
		PeakCores: mcp.Dec(u.PeakCores), MemPeak: u.MemPeak, MemAvg: u.MemAvg, MemPeakSampled: u.MemPeakSampled,
		SwapPeak: u.SwapPeak, SwapPeakSampled: u.SwapPeakSampled, DiskRead: u.DiskReadBytes, DiskWritten: u.DiskWrittenBytes, Partial: u.Partial}
}
