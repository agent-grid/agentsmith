package server

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

const (
	telegramFleetCheckEvery = 15 * time.Second
	ciSeenRetention         = 48 * time.Hour
	pressureAlertCooldown   = 30 * time.Minute
	maxTrackedCIEntries     = 10000
	maxTelegramFieldLen     = 120
)

type alertKey struct {
	machineID string
	kind      string
}

type runnerKey struct {
	machineID string
	rootHash  string
}

type ciRunKey struct {
	id      int64
	attempt int
}

type ciJobKey struct {
	id      int64
	attempt int
}

type ciNotifyState struct {
	started   bool
	completed bool
	seenAt    time.Time
}

type telegramEventsState struct {
	mu              sync.Mutex
	baselined       bool
	machines        map[string]bool
	lastHeartbeatAt map[string]time.Time
	pressure        map[alertKey]string
	pressureSentAt  map[alertKey]time.Time
	failingRunners  map[runnerKey]bool
	lastPollerPause string
	baselinedRepos  map[string]bool
	seenRuns        map[ciRunKey]ciNotifyState
	seenJobs        map[ciJobKey]ciNotifyState
}

func newTelegramEventsState() *telegramEventsState {
	return &telegramEventsState{
		machines:        make(map[string]bool),
		lastHeartbeatAt: make(map[string]time.Time),
		pressure:        make(map[alertKey]string),
		pressureSentAt:  make(map[alertKey]time.Time),
		failingRunners:  make(map[runnerKey]bool),
		baselinedRepos:  make(map[string]bool),
		seenRuns:        make(map[ciRunKey]ciNotifyState),
		seenJobs:        make(map[ciJobKey]ciNotifyState),
	}
}

func (s *Server) eventsState() *telegramEventsState {
	if s.tg == nil {
		return nil
	}
	return s.tg.events
}

func tgEscape(s string) string {
	return telegram.HTMLEscape(telegram.Truncate(strings.TrimSpace(s), maxTelegramFieldLen))
}

func (s *Server) jobsURL() string {
	u := strings.TrimRight(strings.TrimSpace(s.Cfg.PublicURL), "/")
	if u == "" {
		return ""
	}
	return u + "/#/jobs"
}

func (s *Server) machinesURL() string {
	u := strings.TrimRight(strings.TrimSpace(s.Cfg.PublicURL), "/")
	if u == "" {
		return ""
	}
	return u + "/#/machines"
}

func fmtTGDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	m := int(d / time.Minute)
	sec := int((d % time.Minute) / time.Second)
	if m < 60 {
		return fmt.Sprintf("%dm %02ds", m, sec)
	}
	h := m / 60
	m %= 60
	return fmt.Sprintf("%dh %02dm", h, m)
}

func telegramConfigured(tg api.TelegramSettings) bool {
	return tg.Enabled && tg.TokenSet && strings.TrimSpace(tg.ChatID) != ""
}

func telegramFleetMonitorActive(tg api.TelegramSettings) bool {
	return telegramConfigured(tg) && (tg.NotifyMachineDown || tg.NotifyMachineUp || tg.NotifyPressure)
}

func telegramAnyFleetActive(tg api.TelegramSettings) bool {
	return telegramConfigured(tg) && (tg.NotifyMachineDown || tg.NotifyMachineUp || tg.NotifyPressure || tg.NotifyRunnerFailing)
}

func (s *Server) sendTelegramMessage(ctx context.Context, tg api.TelegramSettings, enabled func(*api.TelegramSettings) bool, text string) {
	if s.tg == nil || s.Cfg.Demo || text == "" {
		return
	}
	if !telegramConfigured(tg) || !enabled(&tg) {
		return
	}
	if n := s.tg.notifierFor(s.Log); n != nil {
		n.Send(text)
	}
}

func (s *Server) sendTelegramEvent(ctx context.Context, enabled func(*api.TelegramSettings) bool, text string) {
	tg, ok := s.telegramSettingsSnapshot(ctx)
	if !ok {
		return
	}
	s.sendTelegramMessage(ctx, tg, enabled, text)
}

func (s *Server) runTelegramFleetMonitor(ctx context.Context) {
	if tg, ok := s.telegramSettingsSnapshot(ctx); ok && telegramFleetMonitorActive(tg) {
		s.baselineTelegramState(ctx)
	}
	s.checkTelegramBackupDue(ctx)
	t := time.NewTicker(telegramFleetCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.checkTelegramFleetEvents(ctx)
			s.checkTelegramBackupDue(ctx)
		}
	}
}

// baselineTelegramState seeds current machine liveness, pressure alerts,
// failing runners, and poller pause status on startup so existing state does
// not flood Telegram.
func (s *Server) baselineTelegramState(ctx context.Context) {
	ev := s.eventsState()
	if ev == nil || s.Store == nil {
		return
	}
	now := s.Now()
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return
	}
	failingRows, err := s.lookupFailingRunners(ctx)
	if err != nil {
		return
	}
	alerts, _, err := s.computeMachineAlerts(ctx, now)
	if err != nil {
		return
	}
	ghStatus, err := s.Store.JobGitHubStatus(ctx)
	if err != nil {
		return
	}

	ev.mu.Lock()
	defer ev.mu.Unlock()
	if ev.baselined {
		return
	}
	clear(ev.machines)
	clear(ev.pressure)
	clear(ev.failingRunners)
	for _, m := range machines {
		if m.LastSeenAt != nil {
			ev.machines[m.ID] = now.Sub(*m.LastSeenAt) < attnOfflineAfter
		}
	}
	for _, rk := range failingRows {
		ev.failingRunners[rk] = true
	}
	for _, a := range alerts {
		ev.pressure[alertKey{machineID: a.MachineID, kind: a.Kind}] = a.Severity
	}
	ev.lastPollerPause = ghStatus.PauseReason
	ev.baselined = true
}

// checkTelegramFleetEvents evaluates machine online/offline transitions and
// machine pressure alerts and sends edge-triggered notifications.
func (s *Server) checkTelegramFleetEvents(ctx context.Context) {
	ev := s.eventsState()
	if ev == nil || s.Store == nil {
		return
	}
	tg, ok := s.telegramSettingsSnapshot(ctx)
	if !ok || !telegramFleetMonitorActive(tg) {
		ev.mu.Lock()
		if ev.baselined {
			ev.baselined = false
			clear(ev.machines)
			clear(ev.lastHeartbeatAt)
			clear(ev.pressure)
			clear(ev.pressureSentAt)
			clear(ev.failingRunners)
		}
		ev.mu.Unlock()
		return
	}

	ev.mu.Lock()
	baselined := ev.baselined
	ev.mu.Unlock()
	if !baselined {
		s.baselineTelegramState(ctx)
		return
	}

	now := s.Now()
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return
	}
	alerts, _, err := s.computeMachineAlerts(ctx, now)
	if err != nil {
		return
	}

	var downMsgs, upMsgs, pressureMsgs []string

	ev.mu.Lock()
	activeMachines := make(map[string]bool, len(machines))
	for _, m := range machines {
		activeMachines[m.ID] = true
		if m.LastSeenAt == nil {
			continue
		}
		online := now.Sub(*m.LastSeenAt) < attnOfflineAfter
		prev, known := ev.machines[m.ID]
		// If a heartbeat arrived while we read ListMachines, do not overwrite it offline.
		if !online {
			if hbAt, hasHB := ev.lastHeartbeatAt[m.ID]; hasHB && now.Sub(hbAt) < attnOfflineAfter {
				online = true
			}
		}
		ev.machines[m.ID] = online
		if !known {
			if !online {
				downMsgs = append(downMsgs, formatMachineDown(m.DisplayName, now.Sub(*m.LastSeenAt), s.machinesURL()))
			}
			continue
		}
		if prev && !online {
			downMsgs = append(downMsgs, formatMachineDown(m.DisplayName, now.Sub(*m.LastSeenAt), s.machinesURL()))
		} else if !prev && online {
			upMsgs = append(upMsgs, formatMachineUp(m.DisplayName, s.machinesURL()))
		}
	}
	for id := range ev.machines {
		if !activeMachines[id] {
			delete(ev.machines, id)
			delete(ev.lastHeartbeatAt, id)
		}
	}

	currentPressure := make(map[alertKey]string, len(alerts))
	for _, a := range alerts {
		key := alertKey{machineID: a.MachineID, kind: a.Kind}
		currentPressure[key] = a.Severity
		prevSev, wasActive := ev.pressure[key]
		escalated := wasActive && prevSev != "critical" && a.Severity == "critical"
		if escalated {
			pressureMsgs = append(pressureMsgs, formatPressureAlert(a, s.machinesURL()))
			ev.pressureSentAt[key] = now
		} else if !wasActive {
			lastSent := ev.pressureSentAt[key]
			if lastSent.IsZero() || !now.Before(lastSent.Add(pressureAlertCooldown)) {
				pressureMsgs = append(pressureMsgs, formatPressureAlert(a, s.machinesURL()))
				ev.pressureSentAt[key] = now
			}
		}
	}
	ev.pressure = currentPressure
	ev.mu.Unlock()

	if tg.NotifyMachineDown {
		for _, msg := range downMsgs {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyMachineDown }, msg)
		}
	}
	if tg.NotifyMachineUp {
		for _, msg := range upMsgs {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyMachineUp }, msg)
		}
	}
	if tg.NotifyPressure {
		for _, msg := range pressureMsgs {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyPressure }, msg)
		}
	}
}

func (s *Server) onTelegramHeartbeat(ctx context.Context, machineID string, hb api.Heartbeat) {
	ev := s.eventsState()
	if ev == nil || s.Store == nil {
		return
	}
	tg, ok := s.telegramSettingsSnapshot(ctx)
	if !ok || !telegramAnyFleetActive(tg) {
		return
	}

	now := s.Now()
	var sendUp bool
	type failingRunner struct {
		name  string
		scope string
	}
	var failing []failingRunner

	ev.mu.Lock()
	if prev, known := ev.machines[machineID]; known && !prev {
		sendUp = tg.NotifyMachineUp
	}
	ev.machines[machineID] = true
	ev.lastHeartbeatAt[machineID] = now

	if hb.RunnersOK {
		present := make(map[runnerKey]bool, len(hb.Runners))
		for _, rs := range hb.Runners {
			if !rs.Managed {
				continue
			}
			k := runnerKey{machineID: machineID, rootHash: rs.RootHash}
			present[k] = true
			if rs.Failing {
				if !ev.failingRunners[k] {
					ev.failingRunners[k] = true
					if tg.NotifyRunnerFailing {
						name := rs.Name
						if name == "" {
							name = rs.RootHash
						}
						failing = append(failing, failingRunner{name: name, scope: rs.Scope})
					}
				}
			} else {
				delete(ev.failingRunners, k)
			}
		}
		for k := range ev.failingRunners {
			if k.machineID == machineID && !present[k] {
				delete(ev.failingRunners, k)
			}
		}
	}
	ev.mu.Unlock()

	if !sendUp && len(failing) == 0 {
		return
	}

	var displayName string
	if m, err := s.Store.GetMachine(ctx, machineID); err == nil {
		displayName = m.DisplayName
	} else {
		displayName = hb.Host.Hostname
	}
	if displayName == "" {
		displayName = machineID
	}

	if sendUp {
		s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyMachineUp }, formatMachineUp(displayName, s.machinesURL()))
	}
	for _, r := range failing {
		s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyRunnerFailing }, formatRunnerFailing(displayName, r.name, r.scope, s.machinesURL()))
	}
}

func (s *Server) notifyTelegramMachineAdded(ctx context.Context, id, name string, host api.Host, prov *api.RunnerProvision) {
	if ev := s.eventsState(); ev != nil {
		ev.mu.Lock()
		// Newly enrolled machines start without a heartbeat; first heartbeat will set online=true without firing MachineUp.
		delete(ev.machines, id)
		ev.mu.Unlock()
	}

	var b strings.Builder
	b.WriteString("<b>Machine enrolled</b>\n")
	b.WriteString("<b>")
	b.WriteString(tgEscape(name))
	b.WriteString("</b> (")
	b.WriteString(tgEscape(host.OS))
	b.WriteByte('/')
	b.WriteString(tgEscape(host.Arch))
	b.WriteByte(')')
	if prov != nil {
		count := max(prov.Count, 1)
		b.WriteString(fmt.Sprintf("\nRunners: %d × <code>%s</code>", count, tgEscape(prov.Repo)))
	}
	if u := s.machinesURL(); u != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(u))
		b.WriteString("\">View machines</a>")
	}
	s.sendTelegramEvent(ctx, func(t *api.TelegramSettings) bool { return t.NotifyMachineAdded }, b.String())
}

func (s *Server) notifyTelegramRepoAdded(ctx context.Context, repo string) {
	var b strings.Builder
	b.WriteString("<b>Repository watched</b>\n<code>")
	b.WriteString(tgEscape(strings.ToLower(strings.TrimSpace(repo))))
	b.WriteString("</code>")
	if u := s.jobsURL(); u != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(u))
		b.WriteString("\">View jobs</a>")
	}
	s.sendTelegramEvent(ctx, func(t *api.TelegramSettings) bool { return t.NotifyRepoAdded }, b.String())
}

func (s *Server) resetTelegramRepoBaseline(repo string) {
	ev := s.eventsState()
	if ev == nil {
		return
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	ev.mu.Lock()
	delete(ev.baselinedRepos, repo)
	ev.mu.Unlock()
}

func (s *Server) updateTelegramPollerPause(ctx context.Context, status api.GitHubStatus) {
	ev := s.eventsState()
	if ev == nil {
		return
	}
	var notify bool
	ev.mu.Lock()
	if status.PauseReason == "" {
		ev.lastPollerPause = ""
	} else if status.PauseReason != ev.lastPollerPause {
		ev.lastPollerPause = status.PauseReason
		notify = true
	}
	ev.mu.Unlock()

	if !notify {
		return
	}
	var b strings.Builder
	b.WriteString("<b>GitHub poller paused</b>\nReason: <code>")
	b.WriteString(tgEscape(status.PauseReason))
	b.WriteString("</code>")
	if status.NextRetryAt != nil {
		b.WriteString("\nResumes at: ")
		b.WriteString(tgEscape(status.NextRetryAt.UTC().Format(time.RFC3339)))
	}
	if status.LastError != "" {
		b.WriteString("\n")
		b.WriteString(tgEscape(status.LastError))
	}
	s.sendTelegramEvent(ctx, func(t *api.TelegramSettings) bool { return t.NotifyPollerPaused }, b.String())
}

func (s *Server) notifyTelegramRunPage(ctx context.Context, repo string, runs []github.Run) {
	ev := s.eventsState()
	if ev == nil || len(runs) == 0 {
		return
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	now := s.Now()

	type runEvent struct {
		run       github.Run
		fireStart bool
		fireEnd   bool
	}
	var events []runEvent

	ev.mu.Lock()
	baselined := ev.baselinedRepos[repo]
	for _, run := range runs {
		if run.ID <= 0 || run.Conclusion == "gone" {
			continue
		}
		key := ciRunKey{id: run.ID, attempt: max(run.Attempt, 1)}
		st := ev.seenRuns[key]
		st.seenAt = now
		var fs, fe bool
		if run.Status == "completed" {
			if !st.completed {
				st.completed = true
				fs = false
				fe = baselined
			}
		} else {
			if !st.started {
				st.started = true
				fs = baselined
			}
		}
		ev.seenRuns[key] = st
		if fs || fe {
			events = append(events, runEvent{run: run, fireStart: fs, fireEnd: fe})
		}
	}
	if len(ev.seenRuns) > maxTrackedCIEntries {
		pruneCIRuns(ev.seenRuns, now)
	}
	ev.mu.Unlock()

	if len(events) == 0 {
		return
	}
	tg, ok := s.telegramSettingsSnapshot(ctx)
	if !ok || !telegramConfigured(tg) {
		return
	}
	gran := tg.CIGranularity
	if gran == "" {
		gran = api.TelegramCIGranularityRun
	}
	if gran != api.TelegramCIGranularityRun && gran != api.TelegramCIGranularityBoth {
		return
	}
	jobsURL := s.jobsURL()
	for _, item := range events {
		if item.fireStart && tg.NotifyCIStart {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyCIStart }, formatRunStart(repo, item.run, jobsURL))
		}
		if item.fireEnd && tg.NotifyCIEnd {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyCIEnd }, formatRunEnd(repo, item.run, jobsURL))
		}
	}
}

func (s *Server) notifyTelegramRun(ctx context.Context, repo string, run github.Run) {
	s.notifyTelegramRunPage(ctx, repo, []github.Run{run})
}

func (s *Server) notifyTelegramPollJobs(ctx context.Context, repo string, run github.Run, jobs []github.Job) {
	ev := s.eventsState()
	if ev == nil || len(jobs) == 0 {
		return
	}
	repo = strings.ToLower(strings.TrimSpace(repo))
	runAttempt := max(run.Attempt, 1)
	now := s.Now()

	type jobEvent struct {
		job       github.Job
		fireStart bool
		fireEnd   bool
	}
	var events []jobEvent

	ev.mu.Lock()
	baselined := ev.baselinedRepos[repo]
	for _, job := range jobs {
		if job.ID <= 0 {
			continue
		}
		attempt := job.Attempt
		if attempt == 0 {
			attempt = runAttempt
		}
		// Skip re-run copies carried from an earlier attempt (SPEC.md §6).
		if attempt > 1 && job.Started != nil && !job.Created.IsZero() && job.Started.Before(job.Created) {
			continue
		}
		key := ciJobKey{id: job.ID, attempt: attempt}
		st := ev.seenJobs[key]
		st.seenAt = now
		var fs, fe bool
		switch {
		case job.Status == "completed":
			if !st.completed {
				st.completed = true
				if job.Conclusion != "skipped" {
					fe = baselined
				}
			}
		case !store.JobNotStarted(job.Status):
			if !st.started {
				st.started = true
				fs = baselined
			}
		}
		ev.seenJobs[key] = st
		if fs || fe {
			events = append(events, jobEvent{job: job, fireStart: fs, fireEnd: fe})
		}
	}
	if len(ev.seenJobs) > maxTrackedCIEntries {
		pruneCIJobs(ev.seenJobs, now)
	}
	ev.mu.Unlock()

	if len(events) == 0 {
		return
	}

	tg, ok := s.telegramSettingsSnapshot(ctx)
	if !ok || !telegramConfigured(tg) {
		return
	}
	gran := tg.CIGranularity
	if gran == "" {
		gran = api.TelegramCIGranularityRun
	}
	if gran != api.TelegramCIGranularityJob && gran != api.TelegramCIGranularityBoth {
		return
	}

	machinesByJob := s.lookupRunJobMachines(ctx, run.ID)
	jobsURL := s.jobsURL()
	for _, item := range events {
		machine := machinesByJob[item.job.ID]
		if item.fireStart && tg.NotifyCIStart {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyCIStart }, formatJobStart(repo, run, item.job, machine, jobsURL))
		}
		if item.fireEnd && tg.NotifyCIEnd {
			s.sendTelegramMessage(ctx, tg, func(t *api.TelegramSettings) bool { return t.NotifyCIEnd }, formatJobEnd(repo, run, item.job, machine, jobsURL))
		}
	}
}

func (s *Server) finishTelegramRepoBaseline(ctx context.Context, repo string) {
	ev := s.eventsState()
	if ev == nil || s.Store == nil {
		return
	}
	repo = strings.ToLower(strings.TrimSpace(repo))

	ev.mu.Lock()
	already := ev.baselinedRepos[repo]
	ev.mu.Unlock()
	if already {
		return
	}

	// Seed any existing runs/jobs from SQLite (e.g. when live listing returned 304 on restart).
	runs, err := s.Store.PendingPollRuns(ctx, repo)
	if err != nil {
		runs = nil
	}
	jobs, err := s.Store.QueryJobs(ctx, store.JobQuery{Repos: []string{repo}, Limit: 500})
	if err != nil {
		jobs = nil
	}
	now := s.Now()

	ev.mu.Lock()
	for _, r := range runs {
		k := ciRunKey{id: r.ID, attempt: max(r.Attempt, 1)}
		st := ev.seenRuns[k]
		st.seenAt = now
		if r.Status == "completed" {
			st.completed = true
		} else {
			st.started = true
		}
		ev.seenRuns[k] = st
	}
	for _, j := range jobs {
		k := ciJobKey{id: j.ID, attempt: max(j.RunAttempt, 1)}
		st := ev.seenJobs[k]
		st.seenAt = now
		if j.Status == "completed" {
			st.completed = true
		} else if !store.JobNotStarted(j.Status) {
			st.started = true
		}
		ev.seenJobs[k] = st
	}
	ev.baselinedRepos[repo] = true
	ev.mu.Unlock()
}

func (s *Server) lookupFailingRunners(ctx context.Context) ([]runnerKey, error) {
	if s.Store == nil || s.Store.DB == nil {
		return nil, nil
	}
	rows, err := s.Store.DB.QueryContext(ctx,
		`SELECT r.machine_id, r.root_hash FROM runners r JOIN machines m ON m.id = r.machine_id WHERE m.revoked_at IS NULL AND r.managed = 1 AND r.failing = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runnerKey
	for rows.Next() {
		var rk runnerKey
		if err := rows.Scan(&rk.machineID, &rk.rootHash); err != nil {
			return nil, err
		}
		out = append(out, rk)
	}
	return out, rows.Err()
}

func (s *Server) lookupRunJobMachines(ctx context.Context, runID int64) map[int64]string {
	out := make(map[int64]string)
	if s.Store == nil || s.Store.DB == nil {
		return out
	}
	rows, err := s.Store.DB.QueryContext(ctx,
		`SELECT j.id, COALESCE(NULLIF(m.display_name, ''), j.ran_on, '') FROM jobs j LEFT JOIN machines m ON m.id = j.machine_id WHERE j.run_id = ?`, runID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var label string
		if rows.Scan(&id, &label) == nil && label != "" {
			out[id] = label
		}
	}
	return out
}

func pruneCIRuns(m map[ciRunKey]ciNotifyState, now time.Time) {
	cutoff := now.Add(-ciSeenRetention)
	for k, v := range m {
		if v.completed && !v.seenAt.IsZero() && v.seenAt.Before(cutoff) {
			delete(m, k)
		}
	}
}

func pruneCIJobs(m map[ciJobKey]ciNotifyState, now time.Time) {
	cutoff := now.Add(-ciSeenRetention)
	for k, v := range m {
		if v.completed && !v.seenAt.IsZero() && v.seenAt.Before(cutoff) {
			delete(m, k)
		}
	}
}

func formatRunStart(repo string, run github.Run, jobsURL string) string {
	wf := run.Name
	if wf == "" {
		wf = "Workflow"
	}
	var b strings.Builder
	b.WriteString("<b>CI started</b> — <code>")
	b.WriteString(tgEscape(repo))
	b.WriteString("</code>\n")
	b.WriteString(tgEscape(wf))
	if run.Branch != "" {
		b.WriteString(" on <code>")
		b.WriteString(tgEscape(run.Branch))
		b.WriteString("</code>")
	}
	var meta []string
	if run.Event != "" {
		meta = append(meta, tgEscape(run.Event))
	}
	meta = append(meta, "#"+strconv.FormatInt(run.ID, 10))
	if run.Attempt > 1 {
		meta = append(meta, fmt.Sprintf("attempt %d", run.Attempt))
	}
	b.WriteString("\n")
	b.WriteString(strings.Join(meta, " · "))
	if jobsURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(jobsURL))
		b.WriteString("\">View jobs</a>")
	}
	return b.String()
}

func formatRunEnd(repo string, run github.Run, jobsURL string) string {
	wf := run.Name
	if wf == "" {
		wf = "Workflow"
	}
	conclusion := run.Conclusion
	if conclusion == "" {
		conclusion = run.Status
	}
	var b strings.Builder
	b.WriteString("<b>CI finished: ")
	b.WriteString(tgEscape(conclusion))
	b.WriteString("</b> — <code>")
	b.WriteString(tgEscape(repo))
	b.WriteString("</code>\n")
	b.WriteString(tgEscape(wf))
	if run.Branch != "" {
		b.WriteString(" on <code>")
		b.WriteString(tgEscape(run.Branch))
		b.WriteString("</code>")
	}
	var meta []string
	if run.Started != nil && !run.Updated.Before(*run.Started) {
		meta = append(meta, fmtTGDuration(run.Updated.Sub(*run.Started)))
	}
	meta = append(meta, "#"+strconv.FormatInt(run.ID, 10))
	if len(meta) > 0 {
		b.WriteString("\n")
		b.WriteString(strings.Join(meta, " · "))
	}
	if jobsURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(jobsURL))
		b.WriteString("\">View jobs</a>")
	}
	return b.String()
}

func formatJobStart(repo string, run github.Run, job github.Job, machine, jobsURL string) string {
	wf := job.Workflow
	if wf == "" {
		wf = run.Name
	}
	branch := job.Branch
	if branch == "" {
		branch = run.Branch
	}
	var b strings.Builder
	b.WriteString("<b>Job started</b> — <code>")
	b.WriteString(tgEscape(repo))
	b.WriteString("</code>\n")
	b.WriteString(tgEscape(job.Name))
	if wf != "" {
		b.WriteString(" (")
		b.WriteString(tgEscape(wf))
		b.WriteByte(')')
	}
	if branch != "" {
		b.WriteString(" on <code>")
		b.WriteString(tgEscape(branch))
		b.WriteString("</code>")
	}
	runner := machine
	if runner == "" {
		runner = job.RunnerName
	}
	if runner != "" {
		b.WriteString("\nRunner: <code>")
		b.WriteString(tgEscape(runner))
		b.WriteString("</code>")
	}
	if jobsURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(jobsURL))
		b.WriteString("\">View jobs</a>")
	}
	return b.String()
}

func formatJobEnd(repo string, run github.Run, job github.Job, machine, jobsURL string) string {
	conclusion := job.Conclusion
	if conclusion == "" {
		conclusion = job.Status
	}
	var b strings.Builder
	b.WriteString("<b>Job finished: ")
	b.WriteString(tgEscape(conclusion))
	b.WriteString("</b> — <code>")
	b.WriteString(tgEscape(repo))
	b.WriteString("</code>\n")
	b.WriteString(tgEscape(job.Name))

	var meta []string
	if job.Started != nil && job.Completed != nil && !job.Completed.Before(*job.Started) {
		meta = append(meta, fmtTGDuration(job.Completed.Sub(*job.Started)))
	}
	runner := machine
	if runner == "" {
		runner = job.RunnerName
	}
	if runner != "" {
		meta = append(meta, tgEscape(runner))
	}
	if len(meta) > 0 {
		b.WriteString("\n")
		b.WriteString(strings.Join(meta, " · "))
	}
	if jobsURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(jobsURL))
		b.WriteString("\">View jobs</a>")
	}
	return b.String()
}

func formatMachineDown(name string, silence time.Duration, machinesURL string) string {
	var b strings.Builder
	b.WriteString("<b>Machine offline</b>\n<b>")
	b.WriteString(tgEscape(name))
	b.WriteString("</b> has not sent a heartbeat for ")
	b.WriteString(fmtTGDuration(silence))
	if machinesURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(machinesURL))
		b.WriteString("\">View machines</a>")
	}
	return b.String()
}

func formatMachineUp(name, machinesURL string) string {
	var b strings.Builder
	b.WriteString("<b>Machine online</b>\n<b>")
	b.WriteString(tgEscape(name))
	b.WriteString("</b> is back online")
	if machinesURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(machinesURL))
		b.WriteString("\">View machines</a>")
	}
	return b.String()
}

func formatPressureAlert(a api.MachineAlert, machinesURL string) string {
	var b strings.Builder
	b.WriteString("<b>Machine pressure (")
	b.WriteString(tgEscape(a.Severity))
	b.WriteString(")</b>\n<b>")
	b.WriteString(tgEscape(a.Machine))
	b.WriteString("</b>: <code>")
	b.WriteString(tgEscape(a.Kind))
	b.WriteString("</code>")
	if a.DiskPct != nil {
		b.WriteString(fmt.Sprintf(" (%.0f%% disk used)", *a.DiskPct))
	} else if a.MemPct != nil {
		b.WriteString(fmt.Sprintf(" (%.0f%% memory used)", *a.MemPct))
	} else if a.Factor != nil {
		b.WriteString(fmt.Sprintf(" (%.1f× baseline)", *a.Factor))
	}
	if a.Hint != "" {
		b.WriteString("\n")
		b.WriteString(tgEscape(a.Hint))
	}
	if machinesURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(machinesURL))
		b.WriteString("\">View machines</a>")
	}
	return b.String()
}

func formatRunnerFailing(machineName, runnerName, scope, machinesURL string) string {
	var b strings.Builder
	b.WriteString("<b>Runner failing</b>\n<b>")
	b.WriteString(tgEscape(machineName))
	b.WriteString("</b>: <code>")
	b.WriteString(tgEscape(runnerName))
	b.WriteString("</code>")
	if scope != "" {
		b.WriteString(" (")
		b.WriteString(tgEscape(scope))
		b.WriteByte(')')
	}
	if machinesURL != "" {
		b.WriteString("\n<a href=\"")
		b.WriteString(telegram.HTMLEscape(machinesURL))
		b.WriteString("\">View machines</a>")
	}
	return b.String()
}

func (s *Server) notifyWatchedRepoChanges(ctx context.Context, before, after []string) {
	for _, r := range after {
		if !slices.Contains(before, r) {
			s.notifyTelegramRepoAdded(ctx, r)
		}
	}
	for _, r := range before {
		if !slices.Contains(after, r) {
			s.resetTelegramRepoBaseline(r)
		}
	}
}
