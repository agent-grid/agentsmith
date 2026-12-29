package server

// MCP job, analytics and drift tools (SPEC.md §5.5).

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// mcpJobRetention is how far back jobs are kept and may be asked for.
const mcpJobRetention = 30 * 24 * time.Hour

var allWindows = []string{"1h", "24h", "7d", "14d", "30d"}

func (s *Server) mcpJobTools() []mcp.Tool {
	repoArg := mcp.Untrusted("Exact owner/repo, as list_repos shows it.").With("maxLength", 256)
	workflowArg := mcp.Untrusted("Exact workflow name, as list_repos shows it.").With("maxLength", 256)
	machineArg := mcp.Str("Machine id (m_…) or exact display name.").With("maxLength", 256)
	reposArg := mcpReposArg
	return []mcp.Tool{
		{
			Access: mcp.ReadTool,
			Name:   "list_repos", Title: "List repos", Heavy: true,
			Description:  "The watched repos with runs, jobs, success rate, duration p50/p95, minutes and queue p95, and their workflows by name (the names to filter on).",
			InputSchema:  mcp.Obj(map[string]mcp.Schema{"window": mcp.WindowArg("7d", allWindows...), "repos": reposArg}),
			OutputSchema: mcp.RepoListSchema, Call: s.toolListRepos,
		},
		{
			Access: mcp.ReadTool,
			Name:   "list_jobs", Title: "List jobs",
			Description: "Jobs created in the window, or let go in it by an approval or their concurrency group; newest first by creation, filtered. Use window, or since and until (ISO 8601, within the last 30 days).",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window": mcp.WindowArg("24h", allWindows...),
				"since":  mcp.Str("ISO 8601 start; replaces window.").With("maxLength", 40),
				"until":  mcp.Str("ISO 8601 end; default now.").With("maxLength", 40),
				"repo":   repoArg, "repos": reposArg, "workflow": workflowArg,
				"name":       mcp.Untrusted("Exact job name.").With("maxLength", 256),
				"branch":     mcp.Untrusted("Exact branch.").With("maxLength", 256),
				"status":     mcp.Enum("", "queued", "in_progress", "completed", "waiting", "pending", "requested"),
				"conclusion": mcp.Enum("", "success", "failure", "cancelled", "timed_out", "neutral", "action_required", "stale"),
				"machine":    machineArg,
				"ran_on":     mcp.Enum(mcp.RanOnText, mcp.RanOnValues...),
				"limit":      mcp.LimitArg, "cursor": mcp.CursorArg,
			}),
			OutputSchema: mcp.JobListSchema, Call: s.toolListJobs,
		},
		{
			Access: mcp.ReadTool,
			Name:   "get_job", Title: "Get job",
			Description:  "One job by its GitHub job id: the list_jobs row plus run id, attempt, event, commit, labels, runner group, placement (why it landed where it did, as a fixed code with counts) and usage (CPU, memory, swap and disk, when measured).",
			InputSchema:  mcp.Obj(map[string]mcp.Schema{"job_id": mcp.Int("GitHub job id.").With("minimum", 1)}, "job_id"),
			OutputSchema: mcp.JobDetailSchema, Call: s.toolGetJob,
		},
		{
			Access: mcp.ReadTool,
			Name:   "get_routing", Title: "Get routing", Heavy: true,
			Description: "Where a repo's jobs can run: per workflow job (latest runs-on labels in the last 30 days), eligible fleet runners per machine, " +
				"and for a machine with none the first reason as a fixed code (no_runner, label_mismatch with missing_labels, offline, draining, drained, stopped, org_runner, labels_unknown). " +
				"GitHub picks among eligible idle runners; the order cannot be seen or set.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"repo": repoArg, "workflow": workflowArg,
				"job": mcp.Untrusted("Exact job name.").With("maxLength", 256),
			}, "repo"),
			OutputSchema: mcp.RoutingSchema, Call: s.toolGetRouting,
		},
		{
			Access: mcp.ReadTool,
			Name:   "queue_times", Title: "Queue times", Heavy: true,
			Description: "How long jobs waited for one of your own runners, with or without an agent (GitHub-hosted and third-party jobs are left out), by when the wait ended: p50, p95, p99 and max overall and per group, the previous window of equal length, and jobs queued now (or when GitHub was last synced: open_jobs.stale).",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window": mcp.WindowArg("24h", allWindows...), "repo": repoArg, "repos": reposArg, "workflow": workflowArg,
				"group_by": mcp.Enum("Default none.", "none", "labels", "repo", "machine", "hour"),
			}),
			OutputSchema: mcp.QueueTimesSchema, Call: s.toolQueueTimes,
		},
		{
			Access: mcp.ReadTool,
			Name:   "benchmarks", Title: "Benchmarks", Heavy: true,
			Description:  "Per job, per machine: successful runs, duration p50 and p90, success rate and the ratio to the fastest machine. Without repo and workflow, the busiest pair.",
			InputSchema:  mcp.Obj(map[string]mcp.Schema{"repo": repoArg, "workflow": workflowArg, "window": mcp.WindowArg("30d", allWindows...)}),
			OutputSchema: mcp.BenchmarksSchema, Call: s.toolBenchmarks,
		},
		{
			Access: mcp.ReadTool,
			Name:   "capacity", Title: "Capacity", Heavy: true,
			Description: "Per pool and fleet-wide: merges a day, runner minutes per merge, load at the target, headroom, peak-hour utilization, workflow wall time, and hints as fixed codes. target_merges_per_day is a what-if, never saved. Built from machine samples, kept 7 days: 14d and 30d are answered for the last 7 days, and effective_window says so (window echoes the request).",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window":                mcp.WindowArg("7d", allWindows...),
				"target_merges_per_day": mcp.Num("What-if target.").With("minimum", 0, "maximum", 100000),
				"repos":                 reposArg,
			}),
			OutputSchema: mcp.CapacitySchema, Call: s.toolCapacity,
		},
		{
			Access: mcp.ReadTool,
			Name:   "job_demand", Title: "Job demand", Heavy: true,
			Description: "What finished fleet jobs used, per label set and per job name: average cores p50 and p95, peak cores p95, peak memory p95 and disk written p50 and p95, over n measured jobs. " +
				"For sizing runners and label sets. Measured on Linux runners with their own systemd unit; usage is absent where nothing was measured. Container jobs are undercounted. Memory includes page cache left by earlier jobs on the same runner, so it can be far above what a job needed: an upper bound.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window":    mcp.WindowArg("7d", allWindows...),
				"label_set": mcp.Arr(mcp.Untrusted("Label.").With("maxLength", 256), "Only jobs that ask for exactly these labels; case and order don't matter.").With("maxItems", 64),
				"job_name":  mcp.Untrusted("Only this exact job name.").With("maxLength", 256),
				"repo":      repoArg, "repos": reposArg,
			}),
			OutputSchema: mcp.JobDemandSchema, Call: s.toolJobDemand,
		},
		{
			Access: mcp.ReadTool,
			Name:   "recent_failures", Title: "Recent failures", Heavy: true,
			Description: "Jobs that ended in failure or timed_out, newest first; grouped by repo, workflow and job by default, with whether the same commit later passed.",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window": mcp.WindowArg("24h", allWindows...), "repo": repoArg, "repos": reposArg, "workflow": workflowArg, "machine": machineArg,
				"group": mcp.Bool("Default true."), "limit": mcp.LimitArg,
			}),
			OutputSchema: mcp.RecentFailuresSchema, Call: s.toolRecentFailures,
		},
		{
			Access: mcp.ReadTool,
			Name:   "flaky_jobs", Title: "Flaky jobs", Heavy: true,
			Description: "Jobs that both passed and failed on the same commit, ranked by such commits, with failures per machine (so 'fails only on build-3' shows).",
			InputSchema: mcp.Obj(map[string]mcp.Schema{
				"window": mcp.WindowArg("7d", "24h", "7d", "14d", "30d"), "repo": repoArg, "repos": reposArg,
				"min_commits": mcp.Int("Default 3.").With("minimum", 1, "maximum", 1000), "limit": mcp.LimitArg,
			}),
			OutputSchema: mcp.FlakyJobsSchema, Call: s.toolFlakyJobs,
		},
		{
			Access: mcp.ReadTool,
			Name:   "version_drift", Title: "Version drift",
			Description: "The server's version, protocol window and dist state, and each machine's agent version, drift and refusal.",
			InputSchema: mcp.Obj(nil), OutputSchema: mcp.VersionDriftSchema, Call: s.toolVersionDrift,
		},
	}
}

// mcpReposArg is the project filter on MCP read tools (SPEC §5.5, §7.1).
var mcpReposArg = mcp.Arr(mcp.Untrusted("Exact owner/repo.").With("maxLength", 256),
	"Watched repos (owner/repo), at most 20: only their jobs count. Instead of repo, not with it.").With("maxItems", maxFilterRepos)

// mcpRepos is the project filter for an MCP tool: repo (one exact repo, as
// before) or repos (watched repos, at most 20, same rules as the UI's
// repos=); both is an input error. nil: no filter.
func (s *Server) mcpRepos(ctx context.Context, repo string, repos []string) ([]string, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	if repo != "" {
		return nil, &mcp.ArgError{Msg: "send repo or repos, not both"}
	}
	if len(repos) > maxFilterRepos {
		return nil, &mcp.ArgError{Msg: "at most 20 repos"}
	}
	out, msg, err := s.checkProjectFilter(ctx, repos, false)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return nil, &mcp.ArgError{Msg: msg}
	}
	return out, nil
}

// cleanRepos scrubs repo names for MCP output.
func cleanRepos(repos []string) []string {
	if len(repos) == 0 {
		return nil
	}
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = mcp.Clean(r)
	}
	return out
}

func windowOr(w, def string) (string, time.Duration) {
	if w == "" {
		w = def
	}
	return w, windows[w]
}

func pctOf(n, d int) mcp.Pct {
	if d == 0 {
		return 0
	}
	return mcp.Pct(float64(n) / float64(d) * 100)
}

// lookupMachine resolves a machine reference to an id, cheaply (no samples).
func (s *Server) lookupMachine(ctx context.Context, ref string) (store.MachineRow, error) {
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return store.MachineRow{}, err
	}
	all := make([]mcpMachine, 0, len(rows))
	byID := map[string]store.MachineRow{}
	for _, r := range rows {
		all = append(all, mcpMachine{m: api.Machine{ID: r.ID, DisplayName: r.DisplayName}})
		byID[r.ID] = r
	}
	m, err := resolveMCPMachine(all, ref)
	if err != nil {
		return store.MachineRow{}, err
	}
	return byID[m.m.ID], nil
}

// ---------------------------------------------------------------------------

func (s *Server) toolListRepos(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window string   `json:"window"`
		Repos  []string `json:"repos"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, "", a.Repos)
	if err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "7d")
	now := s.Now().UTC()
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now, Repos: repos})
	if err != nil {
		return nil, 0, err
	}
	ended, err := s.Store.Waits(ctx, jobs, now.Add(-d), now, store.JobQuery{Repos: repos})
	if err != nil {
		return nil, 0, err
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return nil, 0, err
	}
	watched := store.CanonicalJobRepos(settings.WatchedRepos)
	if len(repos) > 0 {
		watched = repos
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.RepoList{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Window: window, Items: []mcp.RepoRow{}}
	for _, r := range analytics.Repos(jobs, ended, watched) {
		row := mcp.RepoRow{
			Repo: mcp.Clean(r.Repo), Runs: r.Stats.Runs, Jobs: r.Stats.Jobs, SuccessPct: mcp.PctPtr(r.Stats.SuccessPct),
			DurationP50S: mcp.Seconds(r.Stats.P50S), DurationP95S: mcp.Seconds(r.Stats.P95S),
			Minutes: int64(math.Round(r.Stats.Minutes)), QueueP95S: mcp.Seconds(r.Stats.QueueP95S),
			Workflows: []mcp.WorkflowRow{},
		}
		for i, wf := range r.Workflows {
			if i == 50 {
				break
			}
			row.Workflows = append(row.Workflows, mcp.WorkflowRow{
				Name: mcp.Clean(wf.Workflow), Jobs: wf.Stats.Jobs, SuccessPct: mcp.PctPtr(wf.Stats.SuccessPct),
				DurationP50S: mcp.Seconds(wf.Stats.P50S), DurationP95S: mcp.Seconds(wf.Stats.P95S),
			})
		}
		out.Items = append(out.Items, row)
	}
	return &out, len(out.Items), nil
}

// jobCursor encodes a keyset position (created_at, id): a position only.
func jobCursor(j store.JobRecord) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:], uint64(j.CreatedAt.Unix()))
	binary.BigEndian.PutUint64(b[8:], uint64(j.ID))
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func parseJobCursor(c string) (time.Time, int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(b) != 16 {
		return time.Time{}, 0, &mcp.ArgError{Msg: "argument 'cursor' is not a cursor this server issued"}
	}
	id := int64(binary.BigEndian.Uint64(b[8:]))
	if id <= 0 {
		return time.Time{}, 0, &mcp.ArgError{Msg: "argument 'cursor' is not a cursor this server issued"}
	}
	return store.Time(int64(binary.BigEndian.Uint64(b))), id, nil
}

func parseISO(name, v string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, &mcp.ArgError{Msg: "argument '" + name + "' must be ISO 8601, such as 2026-01-02T15:04:05Z"}
}

func (s *Server) toolListJobs(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window, Since, Until, Repo, Workflow, Name, Branch, Status, Conclusion, Machine, Cursor string
		RanOn                                                                                   string `json:"ran_on"`
		Limit                                                                                   int
		Repos                                                                                   []string
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, a.Repo, a.Repos)
	if err != nil {
		return nil, 0, err
	}
	now := s.Now().UTC()
	q := store.JobQuery{Repo: a.Repo, Repos: repos, Workflow: a.Workflow, Name: a.Name, Branch: a.Branch, Status: a.Status,
		Conclusion: a.Conclusion, RanOn: a.RanOn, To: now, LetGo: true}
	at := s.mcpNow()
	out := mcp.JobList{AsOf: mcp.Time(at), Items: []mcp.JobListRow{}}
	if a.Since != "" {
		since, err := parseISO("since", a.Since)
		if err != nil {
			return nil, 0, err
		}
		q.From = since
		if a.Until != "" {
			if q.To, err = parseISO("until", a.Until); err != nil {
				return nil, 0, err
			}
		}
		if q.From.Before(now.Add(-mcpJobRetention)) || !q.From.Before(q.To) {
			return nil, 0, mcp.Errorf("since must be within the last 30 days and before until; jobs are kept 30 days")
		}
	} else {
		if a.Until != "" {
			return nil, 0, &mcp.ArgError{Msg: "argument 'until' needs since"}
		}
		var d time.Duration
		out.Window, d = windowOr(a.Window, "24h")
		q.From = now.Add(-d)
	}
	if a.Machine != "" {
		m, err := s.lookupMachine(ctx, a.Machine)
		if err != nil {
			return nil, 0, err
		}
		q.Machine = m.ID
	}
	if a.Cursor != "" {
		var err error
		if q.CursorTime, q.CursorID, err = parseJobCursor(a.Cursor); err != nil {
			return nil, 0, err
		}
	}
	limit := cmp.Or(a.Limit, mcpDefaultLimit)
	q.Limit = limit + 1
	status, err := s.Store.JobGitHubStatus(ctx) // before the jobs (mcpOpenJobs)
	if err != nil {
		return nil, 0, err
	}
	out.JobsFrozenSince, out.OpenJobs = status.JobsFrozenSince(), mcpOpenJobs(status, s.Now(), q.To)
	if err := s.addBusyWithoutJob(ctx, &out.OpenJobs); err != nil {
		return nil, 0, err
	}
	records, err := s.Store.QueryJobs(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	out.Since, out.Until = mcp.Time(q.From), mcp.Time(q.To)
	// Resume[i] continues at Items[i], so a page over 64 KiB can be cut
	// short with the right next_cursor (JobList.Cut).
	out.Resume = []string{""}
	size := 0
	for i, r := range records {
		if i == limit {
			out.NextCursor = jobCursor(records[i-1])
			break
		}
		if i > 0 {
			out.Resume = append(out.Resume, jobCursor(records[i-1]))
		}
		row := mcp.JobListRow{JobRow: jobRow(r.Job, at)}
		row.ForkPR = r.ForkPR
		if store.JobNotStarted(r.Status) && !r.LabelsUnread {
			row.Labels, row.MoreLabels = listedLabels(r.Labels)
		}
		out.Items = append(out.Items, row)
		// A result has its rows twice. Once they can't fit, the page is cut
		// whatever follows: leave the rest out, as each cut encodes the page
		// again and 100 jobs with long labels are megabytes.
		b, err := json.Marshal(row)
		if err != nil {
			return nil, 0, err
		}
		if size += len(b); size > mcp.MaxResult/2 && i+1 < len(records) {
			out.NextCursor = jobCursor(r)
			break
		}
	}
	return &out, len(out.Items), nil
}

// listedLabels is a job's labels as get_job gives them, and how many
// different ones that leaves out (over the cap, or with nothing to show).
// Labels that are the same once cleaned are one label.
// Empty means that the job names none: when none of its labels can be shown,
// labels is nil.
func listedLabels(in []string) (labels []string, more int) {
	labels = cleanLabels(in)
	if len(in) == 0 {
		labels = []string{}
	}
	asked := map[string]bool{}
	for _, l := range in {
		asked[cmp.Or(mcp.Clean(l), l)] = true // nothing left of it: it counts as it came
	}
	return labels, len(asked) - len(labels)
}

func (s *Server) toolGetJob(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		JobID int64 `json:"job_id"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{ID: a.JobID, Limit: 1, IncludeCopies: true})
	if err != nil {
		return nil, 0, err
	}
	if len(records) == 0 {
		return nil, 0, mcp.Errorf("unknown job %d; call list_jobs", a.JobID)
	}
	j := records[0]
	at := s.mcpNow()
	row := jobRow(j.Job, at)
	row.ForkPR = j.ForkPR
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.JobDetail{
		JobsFrozenSince: frozen,
		AsOf:            mcp.Time(at), Job: row, RunID: j.RunID, RunAttempt: j.RunAttempt,
		Event: mcp.Clean(j.Event), HeadSHA: cleanSHA(j.HeadSHA), Labels: cleanLabels(j.Labels), RunnerGroup: mcp.Clean(j.RunnerGroup),
	}
	usage, err := s.Store.JobUsage(ctx, []int64{j.ID})
	if err != nil {
		return nil, 0, err
	}
	if u, ok := usage[j.ID]; ok {
		out.Usage = mcpJobUsage(u)
	}
	if j.Status == "completed" || j.StartedAt != nil {
		p, err := s.placementFor(ctx, j)
		if err != nil {
			return nil, 0, err
		}
		out.Placement = mcpPlacement(p)
	}
	return out, 1, nil
}

func mcpPlacement(p api.Placement) *mcp.Placement {
	out := &mcp.Placement{Reason: p.Reason, Eligible: p.Eligible, Idle: p.Idle, IdleApproximate: p.IdleApproximate,
		Runner: mcp.Clean(p.Runner), QueueS: mcp.Seconds(p.QueueS)}
	if p.MachineID != "" {
		out.Machine = &mcp.MachineRef{ID: p.MachineID, Name: mcp.Clean(p.Machine)}
	}
	return out
}

func (s *Server) toolGetRouting(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct{ Repo, Workflow, Job string }
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repo := strings.ToLower(a.Repo)
	if !validRepo(repo) {
		return nil, 0, &mcp.ArgError{Msg: "argument 'repo' must be owner/repo, as list_repos shows it"}
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return nil, 0, err
	}
	if !store.JobWatched(settings.WatchedRepos, repo) {
		return nil, 0, mcp.Errorf("repo is not watched; call list_repos")
	}
	r, err := s.routingFor(ctx, repo, a.Workflow, a.Job)
	if err != nil {
		return nil, 0, err
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.Routing{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Repo: mcp.Clean(r.Repo), Items: []mcp.RoutingJob{}, LabelsUnknown: mcpLabelsUnknown(r.LabelsUnknown)}
	if p := r.RunnerList; p != nil {
		out.RunnerList = &mcp.RunnerListProblem{CheckedAt: mcp.Time(p.CheckedAt), HTTPStatus: p.HTTPStatus}
	}
	for _, it := range r.Items {
		row := mcp.RoutingJob{Workflow: mcp.Clean(it.Workflow), Job: mcp.Clean(it.Job), Labels: nonNil(cleanLabels(it.Labels)), Hosted: it.Hosted,
			EligibleRunners: it.EligibleRunners, PossibleRunners: it.PossibleRunners, PossibleLabelsUnknown: it.PossibleLabelsUnknown, UnplacedEligible: it.UnplacedEligible,
			Machines: []mcp.RoutingMachine{}, Rules: []string{}}
		for _, m := range it.Machines {
			rm := mcp.RoutingMachine{Machine: mcp.MachineRef{ID: m.MachineID, Name: mcp.Clean(m.Machine)}, EligibleRunners: m.EligibleRunners,
				PossibleRunners: m.PossibleRunners, PossibleLabelsUnknown: m.PossibleLabelsUnknown, Reason: m.Reason, MissingLabels: cleanLabels(m.MissingLabels)}
			if m.OfflineSince != nil {
				t := mcp.Time(*m.OfflineSince)
				rm.OfflineSince = &t
			}
			row.Machines = append(row.Machines, rm)
		}
		out.Items = append(out.Items, row)
	}
	return &out, len(out.Items), nil
}

// cleanSHA keeps a commit SHA only when it is hex.
func cleanSHA(s string) string {
	if len(s) > 64 || strings.Trim(strings.ToLower(s), "0123456789abcdef") != "" {
		return ""
	}
	return s
}

// ---------------------------------------------------------------------------

func queueStats(waits []store.Wait) mcp.QueueStats {
	var p analytics.Population
	p.AddWaits(waits)
	qs := p.Queues
	out := mcp.QueueStats{N: len(qs), CancelledWaiting: mcp.CancelledWaiting(p.Cancelled)}
	if len(qs) == 0 {
		return out
	}
	out.P50S, out.P95S, out.P99S = mcp.Seconds(analytics.Percentile(qs, .5)), mcp.Seconds(analytics.Percentile(qs, .95)), mcp.Seconds(analytics.Percentile(qs, .99))
	over, overPct := analytics.Over5m(qs)
	out.Over5m, out.Over5mPct = over, mcp.PctPtr(overPct)
	m := slices.Max(qs)
	out.MaxS = mcp.Seconds(&m)
	return out
}

func (s *Server) toolQueueTimes(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window, Repo, Workflow string
		GroupBy                string `json:"group_by"`
		Repos                  []string
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, a.Repo, a.Repos)
	if err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "24h")
	a.GroupBy = cmp.Or(a.GroupBy, "none")
	now := s.Now().UTC()
	q := store.JobQuery{From: now.Add(-2 * d), To: now, Repo: a.Repo, Repos: repos, Workflow: a.Workflow}
	records, err := s.Store.QueryJobs(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	waits, err := s.Store.Waits(ctx, records, q.From, q.To, q)
	if err != nil {
		return nil, 0, err
	}
	var cur, prev []store.Wait
	groups := map[string][]store.Wait{}
	for _, w := range waits {
		if w.Ended.Unix() < now.Add(-d).Unix() { // whole seconds, as the Overview's window
			prev = append(prev, w)
			continue
		}
		cur = append(cur, w)
		r := w.Job
		var key string
		switch a.GroupBy {
		case "labels":
			key = strings.Join(cleanLabels(r.Labels), ",")
		case "repo":
			key = mcp.Clean(r.Repo)
		case "machine":
			key = cmp.Or(r.MachineID, r.RanOn, "unknown")
			if r.NeverStarted() {
				key = "not_started"
			}
		case "hour":
			key = w.Ended.UTC().Format("15")
		default:
			continue
		}
		groups[key] = append(groups[key], w)
	}
	out := mcp.QueueTimes{AsOf: mcp.Time(s.mcpNow()), Window: window, GroupBy: a.GroupBy,
		Overall: queueStats(cur), Previous: queueStats(prev), Groups: []mcp.QueueGroup{}}
	for k, w := range groups {
		st := queueStats(w)
		out.Groups = append(out.Groups, mcp.QueueGroup{Key: k, N: st.N, P50S: st.P50S, P95S: st.P95S, P99S: st.P99S, MaxS: st.MaxS, Over5m: st.Over5m, Over5mPct: st.Over5mPct, CancelledWaiting: st.CancelledWaiting})
	}
	slices.SortFunc(out.Groups, func(x, y mcp.QueueGroup) int { return cmp.Or(cmp.Compare(y.N, x.N), cmp.Compare(x.Key, y.Key)) })
	if len(out.Groups) > mcpMaxLimit {
		out.Groups = out.Groups[:mcpMaxLimit]
	}
	// Over every queued job, not a page: a busy queue must not hide its
	// oldest stalled job (Codex review of #139). With repos, only theirs,
	// as on the dashboard's Jobs and Overview (Codex review of #163).
	status, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return nil, 0, err
	}
	out.JobsFrozenSince, out.OpenJobs = status.JobsFrozenSince(), mcpOpenJobs(status, s.Now(), s.Now())
	if err := s.addBusyWithoutJob(ctx, &out.OpenJobs); err != nil {
		return nil, 0, err
	}
	queued, err := s.Store.QueuedSummary(ctx, openJobsFrom(now, status), a.Repo, a.Workflow, repos...)
	if err != nil {
		return nil, 0, err
	}
	out.QueuedNow, out.QueuedEarlierRead = queued.Jobs, mcpEarlierRead(queued.EarlierRead)
	if queued.Jobs > 0 {
		q, err := s.queue(ctx, now, status, repos...)
		if err != nil {
			return nil, 0, err
		}
		var longest *routing.Job // that the last read of the queue saw
		for i, j := range q.Ready {
			if !j.Unseen && (a.Repo == "" || strings.EqualFold(a.Repo, j.Repo)) && (a.Workflow == "" || a.Workflow == q.workflow[j.ID]) &&
				(longest == nil || j.CreatedAt.Before(longest.CreatedAt)) {
				longest = &q.Ready[i]
			}
		}
		if longest != nil {
			out.LongestWaitS, out.LongestJob = longestWait([]routing.Job{*longest}, openJobsAt(now, status)), &longest.ID
		}
	}
	return &out, len(out.Groups), nil
}

func (s *Server) toolBenchmarks(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct{ Repo, Workflow, Window string }
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "30d")
	now := s.Now().UTC()
	// The same jobs as the dashboard's benchmarks, outside providers included.
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now})
	if err != nil {
		return nil, 0, err
	}
	b := analytics.Benchmarks(jobs, window, strings.ToLower(a.Repo), a.Workflow)
	names := map[string]string{}
	for _, m := range b.Machines {
		name := m.DisplayName
		if m.ProviderName != "" && m.ProviderName != m.DisplayName {
			name = m.ProviderName + " · " + m.DisplayName
		}
		names[m.ID] = mcp.Clean(name)
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.Benchmarks{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Window: window, Repo: mcp.Clean(b.Repo), Workflow: mcp.Clean(b.Workflow), Rows: []mcp.BenchRow{}}
	for _, r := range b.Rows {
		row := mcp.BenchRow{Job: mcp.Clean(r.Job), Cells: []mcp.BenchCell{}}
		for _, m := range b.Machines {
			c, ok := r.Cells[m.ID]
			if !ok {
				continue
			}
			row.Cells = append(row.Cells, mcp.BenchCell{
				// An external id carries runner names and runs-on labels,
				// which anyone who registers a runner or edits a workflow
				// controls, so it is cleaned like the name.
				Machine: mcp.MachineRef{ID: mcp.Clean(m.ID), Name: names[m.ID]}, N: c.N,
				P50S: int64(math.Round(c.P50S)), P90S: int64(math.Round(c.P90S)),
				SuccessPct: mcp.PctPtr(c.SuccessPct), Ratio: mcp.DecPtr(c.Ratio), Fastest: r.Fastest == m.ID,
			})
		}
		out.Rows = append(out.Rows, row)
		if len(out.Rows) == mcpMaxLimit {
			break
		}
	}
	return &out, len(out.Rows), nil
}

// knownPool is a pool name safe to return: the pools come from the OS a
// machine reports, which is only length-checked, so anything else is
// "other" (Codex review of #139).
func knownPool(name string) string {
	switch name {
	case "fleet", "darwin", "linux", "windows":
		return name
	}
	return "other"
}

func pool(p api.CapacityPool) mcp.Pool {
	return mcp.Pool{
		Name: knownPool(p.Name), Machines: p.Machines, MachinesDraining: p.MachinesDraining,
		MergesPerDayObserved: mcp.Dec(p.MergesPerDayObserved), RunnerMinutesPerMerge: mcp.DecPtr(p.RunnerMinutesPerMerge),
		RunnerMinutesPerDayUsed: mcp.Dec(p.RunnerMinutesPerDay), RunnerMinutesPerDayAvailable: mcp.Dec(p.RunnerMinutesAvailable),
		LoadPct: mcp.PctPtr(p.LoadPct), HeadroomMergesPerDay: mcp.DecPtr(p.HeadroomMergesPerDay),
		UtilizationPct: mcp.PctPtr(p.UtilizationPct), PeakHourUtilizationPct: mcp.PctPtr(p.PeakHourUtilizationPct),
		RunnersNoAgent: p.RunnersNoAgent, BusyNoAgent: p.BusyNoAgent,
	}
}

// mcpCapacityFleetWide names capacity's fleet-wide fields as the MCP result
// spells them, leaving out those it doesn't carry (jobs_started); queue rows
// aren't in it either, so every field but project is fleet-wide.
func mcpCapacityFleetWide(names []string) []string {
	var out []string
	for _, n := range names {
		switch n {
		case "merges_per_day_target":
			n = "target_merges_per_day"
		case "jobs_started":
			continue
		}
		out = append(out, n)
	}
	return out
}

// busiestSlot is the hour-of-week cell with the most jobs started, the
// earliest on a tie; nil when no cell has any.
func busiestSlot(d *api.JobDemand) *mcp.DemandSlot {
	var out *mcp.DemandSlot
	for day, hours := range d.HourOfWeek {
		for hour, v := range hours {
			if v != nil && *v > 0 && (out == nil || mcp.Dec(*v) > out.Jobs) {
				out = &mcp.DemandSlot{Weekday: [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}[day], Hour: hour, Jobs: mcp.Dec(*v)}
			}
		}
	}
	return out
}

// hintCode maps a capacity hint (fixed sentences in internal/analytics) to a
// fixed code and its pool.
func hintCode(text string) mcp.HintCode {
	poolName := ""
	if rest, ok := strings.CutPrefix(text, "The "); ok {
		if name, _, ok := strings.Cut(rest, " pool "); ok {
			poolName = knownPool(name)
		}
	}
	switch {
	case strings.Contains(text, "70% estimated load"):
		return mcp.HintCode{Code: mcp.HintLoadOver70, Pool: poolName}
	case strings.Contains(text, "85% utilization"):
		return mcp.HintCode{Code: mcp.HintPeakOver85, Pool: poolName}
	case strings.Contains(text, "only one machine"):
		return mcp.HintCode{Code: mcp.HintSingleMachine, Pool: poolName}
	case strings.Contains(text, "p95 queue time"):
		return mcp.HintCode{Code: mcp.HintQueueOver120}
	case strings.Contains(text, "wall time"):
		return mcp.HintCode{Code: mcp.HintWallOver600}
	case strings.Contains(text, "GitHub-hosted or unclassified"):
		return mcp.HintCode{Code: mcp.HintOutsideFleet}
	case strings.Contains(text, "your runners without an agent"):
		return mcp.HintCode{Code: mcp.HintOwnNoAgent}
	}
	return mcp.HintCode{Code: mcp.HintUnknown}
}

func (s *Server) toolCapacity(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window string   `json:"window"`
		Target *float64 `json:"target_merges_per_day"`
		Repos  []string `json:"repos"`
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, "", a.Repos)
	if err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "7d")
	eff, ed := sampleSpan(window, d)
	c, err := s.computeCapacity(ctx, eff, ed, a.Target, true, repos...)
	if err != nil {
		return nil, 0, err
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.Capacity{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Window: window, EffectiveWindow: c.EffectiveWindow, TargetMergesPerDay: mcp.Dec(c.MergesPerDayTarget),
		Fleet: pool(c.Fleet), Pools: []mcp.Pool{}, WallWorkflow: mcp.Clean(c.WallWorkflow), WallP95S: mcp.Seconds(c.WallP95S),
		Hints: []mcp.HintCode{}, Repos: cleanRepos(c.Repos), FleetWide: mcpCapacityFleetWide(c.FleetWide),
		NoAgentRead: mcpNoAgent(c.NoAgentRead)}
	if p := c.Project; p != nil {
		out.Project = &mcp.CapacityProject{MergesPerDayObserved: mcp.Dec(p.MergesPerDayObserved), RunnerMinutesPerMerge: mcp.DecPtr(p.RunnerMinutesPerMerge),
			RunnerMinutesPerDayUsed: mcp.Dec(p.RunnerMinutesPerDay), RunnerMinutesSharePct: mcp.PctPtr(p.SharePct), LoadPts: mcp.DecPtr(p.LoadPts)}
	}
	if d := c.Demand; d != nil {
		out.Demand = &mcp.CapacityDemand{Jobs: d.Jobs,
			JobsPerHourP50: mcp.DecPtr(d.PerHour.P50), JobsPerHourP90: mcp.DecPtr(d.PerHour.P90), JobsPerHourMax: d.PerHour.Max, BusiestSlot: busiestSlot(d),
			ConcurrencyP50: mcp.DecPtr(d.Concurrency.P50), ConcurrencyP99: mcp.DecPtr(d.Concurrency.P99), ConcurrencyMax: d.Concurrency.Max,
			DurationP50S: mcp.Seconds(d.Duration.P50S), DurationP90S: mcp.Seconds(d.Duration.P90S), DurationP99S: mcp.Seconds(d.Duration.P99S)}
	}
	for _, p := range c.Pools {
		out.Pools = append(out.Pools, pool(p))
	}
	for _, h := range c.Hints {
		out.Hints = append(out.Hints, hintCode(h.Text))
	}
	return out, len(out.Pools), nil
}

// ---------------------------------------------------------------------------

func (s *Server) toolRecentFailures(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window, Repo, Workflow, Machine string
		Group                           *bool
		Limit                           int
		Repos                           []string
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, a.Repo, a.Repos)
	if err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "24h")
	limit := cmp.Or(a.Limit, mcpDefaultLimit)
	now := s.Now().UTC()
	q := store.JobQuery{From: now.Add(-d), To: now, Repo: a.Repo, Repos: repos, Workflow: a.Workflow}
	if a.Machine != "" {
		m, err := s.lookupMachine(ctx, a.Machine)
		if err != nil {
			return nil, 0, err
		}
		q.Machine = m.ID
	}
	var failed []store.JobRecord
	for _, c := range []string{"failure", "timed_out"} {
		q.Conclusion = c
		rs, err := s.Store.QueryJobs(ctx, q)
		if err != nil {
			return nil, 0, err
		}
		failed = append(failed, rs...)
	}
	slices.SortFunc(failed, func(x, y store.JobRecord) int {
		return cmp.Or(y.CreatedAt.Compare(x.CreatedAt), cmp.Compare(y.ID, x.ID))
	})
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	at := s.mcpNow()
	out := mcp.RecentFailures{JobsFrozenSince: frozen, AsOf: mcp.Time(at), Window: window}
	if a.Group != nil && !*a.Group {
		out.Items = []mcp.JobRow{}
		for _, r := range failed[:min(limit, len(failed))] {
			row := jobRow(r.Job, at)
			row.ForkPR = r.ForkPR
			out.Items = append(out.Items, row)
		}
		return &out, len(out.Items), nil
	}
	// Passes of the same commit after a failure: a re-run that went green.
	q.Conclusion, q.Machine = "success", ""
	passed, err := s.Store.QueryJobs(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	type key struct{ repo, wf, name string }
	lastPass := map[key]map[string]time.Time{}
	for _, p := range passed {
		k := key{p.Repo, p.Workflow, p.Name}
		if lastPass[k] == nil {
			lastPass[k] = map[string]time.Time{}
		}
		if p.CreatedAt.After(lastPass[k][p.HeadSHA]) {
			lastPass[k][p.HeadSHA] = p.CreatedAt
		}
	}
	idx := map[key]int{}
	out.Groups = []mcp.FailureGroup{}
	for _, f := range failed {
		k := key{f.Repo, f.Workflow, f.Name}
		i, seen := idx[k]
		if !seen {
			if len(out.Groups) == limit {
				continue
			}
			i = len(out.Groups)
			idx[k] = i
			out.Groups = append(out.Groups, mcp.FailureGroup{
				Repo: mcp.Clean(f.Repo), Workflow: mcp.Clean(f.Workflow), Name: mcp.Clean(f.Name),
				LastAt: mcp.Time(f.CreatedAt), URL: jobURL(f.Repo, f.RunID, f.ID), JobID: f.ID,
				Machines: []mcp.MachineRef{}, Branches: []string{},
			})
		}
		g := &out.Groups[i]
		g.Count++
		g.ForkPR = g.ForkPR || f.ForkPR
		if f.MachineID != "" && !slices.ContainsFunc(g.Machines, func(m mcp.MachineRef) bool { return m.ID == f.MachineID }) && len(g.Machines) < 20 {
			g.Machines = append(g.Machines, mcp.MachineRef{ID: f.MachineID, Name: mcp.Clean(f.MachineName)})
		}
		if b := mcp.Clean(f.Branch); b != "" && !slices.Contains(g.Branches, b) && len(g.Branches) < 20 {
			g.Branches = append(g.Branches, b)
		}
		if t, ok := lastPass[k][f.HeadSHA]; ok && f.HeadSHA != "" && t.After(f.CreatedAt) {
			g.PassedOnRerun = true
		}
	}
	return &out, len(out.Groups), nil
}

func (s *Server) toolFlakyJobs(ctx context.Context, raw json.RawMessage) (any, int, error) {
	var a struct {
		Window, Repo string
		MinCommits   int `json:"min_commits"`
		Limit        int
		Repos        []string
	}
	if err := decodeArgs(raw, &a); err != nil {
		return nil, 0, err
	}
	repos, err := s.mcpRepos(ctx, a.Repo, a.Repos)
	if err != nil {
		return nil, 0, err
	}
	window, d := windowOr(a.Window, "7d")
	minCommits := cmp.Or(a.MinCommits, 3)
	limit := cmp.Or(a.Limit, mcpDefaultLimit)
	now := s.Now().UTC()
	records, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-d), To: now, Repo: a.Repo, Repos: repos, Status: "completed"})
	if err != nil {
		return nil, 0, err
	}
	type key struct{ repo, wf, name string }
	type commit struct {
		pass, fail bool
		last       time.Time
	}
	type agg struct {
		commits   map[string]*commit
		runs, bad int
		byMachine map[string]int
		names     map[string]string
	}
	groups := map[key]*agg{}
	for _, r := range records {
		failed := r.Conclusion == "failure" || r.Conclusion == "timed_out"
		if (r.Conclusion != "success" && !failed) || r.HeadSHA == "" {
			continue
		}
		k := key{r.Repo, r.Workflow, r.Name}
		g := groups[k]
		if g == nil {
			g = &agg{commits: map[string]*commit{}, byMachine: map[string]int{}, names: map[string]string{}}
			groups[k] = g
		}
		c := g.commits[r.HeadSHA]
		if c == nil {
			c = &commit{}
			g.commits[r.HeadSHA] = c
		}
		g.runs++
		if failed {
			c.fail = true
			g.bad++
			if r.MachineID != "" {
				g.byMachine[r.MachineID]++
				g.names[r.MachineID] = r.MachineName
			}
		} else {
			c.pass = true
		}
		if r.CreatedAt.After(c.last) {
			c.last = r.CreatedAt
		}
	}
	frozen, err := s.jobsFrozenSince(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.FlakyJobs{JobsFrozenSince: frozen, AsOf: mcp.Time(s.mcpNow()), Window: window, Items: []mcp.FlakyRow{}}
	for k, g := range groups {
		if len(g.commits) < minCommits {
			continue
		}
		row := mcp.FlakyRow{Repo: mcp.Clean(k.repo), Workflow: mcp.Clean(k.wf), Name: mcp.Clean(k.name),
			Commits: len(g.commits), FailurePct: pctOf(g.bad, g.runs), ByMachine: []mcp.MachineFailures{}}
		var lastFlip time.Time
		for _, c := range g.commits {
			if c.pass && c.fail {
				row.Flips++
				if c.last.After(lastFlip) {
					lastFlip = c.last
				}
			}
		}
		if row.Flips == 0 {
			continue
		}
		row.FlipPct = pctOf(row.Flips, row.Commits)
		row.LastFlipAt = mcp.TimePtr(&lastFlip)
		for id, n := range g.byMachine {
			row.ByMachine = append(row.ByMachine, mcp.MachineFailures{Machine: mcp.MachineRef{ID: id, Name: mcp.Clean(g.names[id])}, Failures: n})
		}
		slices.SortFunc(row.ByMachine, func(x, y mcp.MachineFailures) int {
			return cmp.Or(cmp.Compare(y.Failures, x.Failures), cmp.Compare(x.Machine.ID, y.Machine.ID))
		})
		out.Items = append(out.Items, row)
	}
	slices.SortFunc(out.Items, func(x, y mcp.FlakyRow) int {
		return cmp.Or(cmp.Compare(y.Flips, x.Flips), cmp.Compare(y.FlipPct, x.FlipPct),
			cmp.Compare(x.Repo, y.Repo), cmp.Compare(x.Workflow, y.Workflow), cmp.Compare(x.Name, y.Name))
	})
	out.Items = out.Items[:min(limit, len(out.Items))]
	return &out, len(out.Items), nil
}

// ---------------------------------------------------------------------------

func (s *Server) toolVersionDrift(ctx context.Context, raw json.RawMessage) (any, int, error) {
	rel := s.release()
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, 0, err
	}
	out := mcp.VersionDrift{AsOf: mcp.Time(s.mcpNow()), Agents: []mcp.AgentRow{},
		Server: mcp.ServerRelease{Version: rel.Version, ProtocolVersion: rel.ProtocolVersion, ProtocolMin: rel.ProtocolMin, Dist: rel.Dist}}
	behind, behindWindows := false, false
	for _, r := range rows {
		info := s.agentInfo(r)
		row := mcp.AgentRow{Machine: mcp.MachineRef{ID: r.ID, Name: mcp.Clean(r.DisplayName)},
			Version: mcp.Clean(info.Version), Protocol: info.ProtocolVersion, Drift: info.Drift}
		if info.Rejected != nil {
			row.Rejected = info.Rejected.Reason
		}
		needsUpgrade := info.Drift == api.DriftBehind || info.Rejected != nil
		behind = behind || needsUpgrade
		behindWindows = behindWindows || (needsUpgrade && strings.EqualFold(r.Host.OS, "windows"))
		out.Agents = append(out.Agents, row)
	}
	// Never a download piped into a shell: the agent's own upgrade command,
	// which verifies what it fetches, run on the machine by a person.
	if behind && rel.Dist == api.DistCurrent && safeForQuotes(s.Cfg.PublicURL) {
		// A result never holds an IP address: a dashboard addressed by IP
		// is named by placeholder (the agent knows the address it uses).
		dash := s.Cfg.PublicURL
		if u, err := url.Parse(dash); err != nil || net.ParseIP(u.Hostname()) != nil {
			dash = "<dashboard-url>"
		}
		out.Upgrade = "On each machine that is behind, run: agentsmith upgrade --server " + dash
		if behindWindows {
			out.Upgrade += " (on Windows, from an elevated PowerShell)"
		}
	}
	// Agents needing action first, so a cut to 64 KiB keeps them.
	needs := func(a mcp.AgentRow) int {
		if a.Rejected != "" || a.Drift == api.DriftBehind {
			return 0
		}
		if a.Drift != api.DriftCurrent {
			return 1
		}
		return 2
	}
	slices.SortStableFunc(out.Agents, func(x, y mcp.AgentRow) int { return cmp.Compare(needs(x), needs(y)) })
	return &out, len(out.Agents), nil
}
