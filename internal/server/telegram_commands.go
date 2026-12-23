package server

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

const (
	telegramMaxCIMatches  = 10
	telegramMaxAlerts     = 20
	telegramCIJobLookback = 7 * 24 * time.Hour
)

// handleTelegramCommand dispatches an authenticated, read-only Telegram bot
// command and returns an HTML-formatted reply string.
func (s *Server) handleTelegramCommand(ctx context.Context, cmd, args string) string {
	switch cmd {
	case "/status", "/fleet":
		return s.telegramStatusCommand(ctx)
	case "/machines", "/load":
		return s.telegramMachinesCommand(ctx, cmd == "/load")
	case "/runners":
		return s.telegramRunnersCommand(ctx)
	case "/ci", "/runs":
		return s.telegramCICommand(ctx, cmd == "/runs", args)
	case "/alerts":
		return s.telegramAlertsCommand(ctx)
	case "/help", "/start":
		return telegramHelpMessage()
	default:
		return fmt.Sprintf("Unknown command <code>%s</code>. Send /help for available commands.", telegram.HTMLEscape(cmd))
	}
}

func (s *Server) telegramStatusCommand(ctx context.Context) string {
	now := s.Now()
	machines, runners, err := s.Store.JobFleetCounts(ctx, now)
	if err != nil {
		s.Log.Warn("telegram /status fleet counts failed", "err", err)
		return "Unable to query fleet status right now."
	}

	active, err := s.Store.QueryJobs(ctx, store.JobQuery{
		From:       now.Add(-waitingHorizon),
		To:         now,
		ActiveOnly: true,
		Limit:      200,
	})
	if err != nil {
		s.Log.Warn("telegram /status active jobs failed", "err", err)
		return "Unable to query active jobs right now."
	}
	var running, waiting int
	for _, j := range active {
		if j.Status == "in_progress" {
			running++
		} else {
			waiting++
		}
	}

	ghSync, err := s.githubSync(ctx)
	if err != nil {
		s.Log.Warn("telegram /status github sync failed", "err", err)
		return "Unable to query GitHub sync status right now."
	}

	var b strings.Builder
	b.WriteString("<b>Fleet status</b>\n")
	fmt.Fprintf(&b, "Machines: <b>%d</b> online (<b>%d</b> busy), <b>%d</b> offline, <b>%d</b> draining (%d total)\n",
		machines.Online, machines.Busy, machines.Offline, machines.Draining, machines.Total)
	fmt.Fprintf(&b, "Runners: <b>%d</b> online (<b>%d</b> busy), <b>%d</b> offline, <b>%d</b> draining (%d total)\n",
		runners.Online, runners.Busy, runners.Offline, runners.Draining, runners.Total)
	fmt.Fprintf(&b, "Jobs: <b>%d</b> running, <b>%d</b> waiting\n", running, waiting)
	b.WriteString("GitHub: ")
	b.WriteString(formatGitHubSyncLine(ghSync, now))
	return b.String()
}

func formatGitHubSyncLine(gh api.GitHubSync, now time.Time) string {
	if !gh.Configured {
		return "not configured"
	}
	if gh.PauseReason != "" {
		line := "paused (" + telegram.HTMLEscape(gh.PauseReason) + ")"
		if gh.NextRetryAt != nil {
			line += " until " + gh.NextRetryAt.UTC().Format("15:04") + " UTC"
		}
		return line
	}
	if gh.LastError != "" {
		return "error (" + telegram.HTMLEscape(telegram.Truncate(gh.LastError, 120)) + ")"
	}
	if gh.LastSuccessAt != nil {
		age := max(0, now.Sub(*gh.LastSuccessAt))
		return fmt.Sprintf("syncing (%d watched repos, last %s ago)", gh.WatchedRepos, humanDur(age))
	}
	return fmt.Sprintf("configured (%d watched repos, pending first poll)", gh.WatchedRepos)
}

func (s *Server) telegramMachinesCommand(ctx context.Context, isLoad bool) string {
	now := s.Now()
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		s.Log.Warn("telegram /machines list failed", "err", err)
		return "Unable to query machines right now."
	}
	title := "Machines"
	if isLoad {
		title = "Machine load"
	}
	if len(rows) == 0 {
		return "<b>" + title + "</b>\nNo machines enrolled."
	}

	counts, err := s.Store.RunnerCountsByMachine(ctx)
	if err != nil {
		s.Log.Warn("telegram /machines runner counts failed", "err", err)
		return "Unable to query machine runners right now."
	}
	draining, err := s.Store.JobDrainingMachines(ctx)
	if err != nil {
		s.Log.Warn("telegram /machines draining failed", "err", err)
		return "Unable to query machine drain state right now."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b> (%d)\n", title, len(rows))
	for _, m := range rows {
		on := s.online(m, now)
		rc := counts[m.ID]
		status := machineStatusLabel(on, draining[m.ID], rc.Busy)

		onlineRunners, busyRunners := 0, 0
		if on {
			onlineRunners, busyRunners = rc.Listener, rc.Busy
		}

		latest, err := s.Store.LatestSample(ctx, m.ID)
		if err != nil {
			s.Log.Warn("telegram /machines sample failed", "machine_id", m.ID, "err", err)
			return "Unable to query machine metrics right now."
		}
		metrics := formatMachineSampleMetrics(m, latest)

		platform := ""
		if m.Host.OS != "" || m.Host.Arch != "" {
			platform = fmt.Sprintf(" (%s/%s)", telegram.HTMLEscape(m.Host.OS), telegram.HTMLEscape(m.Host.Arch))
		}
		fmt.Fprintf(&b, "• <b>%s</b>%s — <code>%s</code> | %s | runners: %d/%d online, %d busy\n",
			telegram.HTMLEscape(m.DisplayName), platform, status, metrics,
			onlineRunners, rc.Total, busyRunners)
	}
	return strings.TrimRight(b.String(), "\n")
}

func machineStatusLabel(online, draining bool, busy int) string {
	switch {
	case draining && online:
		return "draining"
	case draining:
		return "draining (offline)"
	case !online:
		return "offline"
	case busy > 0:
		return "busy"
	default:
		return "online"
	}
}

func formatMachineSampleMetrics(m store.MachineRow, latest *api.Sample) string {
	if latest == nil {
		return "no samples"
	}

	cpu := fmt.Sprintf("CPU %.0f%%", latest.CPUPct)

	load := "no load"
	if m.Host.OS != "windows" && latest.Load1 != nil && latest.Load5 != nil && latest.Load15 != nil {
		load = fmt.Sprintf("load %.2f/%.2f/%.2f", *latest.Load1, *latest.Load5, *latest.Load15)
	} else if m.Host.OS != "windows" && latest.Load1 != nil {
		load = fmt.Sprintf("load %.2f", *latest.Load1)
	}

	mem := "mem n/a"
	if m.Host.MemTotal > 0 {
		memPct := min(100, float64(latest.MemUsed)/float64(m.Host.MemTotal)*100)
		mem = fmt.Sprintf("mem %.0f%%", memPct)
	}

	disk := "disk n/a"
	if latest.DiskTotal > 0 {
		diskPct := min(100, float64(latest.DiskUsed)/float64(latest.DiskTotal)*100)
		disk = fmt.Sprintf("disk %.0f%%", diskPct)
	}

	return cpu + ", " + load + ", " + mem + ", " + disk
}

func (s *Server) telegramRunnersCommand(ctx context.Context) string {
	now := s.Now()
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		s.Log.Warn("telegram /runners list machines failed", "err", err)
		return "Unable to query runners right now."
	}

	type runnerItem struct {
		machine string
		online  bool
		r       api.Runner
	}
	var all []runnerItem
	var managedCount, observedCount, onlineCount, busyCount, failingCount int

	for _, m := range machines {
		runners, err := s.Store.ListRunners(ctx, m.ID)
		if err != nil {
			s.Log.Warn("telegram /runners list failed", "machine_id", m.ID, "err", err)
			return "Unable to query runners right now."
		}
		mOnline := s.online(m, now)
		for _, r := range runners {
			all = append(all, runnerItem{machine: m.DisplayName, online: mOnline, r: r})
			if r.Managed {
				managedCount++
			} else {
				observedCount++
			}
			if r.Failing {
				failingCount++
			}
			if mOnline && r.Listener {
				onlineCount++
				if r.Busy {
					busyCount++
				}
			}
		}
	}

	if len(all) == 0 {
		return "<b>Runners</b>\nNo runners reported."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<b>Runners</b> (%d total: %d managed, %d observed | %d online, %d busy, %d failing)\n",
		len(all), managedCount, observedCount, onlineCount, busyCount, failingCount)

	for _, item := range all {
		r := item.r
		name := r.Name
		if name == "" {
			name = r.RootHash
		}
		kind := "observed"
		if r.Managed {
			kind = "managed"
		}
		state := runnerStateLabel(item.online, r)

		fmt.Fprintf(&b, "• <b>%s</b> on %s (%s) — <code>%s</code>",
			telegram.HTMLEscape(name), telegram.HTMLEscape(item.machine), kind, state)
		if r.Scope != "" {
			b.WriteString(" | scope: ")
			b.WriteString(telegram.HTMLEscape(r.Scope))
		}
		labels := r.Labels
		if len(labels) == 0 {
			labels = r.GitHubLabels
		}
		if len(labels) > 0 {
			escaped := make([]string, 0, len(labels))
			for _, lbl := range labels {
				escaped = append(escaped, telegram.HTMLEscape(lbl))
			}
			b.WriteString(" | labels: ")
			b.WriteString(strings.Join(escaped, ", "))
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func runnerStateLabel(machineOnline bool, r api.Runner) string {
	switch {
	case r.Failing:
		return "failing"
	case !machineOnline:
		return "offline (machine offline)"
	case r.Listener && r.Busy:
		return "busy"
	case r.Listener:
		return "online"
	default:
		return "offline"
	}
}

func (s *Server) telegramCICommand(ctx context.Context, preferRuns bool, rawFilter string) string {
	now := s.Now()
	filter := strings.TrimSpace(rawFilter)
	filterLower := strings.ToLower(filter)

	activeAll, err := s.Store.QueryJobs(ctx, store.JobQuery{
		From:       now.Add(-waitingHorizon),
		To:         now,
		ActiveOnly: true,
		Limit:      200,
	})
	if err != nil {
		s.Log.Warn("telegram /ci active query failed", "err", err)
		return "Unable to query CI jobs right now."
	}

	recentAll, err := s.Store.QueryJobs(ctx, store.JobQuery{
		From:                 now.Add(-telegramCIJobLookback),
		To:                   now,
		CompletedNewestFirst: true,
		Limit:                200,
	})
	if err != nil {
		s.Log.Warn("telegram /ci recent query failed", "err", err)
		return "Unable to query recent CI jobs right now."
	}

	active := filterJobsByRepo(activeAll, filterLower, telegramMaxCIMatches)
	recent := filterJobsByRepo(recentAll, filterLower, telegramMaxCIMatches)

	title := "CI jobs"
	if preferRuns {
		title = "CI runs &amp; jobs"
	}
	if filter != "" {
		title += " (<code>" + telegram.HTMLEscape(filter) + "</code>)"
	}

	if len(active) == 0 && len(recent) == 0 {
		runs, err := s.recentCIRuns(ctx, filterLower, telegramMaxCIMatches)
		if err != nil {
			s.Log.Warn("telegram /ci runs fallback failed", "err", err)
			return "Unable to query CI runs right now."
		}
		if len(runs) == 0 {
			return "<b>" + title + "</b>\nNo active or recent CI runs or jobs found."
		}
		var b strings.Builder
		fmt.Fprintf(&b, "<b>%s</b>\n", title)
		for _, r := range runs {
			fmt.Fprintf(&b, "• %s\n", formatCIRunLine(r, now))
		}
		return strings.TrimRight(b.String(), "\n")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<b>%s</b>\n", title)
	if len(active) > 0 {
		fmt.Fprintf(&b, "<b>Active (%d)</b>\n", len(active))
		for _, j := range active {
			fmt.Fprintf(&b, "• %s\n", formatCIJobLine(j, now))
		}
	}
	if len(recent) > 0 {
		fmt.Fprintf(&b, "<b>Recent (%d)</b>\n", len(recent))
		for _, j := range recent {
			fmt.Fprintf(&b, "• %s\n", formatCIJobLine(j, now))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func filterJobsByRepo(jobs []store.JobRecord, repoSubstr string, limit int) []store.JobRecord {
	var out []store.JobRecord
	for _, j := range jobs {
		if repoSubstr != "" && !strings.Contains(strings.ToLower(j.Repo), repoSubstr) {
			continue
		}
		out = append(out, j)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func formatCIJobLine(j store.JobRecord, now time.Time) string {
	wfJob := telegram.HTMLEscape(j.Name)
	if j.Workflow != "" {
		wfJob = telegram.HTMLEscape(j.Workflow) + " / " + wfJob
	}
	branch := ""
	if j.Branch != "" {
		branch = " [" + telegram.HTMLEscape(j.Branch) + "]"
	}
	state := j.Status
	if j.Status == "completed" && j.Conclusion != "" {
		state = j.Conclusion
	}

	dur := "queued " + shortDuration(max(0, now.Sub(j.CreatedAt)))
	if j.DurationS != nil {
		dur = shortDuration(time.Duration(math.Round(*j.DurationS)) * time.Second)
	} else if j.StartedAt != nil {
		dur = shortDuration(max(0, now.Sub(*j.StartedAt)))
	}

	host := j.MachineName
	if host == "" {
		host = j.MachineID
	}
	if host == "" {
		host = j.Provider
	}
	if host == "" {
		host = "unassigned"
	}

	return fmt.Sprintf("<b>%s</b>%s — %s | <code>%s</code> | %s | %s",
		telegram.HTMLEscape(j.Repo), branch, wfJob, telegram.HTMLEscape(state), dur, telegram.HTMLEscape(host))
}

type ciRunSummary struct {
	repo       string
	workflow   string
	branch     string
	status     string
	conclusion string
	createdAt  time.Time
	startedAt  *time.Time
	updatedAt  time.Time
}

func (s *Server) recentCIRuns(ctx context.Context, repoSubstr string, limit int) ([]ciRunSummary, error) {
	query := `SELECT repo, workflow_name, head_branch, status, conclusion, created_at, run_started_at, updated_at FROM runs`
	var args []any
	if repoSubstr != "" {
		query += ` WHERE instr(lower(repo), ?) > 0`
		args = append(args, repoSubstr)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	if limit <= 0 {
		limit = telegramMaxCIMatches
	}
	args = append(args, limit)

	rows, err := s.Store.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ciRunSummary
	for rows.Next() {
		var r ciRunSummary
		var created, updated int64
		var started sql.NullInt64
		if err := rows.Scan(&r.repo, &r.workflow, &r.branch, &r.status, &r.conclusion, &created, &started, &updated); err != nil {
			return nil, err
		}
		r.createdAt = store.Time(created)
		r.updatedAt = store.Time(updated)
		r.startedAt = store.NullTime(started)
		out = append(out, r)
	}
	return out, rows.Err()
}

func formatCIRunLine(r ciRunSummary, now time.Time) string {
	wf := r.workflow
	if wf == "" {
		wf = "workflow"
	}
	branch := ""
	if r.branch != "" {
		branch = " [" + telegram.HTMLEscape(r.branch) + "]"
	}
	state := r.status
	if r.status == "completed" && r.conclusion != "" {
		state = r.conclusion
	}
	dur := shortDuration(max(0, now.Sub(r.createdAt)))
	if r.status == "completed" && r.startedAt != nil {
		dur = shortDuration(max(0, r.updatedAt.Sub(*r.startedAt)))
	} else if r.startedAt != nil {
		dur = shortDuration(max(0, now.Sub(*r.startedAt)))
	}
	return fmt.Sprintf("<b>%s</b>%s — %s | <code>%s</code> | %s",
		telegram.HTMLEscape(r.repo), branch, telegram.HTMLEscape(wf), telegram.HTMLEscape(state), dur)
}

func shortDuration(d time.Duration) string {
	secs := int(d.Round(time.Second) / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	mins := secs / 60
	remS := secs % 60
	if mins < 60 {
		if remS == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm%ds", mins, remS)
	}
	hrs := mins / 60
	remM := mins % 60
	if remM == 0 {
		return fmt.Sprintf("%dh", hrs)
	}
	return fmt.Sprintf("%dh%dm", hrs, remM)
}

func (s *Server) telegramAlertsCommand(ctx context.Context) string {
	att, err := s.attention(ctx)
	if err != nil {
		s.Log.Warn("telegram /alerts failed", "err", err)
		return "Unable to evaluate fleet alerts right now."
	}
	if len(att.Items) == 0 {
		return "<b>Alerts</b>\nNo active alerts."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<b>Alerts</b> (%d)\n", len(att.Items))
	limit := min(len(att.Items), telegramMaxAlerts)
	for i := 0; i < limit; i++ {
		it := att.Items[i]
		sev := strings.ToUpper(it.Severity)
		subject := formatAttentionSubject(it.Subject)
		if subject != "" {
			fmt.Fprintf(&b, "• <b>[%s]</b> %s — <code>%s</code>: %s\n",
				telegram.HTMLEscape(sev), subject, telegram.HTMLEscape(it.Kind), telegram.HTMLEscape(it.Summary))
		} else {
			fmt.Fprintf(&b, "• <b>[%s]</b> <code>%s</code>: %s\n",
				telegram.HTMLEscape(sev), telegram.HTMLEscape(it.Kind), telegram.HTMLEscape(it.Summary))
		}
	}
	if len(att.Items) > limit {
		fmt.Fprintf(&b, "… and %d more", len(att.Items)-limit)
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatAttentionSubject(sub mcp.Subject) string {
	var parts []string
	if sub.Machine != nil {
		if sub.Machine.Name != "" && sub.Machine.Name != sub.Machine.ID {
			parts = append(parts, telegram.HTMLEscape(sub.Machine.Name)+" ("+telegram.HTMLEscape(sub.Machine.ID)+")")
		} else if sub.Machine.ID != "" {
			parts = append(parts, telegram.HTMLEscape(sub.Machine.ID))
		}
	}
	if sub.Runner != "" {
		parts = append(parts, telegram.HTMLEscape(sub.Runner))
	}
	if sub.Repo != "" {
		parts = append(parts, telegram.HTMLEscape(sub.Repo))
	}
	if sub.Pool != "" {
		parts = append(parts, telegram.HTMLEscape(sub.Pool))
	}
	return strings.Join(parts, " / ")
}

func telegramHelpMessage() string {
	return "<b>AgentSmith bot commands</b>\n" +
		"/status (or /fleet) — fleet counts, running/waiting jobs, GitHub sync\n" +
		"/machines (or /load) — per-machine status, CPU, load, memory, disk, runners\n" +
		"/runners — managed and observed runners across machines\n" +
		"/ci [repo] (or /runs [repo]) — active and recent CI jobs\n" +
		"/alerts — active fleet and machine alerts\n" +
		"/help — show this command list"
}
