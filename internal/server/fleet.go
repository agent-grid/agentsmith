package server

// Fleet half of the server (issue #1): routes, janitor, machines endpoints.
// Auth lives in auth.go, the browser boundary in middleware.go, the agent API
// in agentapi.go, settings and join tokens in settings.go, the installer and
// UI in static.go.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	janitorEvery = time.Hour
	utilWindow   = 24 * time.Hour
	firstSampleS = 10.0 // the first sample in a window counts this many seconds
	maxSampleGap = 30.0 // a sample counts the gap to the previous one, capped
)

type fleetState struct {
	logins *loginLimiter
}

func (s *Server) initFleet() error {
	s.fleet = &fleetState{logins: newLoginLimiter()}
	s.dist = newDistState()
	// Runner-spec tokens from earlier versions may be multi-use and partly
	// used, which uses_left cannot show: drop every one without the tag.
	deleted, err := s.Store.DeleteRunnerJoinTokensNotIssuedUnder(context.Background(), runnerJoinPolicy)
	if err != nil {
		return err
	}
	if deleted > 0 {
		s.Log.Warn("removed runner join tokens issued before the single-use, one-hour limit", "count", deleted)
	}
	m := s.mux

	m.HandleFunc("GET /healthz", s.handleHealthz)
	m.HandleFunc("GET /install.sh", s.handleInstallScript)
	m.HandleFunc("GET /install.ps1", s.handleInstallScript)
	m.HandleFunc("GET /dl/manifest.json", s.handleManifest)
	m.HandleFunc("GET /dl/{name}", s.handleDownload)
	m.HandleFunc("/", s.handleUI) // embedded UI; JSON 404 for unknown /api/ paths

	m.HandleFunc("POST /api/agent/v1/enroll", s.handleEnroll)
	m.HandleFunc("POST /api/agent/v1/heartbeat", s.handleHeartbeat)
	m.HandleFunc("GET /api/agent/v1/info", s.handleInfo)
	m.HandleFunc("GET /api/agent/v1/credential", s.handleCredential)

	m.HandleFunc("POST /api/ui/login", s.handleLogin)
	m.HandleFunc("POST /api/ui/logout", s.requireSession(s.handleLogout))
	m.HandleFunc("GET /api/ui/me", s.requireSession(s.handleMe))
	m.HandleFunc("GET /api/ui/runner-labels", s.requireSession(s.handleRunnerLabels))
	m.HandleFunc("GET /api/ui/machines", s.requireSession(s.handleMachines))
	m.HandleFunc("GET /api/ui/machines/{id}", s.requireSession(s.handleMachineDetail))
	m.HandleFunc("PATCH /api/ui/machines/{id}", s.requireSession(s.handleMachinePatch))
	m.HandleFunc("POST /api/ui/machines/{id}/revoke", s.requireSession(s.handleMachineRevoke))
	m.HandleFunc("PUT /api/ui/machines/{id}/drain", s.requireSession(s.handleDrainPut))
	m.HandleFunc("DELETE /api/ui/machines/{id}/drain", s.requireSession(s.handleDrainDelete))
	m.HandleFunc("POST /api/ui/machines/{id}/stop-mark", s.requireSession(s.handleStopMark))
	m.HandleFunc("DELETE /api/ui/machines/{id}/stop-mark", s.requireSession(s.handleStopMark))
	m.HandleFunc("GET /api/ui/costs", s.requireSession(s.handleCosts))
	m.HandleFunc("GET /api/ui/cloud-costs", s.requireSession(s.handleCloudCosts))
	m.HandleFunc("PUT /api/ui/cloud-costs", s.requireSession(s.handleCloudCostsPut))
	m.HandleFunc("GET /api/ui/settings", s.requireSession(s.handleSettingsGet))
	m.HandleFunc("PUT /api/ui/settings", s.requireSession(s.handleSettingsPut))
	m.HandleFunc("PATCH /api/ui/settings", s.requireSession(s.handleSettingsPatch))
	m.HandleFunc("PUT /api/ui/settings/github-token", s.requireSession(s.handleGitHubTokenPut))
	m.HandleFunc("DELETE /api/ui/settings/github-token", s.requireSession(s.handleGitHubTokenDelete))
	m.HandleFunc("POST /api/ui/join-tokens", s.requireSession(s.handleJoinTokenCreate))
	m.HandleFunc("GET /api/ui/join-tokens/{id}", s.requireSession(s.handleJoinTokenGet))
	m.HandleFunc("DELETE /api/ui/join-tokens/{id}", s.requireSession(s.handleJoinTokenRevoke))
	m.HandleFunc("GET /api/ui/release", s.requireSession(s.handleRelease))
	return s.initDevUI()
}

// startFleet runs the janitor once now and then hourly until ctx ends.
func (s *Server) startFleet(ctx context.Context) {
	s.startDevUI(ctx)
	if rows, err := s.Store.ListMachines(ctx); err == nil {
		s.logOutOfWindow(rows)
	}
	s.goBackground(func() { s.keepStopMarks(ctx) })
	s.goBackground(func() { s.rollMachineHours(ctx) })
	s.goBackground(func() {
		t := time.NewTicker(janitorEvery)
		defer t.Stop()
		for {
			s.runJanitor(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})
}

func (s *Server) runJanitor(ctx context.Context) {
	now := s.Now()
	res, err := s.Store.Janitor(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Error("janitor failed", "err", err)
		}
		return
	}
	s.fleet.logins.sweep(now)
	if s.mcp != nil {
		s.mcp.limits.Sweep(now)
	}
	s.Log.Debug("janitor", "samples", res.Samples, "queue_samples", res.QueueSamples, "job_usage", res.JobUsage, "sessions", res.Sessions, "join_tokens", res.JoinTokens)
}

// utilization is Σ busy·dt ÷ Σ online·dt over samples with known counts, as
// a percentage; dt is the gap to the previous counted sample capped at 30 s,
// and the first counts 10 s. nil when no runner was online.
func utilization(samples []store.UtilSample) *float64 {
	var busy, online float64
	var prev int64
	first := true
	for _, sm := range samples {
		if sm.Online == nil || sm.Busy == nil {
			continue
		}
		dt := firstSampleS
		if !first {
			dt = min(float64(sm.T-prev), maxSampleGap)
		}
		first, prev = false, sm.T
		busy += float64(*sm.Busy) * dt
		online += float64(*sm.Online) * dt
	}
	if online <= 0 {
		return nil
	}
	v := busy / online * 100
	return &v
}

// sparks holds a machine's hourly sparklines (api.Machine.SparkT and the
// three series aligned with it).
type sparks struct {
	T              []time.Time
	CPU, Mem, Disk []float64
}

// hourlySparks averages the samples per clock hour in one pass, oldest first;
// hours without samples are left out. Memory is a percentage of memTotal, so
// it is empty when memTotal is unknown (0). Disk is used ÷ total per sample;
// it is empty when any sample lacks a disk total, so the series stay aligned
// and free of nulls.
func hourlySparks(samples []store.UtilSample, memTotal uint64) sparks {
	out := sparks{T: []time.Time{}, CPU: []float64{}, Mem: []float64{}, Disk: []float64{}}
	diskOK := true
	var hour int64 = -1
	var cpu, mem, disk float64
	var n int
	flush := func() {
		if n == 0 {
			return
		}
		k := float64(n)
		out.T = append(out.T, time.Unix(hour*3600, 0).UTC())
		out.CPU = append(out.CPU, cpu/k)
		out.Mem = append(out.Mem, mem/k)
		out.Disk = append(out.Disk, disk/k)
		cpu, mem, disk, n = 0, 0, 0, 0
	}
	for _, sm := range samples {
		if h := sm.T / 3600; h != hour {
			flush()
			hour = h
		}
		cpu += sm.CPUPct
		if memTotal > 0 {
			mem += min(100, float64(sm.MemUsed)/float64(memTotal)*100)
		}
		if sm.DiskTotal > 0 {
			disk += min(100, float64(sm.DiskUsed)/float64(sm.DiskTotal)*100)
		} else {
			diskOK = false
		}
		n++
	}
	flush()
	if memTotal == 0 {
		out.Mem = []float64{}
	}
	if !diskOK {
		out.Disk = []float64{}
	}
	return out
}

// online is the one rule for "current" (store.MachineRow.Current): a recent
// accepted heartbeat and no refusal at or after it.
func (s *Server) online(m store.MachineRow, now time.Time) bool {
	return m.Current(now)
}

// buildMachine assembles api.Machine from a row and its runner counts.
func (s *Server) buildMachine(ctx context.Context, m store.MachineRow, rc store.RunnerCounts, now time.Time) (api.Machine, error) {
	out := api.Machine{
		ID: m.ID, DisplayName: m.DisplayName, Host: m.Host, CreatedAt: m.CreatedAt,
		LastSeenAt: m.LastSeenAt, Status: api.MachineOffline,
		Agent: s.agentInfo(m),
	}
	on := s.online(m, now)
	out.Runners.Total = rc.Total
	if on {
		out.Runners.Online, out.Runners.Busy = rc.Listener, rc.Busy
		out.Status = api.MachineOnline
		if rc.Busy > 0 {
			out.Status = api.MachineBusy
		}
	}
	// A machine marked stopped holds all its runners; otherwise those whose
	// own service is stopped on purpose are held, and the rest are offline.
	if out.Stopped = m.StopMark(now); out.Stopped != nil {
		out.Runners.MachineStopped = rc.Total
	} else {
		out.Runners.Stopped = rc.Stopped
	}
	out.Runners.Offline = out.Runners.Total - out.Runners.Online - out.Runners.Stopped - out.Runners.MachineStopped
	latest, err := s.Store.LatestSample(ctx, m.ID)
	if err != nil {
		return out, err
	}
	out.Latest = latest
	samples, err := s.Store.UtilSamples(ctx, m.ID, now.Add(-utilWindow), now)
	if err != nil {
		return out, err
	}
	intervals, err := s.Store.DrainIntervals(ctx, now.Add(-utilWindow), now)
	if err != nil {
		return out, err
	}
	mine := intervals[:0]
	for _, iv := range intervals {
		if iv.MachineID == m.ID {
			mine = append(mine, iv)
		}
	}
	// Time inside a drain interval is left out (SPEC.md §6).
	out.UtilizationPct = analytics.MachineUtilizationIn(samples, mine, now.Add(-utilWindow), now)
	if out.Drain, out.Returning, err = drainView(ctx, s.Store, m.ID, on, now); err != nil {
		return out, err
	}
	// A drain that holds comes before a stop mark, as in the runner filter's
	// counts (api.RunnerLabelCounts): one reason per runner.
	if drainHolds(out.Drain) && out.Runners.MachineStopped > 0 {
		out.Runners.MachineStopped, out.Runners.Stopped = 0, rc.Stopped
		out.Runners.Offline = out.Runners.Total - out.Runners.Online - out.Runners.Stopped
	}
	if out.Pause, err = s.Store.MachinePause(ctx, m.ID); err != nil {
		return out, err
	}
	if !on && out.Pause.State != api.PauseNotReported {
		// Nobody knows how things are now, whatever the last look showed.
		out.Pause.State, out.Pause.Reason = api.PauseUnknown, api.PauseOld
	}
	sp := hourlySparks(samples, m.Host.MemTotal)
	out.SparkT, out.CPUSpark, out.MemSpark, out.DiskSpark = sp.T, sp.CPU, sp.Mem, sp.Disk
	return out, nil
}

// handleMachines: GET /api/ui/machines.
func (s *Server) handleMachines(w http.ResponseWriter, r *http.Request) {
	ctx, done := s.withSteps(r.Context(), "machines")
	defer done()
	now := s.Now()
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	counts, err := s.Store.RunnerCountsByMachine(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	repos, ok := s.projectFilter(w, r)
	if !ok {
		return
	}
	// no_agent=1 (the Machines page) asks for the runners without an agent too.
	// Only they follow the runner filter: every machine is listed anyway.
	noAgent := r.URL.Query().Get("no_agent") == "1"
	var filter runnerFilter
	if noAgent {
		if filter, ok = parseRunnerFilter(w, r); !ok {
			return
		}
	}
	var serving map[string]bool
	if len(repos) > 0 {
		// "Ran a job" looks back 24 h, the window of the page's utilization.
		serving, err = s.Store.MachinesServing(ctx, repos, now.Add(-24*time.Hour))
		if err != nil {
			s.internalError(w, r, err)
			return
		}
	}
	// Honest capacity per machine (SPEC.md §7 "Waiting jobs"): reserved
	// runners, and idle ones that can take none of the jobs waiting now.
	step(ctx, "machine_rows")
	wait, err := s.waitingPicture(ctx, now, repos...)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	step(ctx, "waiting")
	if serving != nil {
		addServing(serving, wait.machines, repos)
	}
	// Pressure and slow jobs per row (SPEC.md §6 "Machine pressure").
	alerts, _, err := s.machineAlerts(ctx, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	step(ctx, "machine_alerts")
	consent, err := s.consentData(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	step(ctx, "consent")
	out := api.MachineList{List: api.List[api.Machine]{Items: []api.Machine{}}}
	if noAgent {
		out.NoAgent = wait.listing.named(repos, filter, wait.now.Stale)
	}
	for _, m := range rows {
		mm, err := s.buildMachine(ctx, m, counts[m.ID], now)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if serving != nil {
			serves := serving[m.ID]
			mm.ServesFilter = &serves
		}
		mm.RunnerOrders = consent.of(m, wait)
		if mm.Status != api.MachineOffline {
			mm.Runners.Reserved, mm.IdleCantTake, mm.ReservedLabels = wait.machRes[m.ID], wait.machine[m.ID], wait.machLbl[m.ID]
			mm.Waiting = wait.machWait[m.ID]
		}
		mm.Alerts = alertsFor(alerts, m.ID)
		out.Items = append(out.Items, mm)
	}
	writeJSON(w, http.StatusOK, out)
}

// addServing adds to serving the machines with a runner able to serve one of
// repos by where GitHub has it registered: a repo runner of it, or an org
// runner whose group is verified to allow it.
func addServing(serving map[string]bool, machines []routeMachine, repos []string) {
	for _, m := range machines {
		for _, r := range m.runners {
			serving[m.row.ID] = serving[m.row.ID] || slices.ContainsFunc(repos, func(repo string) bool {
				able, _ := routing.Access(r.scope, r.repos, repo)
				return able
			})
		}
	}
}

// machineOr404 loads one machine with its counts, or writes a 404.
func (s *Server) machineOr404(w http.ResponseWriter, r *http.Request) (api.Machine, bool) {
	m, _, ok := s.machineAndFleet(w, r)
	return m, ok
}

// machineAndFleet is machineOr404 with the fleet its picture was read from.
func (s *Server) machineAndFleet(w http.ResponseWriter, r *http.Request) (api.Machine, []routeMachine, bool) {
	ctx, now := r.Context(), s.Now()
	row, err := s.Store.GetMachine(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return api.Machine{}, nil, false
	}
	if err != nil {
		s.internalError(w, r, err)
		return api.Machine{}, nil, false
	}
	counts, err := s.Store.RunnerCountsByMachine(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return api.Machine{}, nil, false
	}
	m, err := s.buildMachine(ctx, row, counts[row.ID], now)
	if err != nil {
		s.internalError(w, r, err)
		return api.Machine{}, nil, false
	}
	step(ctx, "machine")
	consent, err := s.consentData(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return api.Machine{}, nil, false
	}
	step(ctx, "consent")
	// The same suggestion as the Overview and Machines (fleet-wide: no
	// project filter on a machine page).
	wait, err := s.waitingPicture(ctx, now)
	if err != nil {
		s.internalError(w, r, err)
		return api.Machine{}, nil, false
	}
	step(ctx, "waiting")
	m.RunnerOrders = consent.of(row, wait)
	return m, wait.machines, true
}

// handleMachineDetail: GET /api/ui/machines/{id}?window= (default 24h).
func (s *Server) handleMachineDetail(w http.ResponseWriter, r *http.Request) {
	win, d, ok := parseWindow(w, r, "24h")
	if !ok {
		return
	}
	ctx, done := s.withSteps(r.Context(), "machine "+win)
	defer done()
	r = r.WithContext(ctx)
	m, fleet, ok := s.machineAndFleet(w, r)
	if !ok {
		return
	}
	// ctx is the request's, with its step timer.
	now := s.Now()
	from := now.Add(-d)
	series, err := s.Store.SeriesBuckets(ctx, m.ID, from, bucketFor(d), m.Host.MemTotal)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	runners, err := s.Store.ListRunners(ctx, m.ID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	describeRunners(runners, m.ID, fleet)
	step(ctx, "machine_runners")
	recent, stats, err := s.machineJobHistory(ctx, m.ID, from, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	step(ctx, "machine_jobs")
	timing, err := s.recentMachineTiming(ctx, m.ID, now)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.MachineDetail{
		MachineTiming: timing,
		Machine:       m, Window: win, Series: series, RunnerList: runners,
		RecentJobs: recent, JobStats: stats,
	})
}

// handleMachinePatch: PATCH /api/ui/machines/{id} body MachinePatch.
func (s *Server) handleMachinePatch(w http.ResponseWriter, r *http.Request) {
	var p api.MachinePatch
	if !readObject(w, r, &p, maxJSONBody) {
		return
	}
	name := strings.TrimSpace(p.DisplayName)
	if name == "" || len(name) > maxString {
		badRequest(w, "display_name must be 1–%d bytes", maxString)
		return
	}
	id := r.PathValue("id")
	answered, err := s.confirmCosts(w, r, p.Password, func(passwordHash string) error {
		return s.Store.RenameMachineIf(r.Context(), id, name, passwordHash, store.DrainActor{Actor: store.ActorDashboard, IP: clientIP(r)}, func(cur store.VMCostChange) error {
			if passwordHash == "" && renameWidens(cur, id, name) {
				return errCostsConfirm
			}
			return nil
		})
	})
	if answered {
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	m, ok := s.machineOr404(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// handleMachineRevoke: POST /api/ui/machines/{id}/revoke body MachineRevoke.
// Without force the machine must be drained by the one rule, checked again
// inside the revoke transaction (409 otherwise). Never rate-limited.
func (s *Server) handleMachineRevoke(w http.ResponseWriter, r *http.Request) {
	var req api.MachineRevoke
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	id := r.PathValue("id")
	err := s.Store.Revoke(r.Context(), id, s.Now(), store.RevokeOptions{Force: req.Force,
		DrainActor: store.DrainActor{Actor: store.ActorDashboard, IP: clientIP(r)}})
	switch {
	case errors.Is(err, store.ErrNotFound):
		notFound(w)
		return
	case errors.Is(err, store.ErrNotDrained):
		writeError(w, http.StatusConflict, "conflict", "This machine is not drained; drain it first, or disconnect without draining.")
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	s.endMachineOrders(r.Context(), id, api.ProvisionCancelled, "machine revoked", store.ActorDashboard)
	s.Log.Info("machine revoked", "machine_id", id, "forced", req.Force)
	w.WriteHeader(http.StatusNoContent)
}
