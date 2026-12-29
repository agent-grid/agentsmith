package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

type demoMachine struct {
	name, os, arch string
	runners        int
	online         bool
}

var demoMachines = []demoMachine{
	{"mini-1", "darwin", "arm64", 3, true},
	{"mini-2", "darwin", "arm64", 2, true},
	{"box-1", "linux", "amd64", 3, true},
	{"box-2", "linux", "amd64", 1, false},
}

var demoRepos = []string{"acme/web", "acme/api"}

func (s *Store) SeedJobDemo(ctx context.Context, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hasData bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM machines UNION ALL SELECT 1 FROM runs UNION ALL SELECT 1 FROM jobs)`).Scan(&hasData); err != nil || hasData {
		return err
	}

	start := now.Add(-7 * 24 * time.Hour)
	for _, repo := range demoRepos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repos(full_name,default_branch,first_polled_at,last_polled_at)
			VALUES (?,'main',?,?)`, repo, start.Unix(), now.Unix()); err != nil {
			return err
		}
	}
	watched, _ := json.Marshal(demoRepos)
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value_json,updated_at) VALUES (?,?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`,
		SettingWatchedRepos, string(watched), now.Unix()); err != nil {
		return err
	}
	plan := demoPlan(now)
	if err := seedDemoFleet(ctx, tx, start, now, demoBusyOf(plan, now)); err != nil {
		return err
	}
	if err := seedDemoJobs(ctx, tx, plan, now); err != nil {
		return err
	}
	for _, repo := range demoRepos {
		if err := attributeJobs(ctx, tx, "repo=?", repo, now); err != nil {
			return err
		}
	}
	if err := syncDemoBusy(ctx, tx); err != nil {
		return err
	}
	if err := demoSynced(ctx, tx, now); err != nil {
		return err
	}
	return tx.Commit()
}

const demoSampleSQL = `INSERT INTO samples(machine_id,t,cpu_pct,load1,load5,load15,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy,disks_json,` + cpuColumns + `,` + pressureColumns + `)
	VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(machine_id,t) DO NOTHING`

// demoOutage is a fleet-wide sample gap 10 h ago (45 min, a network
// outage), so the Overview runner chart shows its "no data" state.
func demoOutage(now, at time.Time) bool {
	return !at.Before(now.Add(-10*time.Hour)) && at.Before(now.Add(-10*time.Hour+45*time.Minute))
}

func seedDemoFleet(ctx context.Context, tx *sql.Tx, start, now time.Time, busy demoBusy) error {
	stmt, err := tx.PrepareContext(ctx, demoSampleSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, m := range demoMachines {
		last := now
		if !m.online {
			last = now.Add(-18 * time.Hour)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO machines(id,display_name,hostname,os,arch,cpu_model,cores,mem_total,kernel,
			uptime_s,agent_version,created_at,last_seen_at,heartbeat_received_ns,runner_snapshot_current,swap_total) VALUES (?,?,?,?,?,?,?,?,'demo',?,?,?,?,?,1,?)`,
			m.name, m.name, m.name, m.os, m.arch, "Demo CPU", 8+i*4, (16+8*i)*1<<30, int(last.Sub(start).Seconds()), api.Version, start.Unix(), last.Unix(), last.UnixNano(), demoSwapTotal(m)); err != nil {
			return err
		}
		busyNow := busy.at(i, last)
		for n := range m.runners {
			name := fmt.Sprintf("%s-runner-%d", m.name, n+1)
			scope := "acme"
			if i == 2 && n == 2 {
				name, scope = "", ""
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO runners(machine_id,root_hash,name,scope,github_runner_id,
				listener,busy,managed,labels_json,first_seen_at,last_seen_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				m.name, fmt.Sprintf("%012x", i*10+n+1), name, scope, demoRunnerID(i, n), m.online, m.online && n < busyNow, n%2 == 1,
				jobLabels([]string{"self-hosted", m.os, m.arch}), start.Unix(), last.Unix()); err != nil {
				return err
			}
		}
		if err := storeCores(ctx, tx, m.name, last.Unix(), demoCPUStats(i, demoCPU(i, last, busyNow))); err != nil {
			return err
		}
		for at := last; !at.Before(start); at = at.Add(-30 * time.Second) {
			if demoOutage(now, at) {
				continue
			}
			if err := writeDemoSample(ctx, stmt, i, at, busy.at(i, at)); err != nil {
				return err
			}
		}
	}
	return nil
}

// demoRunPlan is one demo workflow run and its jobs; machine is the demo
// machine a job ran on, -1 for jobs outside the fleet, queued, or re-run
// copies (they never ran again).
type demoRunPlan struct {
	repo string
	run  github.Run
	jobs []demoPlannedJob
}

type demoPlannedJob struct {
	job              github.Job
	attempt, machine int
}

// demoRunGap spaces demo runs by time of day (UTC): close together in the
// afternoon, far apart at night, so the demand heatmap and concurrency
// have a daily shape. demoPlan stretches the gaps to cover 7 days.
func demoRunGap(t time.Time) time.Duration {
	hours := float64(t.Hour()) + float64(t.Minute())/60
	rhythm := 0.5 + 0.5*math.Cos((hours-15)*math.Pi/12)
	return time.Duration((0.35 + 1.3*(1-rhythm)) * float64(33*time.Minute))
}

// demoPlan lays out the demo's 300 runs, newest last, ending 8 minutes
// before now; the last two are still running.
func demoPlan(now time.Time) []demoRunPlan {
	workflows := []string{"Checks", "Build", "Integration", "Release validation"}
	names := []string{"Lint", "Unit tests", "Build artifacts", "Integration tests", "Package"}
	created := make([]time.Time, 300)
	last := now.Add(-8 * time.Minute)
	at := last
	for i := 299; i >= 0; i-- {
		created[i] = at
		at = at.Add(-demoRunGap(at))
	}
	// Stretch evenly so the oldest run is just inside the 7-day window.
	scale := float64(7*24*time.Hour-time.Hour) / float64(last.Sub(created[0]))
	for i := range created {
		created[i] = last.Add(-time.Duration(float64(last.Sub(created[i])) * scale)).Truncate(time.Second)
	}
	plan := make([]demoRunPlan, 0, 300)
	for i := range 300 {
		repo := demoRepos[i%2]
		workflow := workflows[(i/2)%len(workflows)]
		event, branch := "pull_request", fmt.Sprintf("feature-%d", i%23)
		if i%7 == 0 {
			event, branch = "push", "main"
		}
		latestAttempt := 1
		if i%19 == 0 {
			latestAttempt = 2
		}
		run := github.Run{ID: int64(i + 1000), Name: workflow, Event: event, Branch: branch, SHA: fmt.Sprintf("%040x", i+1), Status: "completed",
			Conclusion: "success", Attempt: latestAttempt, Created: created[i], Updated: created[i].Add(45 * time.Minute),
			URL: fmt.Sprintf("https://github.com/%s/actions/runs/%d", repo, i+1000)}
		if i >= 298 {
			run.Status, run.Conclusion, run.Updated = "in_progress", "", now
		}
		runStarted := created[i].Add(15 * time.Second)
		run.Started = &runStarted
		p := demoRunPlan{repo: repo, run: run}
		for attempt := 1; attempt <= latestAttempt; attempt++ {
			for j, name := range names {
				id := int64(i*20 + attempt*5 + j + 4000)
				job, machine := demoJob(id, i, attempt, j, name, created[i])
				if attempt > 1 {
					// "Re-run failed jobs": GitHub copies a job that passed
					// into the new attempt with the first attempt's runner and
					// times (SPEC.md §6 "Re-run copies").
					if first, _ := demoJob(id, i, 1, j, name, created[i]); first.Conclusion == "success" && first.RunnerID != nil && first.RunnerName != "" {
						job.RunnerID, job.RunnerName, job.RunnerGroup, job.Labels = first.RunnerID, first.RunnerName, first.RunnerGroup, first.Labels
						job.Started, job.Completed, job.Conclusion = first.Started, first.Completed, first.Conclusion
						machine = -1
					}
				}
				if i >= 298 {
					machine = updateDemoLiveJob(&job, now, i, j)
				}
				if job.RunnerID == nil {
					machine = -1
				}
				job.URL = fmt.Sprintf("%s/job/%d", run.URL, id)
				p.jobs = append(p.jobs, demoPlannedJob{job: job, attempt: attempt, machine: machine})
			}
		}
		plan = append(plan, p)
	}
	return plan
}

func seedDemoJobs(ctx context.Context, tx *sql.Tx, plan []demoRunPlan, now time.Time) error {
	stmt, err := tx.PrepareContext(ctx, upsertPollJobSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range plan {
		run := p.run
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,repo,workflow_name,event,head_branch,head_sha,status,conclusion,
			run_attempt,actor,html_url,created_at,run_started_at,updated_at,jobs_synced_updated_at,jobs_synced_attempt)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, run.ID, p.repo, run.Name, run.Event, run.Branch, run.SHA, run.Status, run.Conclusion,
			run.Attempt, []string{"alice", "bob"}[run.ID%2], run.URL, run.Created.Unix(), run.Started.Unix(), run.Updated.Unix(), run.Updated.Unix(), run.Attempt); err != nil {
			return err
		}
		for _, j := range p.jobs {
			if err := upsertPollJob(ctx, stmt, p.repo, run, j.job, j.attempt, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// demoBusy is how many of machine i's runners the plan's jobs keep busy at
// t, so sampled utilization follows the demo jobs (review of #306).
type demoBusy map[int][][2]time.Time

func demoBusyOf(plan []demoRunPlan, now time.Time) demoBusy {
	out := make(demoBusy)
	for _, p := range plan {
		for _, j := range p.jobs {
			if j.machine < 0 || j.job.Started == nil {
				continue
			}
			end := now
			if j.job.Completed != nil {
				end = *j.job.Completed
			}
			out[j.machine] = append(out[j.machine], [2]time.Time{*j.job.Started, end})
		}
	}
	return out
}

func (b demoBusy) at(i int, t time.Time) int {
	n := 0
	for _, span := range b[i] {
		if !t.Before(span[0]) && t.Before(span[1]) {
			n++
		}
	}
	return min(n, demoMachines[i].runners)
}

// demoStepDurations: each job step's shortest run and its spread, so the
// demo has short checks and a 12-40 minute integration tail.
var demoStepDurations = [][2]time.Duration{
	{40 * time.Second, 2 * time.Minute},   // Lint
	{3 * time.Minute, 6 * time.Minute},    // Unit tests
	{6 * time.Minute, 8 * time.Minute},    // Build artifacts
	{12 * time.Minute, 28 * time.Minute},  // Integration tests
	{90 * time.Second, 150 * time.Second}, // Package
}

func demoJob(id int64, i, attempt, index int, name string, created time.Time) (github.Job, int) {
	machine := (i/8 + index + attempt) % len(demoMachines)
	created = created.Add(time.Duration((attempt-1)*12)*time.Minute + time.Duration(index*12)*time.Second)
	if machine == 3 && i >= 266 {
		machine = 2
	}
	runner := ((i + index*2) % demoMachines[machine].runners)
	runnerID := demoRunnerID(machine, runner)
	queue := time.Duration(6+(i*17+index*47)%169) * time.Second
	step := demoStepDurations[index]
	// Whole quarter minutes, so minute sums stay exact in floating point.
	duration := (step[0] + time.Duration((i*53+machine*41)%97)*step[1]/97).Round(15 * time.Second)
	started := created.Add(queue)
	completed := started.Add(duration)
	job := github.Job{ID: id, Attempt: attempt, Name: name, Created: created, Started: &started, Completed: &completed,
		Status: "completed", Conclusion: "success", RunnerID: &runnerID, Labels: []string{"self-hosted", demoMachines[machine].os},
		RunnerName: fmt.Sprintf("%s-runner-%d", demoMachines[machine].name, runner+1)}
	if (i+index)%13 == 0 {
		job.Conclusion = "failure"
	}
	switch id % 23 {
	case 0:
		job.RunnerID, job.RunnerName, job.RunnerGroup, job.Labels = nil, "hosted-1", "GitHub Actions", []string{"ubuntu-latest"}
	case 1:
		job.RunnerID, job.RunnerName, job.RunnerGroup = nil, "build-1", "external"
	}
	return job, machine
}

// updateDemoLiveJob makes job running or queued now; it returns the demo
// machine a running fleet job is on, -1 otherwise.
func updateDemoLiveJob(job *github.Job, now time.Time, i, j int) int {
	job.Created = now.Add(-time.Duration(120+i%7+j*23) * time.Second)
	if j >= 3 {
		job.Status, job.Conclusion, job.RunnerName, job.RunnerGroup = "queued", "", "", ""
		job.Started, job.Completed, job.RunnerID = nil, nil, nil
		return -1
	}
	started := job.Created.Add(30 * time.Second)
	job.Started, job.Completed = &started, nil
	job.Status, job.Conclusion = "in_progress", ""
	// Fleet jobs that are running get a runner of their own on an online
	// machine, so the live job list and the runners' busy flags agree.
	if job.RunnerID != nil {
		machine, runner := demoLiveRunner((i-298)*3 + j)
		runnerID := demoRunnerID(machine, runner)
		job.RunnerID = &runnerID
		job.RunnerName = fmt.Sprintf("%s-runner-%d", demoMachines[machine].name, runner+1)
		job.Labels = []string{"self-hosted", demoMachines[machine].os}
		return machine
	}
	return -1
}

// demoLiveRunner maps the k-th running demo job to a distinct runner on an
// online machine.
func demoLiveRunner(k int) (machine, runner int) {
	for i, m := range demoMachines {
		if !m.online {
			continue
		}
		if k < m.runners {
			return i, k
		}
		k -= m.runners
	}
	return 0, 0
}

// demoBusySQL marks a runner busy exactly when a running job is attributed
// to it, matching what the live job list shows.
const demoBusySQL = `UPDATE runners SET busy = listener AND EXISTS(SELECT 1 FROM jobs j
	WHERE j.status='in_progress' AND j.machine_id=runners.machine_id AND j.runner_id=runners.github_runner_id)`

// demoCurrentSampleSQL rewrites each online machine's latest sample from its
// runner rows, so "Runners now" on Machine detail, the runner rows and the
// Overview live list agree. Older samples keep their varied history.
const demoCurrentSampleSQL = `UPDATE samples SET
	runners_online=(SELECT COUNT(*) FROM runners r WHERE r.machine_id=samples.machine_id AND r.listener),
	runners_busy=(SELECT COUNT(*) FROM runners r WHERE r.machine_id=samples.machine_id AND r.busy)
	WHERE t=(SELECT MAX(s2.t) FROM samples s2 WHERE s2.machine_id=samples.machine_id)
	AND EXISTS(SELECT 1 FROM runners r WHERE r.machine_id=samples.machine_id AND r.listener)`

// syncDemoBusy derives the runner busy flags and the current samples from
// the running jobs; it runs at seed time and on every keep-alive refresh.
func syncDemoBusy(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, demoBusySQL); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, demoCurrentSampleSQL)
	return err
}

func demoRunnerID(machine, runner int) int64 { return int64(100 + machine*10 + runner) }

// demoCPU follows machine i's busy runners at t, with some jitter.
func demoCPU(i int, t time.Time, busy int) float64 {
	jitter := float64((t.Unix()/30+int64(i*7))%17) / 17
	return 8 + 62*float64(busy)/float64(demoMachines[i].runners) + jitter*20
}

// writeDemoSample writes machine i's sample at t with busy runners busy.
// demoSwapTotal: the Macs swap, box-1 has swap it does not use, and box-2
// has none configured.
func demoSwapTotal(m demoMachine) int64 {
	switch {
	case m.os == "darwin":
		return 2 << 30
	case m.name == "box-1":
		return 6 << 30
	}
	return 0
}

func writeDemoSample(ctx context.Context, stmt *sql.Stmt, i int, t time.Time, busy int) error {
	cpu := demoCPU(i, t, busy)
	home := api.DiskMount{Mount: "/", Total: 256 << 30, Used: uint64(61+i*18) << 30}
	list := []api.DiskMount{home}
	var swap int64
	if demoMachines[i].os == "darwin" {
		swap = 1288490189 // 1.2 GiB
	} else { // the Linux boxes: a data disk filling up, and no swap in use
		list = append(list, api.DiskMount{Mount: "/mnt/data", Total: 1024 << 30, Used: 942 << 30})
	}
	disks, err := disksJSON(list)
	if err != nil {
		return err
	}
	_, err = stmt.ExecContext(ctx, append([]any{demoMachines[i].name, t.Unix(), cpu, cpu / 15, cpu / 19, cpu / 22,
		(5 + uint64(i)) * 1 << 30, swap, home.Total, home.Used, demoMachines[i].runners, busy, disks}, append(cpuArgs(demoCPUStats(i, cpu)), pressureArgs(demoPressure(i, cpu))...)...)...)
	return err
}

// demoPressure follows a demo sample's CPU: stalls on Linux, levels on macOS.
func demoPressure(i int, cpu float64) *api.Pressure {
	if demoMachines[i].os == "darwin" {
		return &api.Pressure{SwapInBps: new(uint64(cpu * 4096)), SwapOutBps: new(uint64(cpu * 1024)), MemLevel: new(api.MemLevelNormal), Thermal: new(int(cpu / 80))}
	}
	return &api.Pressure{CPUSomePct: new(cpu * cpu / 250), MemSomePct: new(cpu / 90), MemFullPct: new(cpu / 200),
		IOSomePct: new(2 + cpu/12), IOFullPct: new(1 + cpu/25), SwapInBps: new(uint64(0)), SwapOutBps: new(uint64(0))}
}

// demoCPUStats spreads a demo sample's CPU over its cores: the first ones
// work hardest, and the busiest seconds are well above the average.
func demoCPUStats(i int, cpu float64) *api.CPUStats {
	c := &api.CPUStats{Seconds: 10, MaxPct: min(100, cpu*1.4+5), SaturatedPct: max(0, min(100, (cpu-55)*2)), UserPct: cpu * 0.8, SystemPct: cpu * 0.2}
	if demoMachines[i].os == "linux" {
		c.IOWaitPct, c.StealPct, c.RunQueueMax = new((100-cpu)*0.04), new(0.0), new(int(cpu/6))
	}
	cores := 8 + i*4
	for n := range cores {
		v := min(100, cpu*1.6*(1-float64(n)/float64(cores)*0.75))
		c.CoresAvg, c.CoresMax = append(c.CoresAvg, int(v)), append(c.CoresMax, int(min(100, v*1.4+5)))
	}
	return c
}

func (s *Store) RefreshJobDemo(ctx context.Context, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The refused demo agent keeps trying, as a real one would.
	if _, err := tx.ExecContext(ctx, `UPDATE machines SET rejected_last_at=? WHERE rejected_reason<>'' AND revoked_at IS NULL`, now.Unix()); err != nil {
		return err
	}
	// The demo stands in for a GitHub sync that just succeeded, so its live
	// jobs read as confirmed (SPEC.md §3.1 "Unconfirmed jobs").
	if err := demoSynced(ctx, tx, now); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, demoSampleSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()
	// Busy flags from the running jobs first, so each live sample's busy
	// count, and the CPU that follows it, match the demo jobs.
	if _, err := tx.ExecContext(ctx, demoBusySQL); err != nil {
		return err
	}
	for i, m := range demoMachines {
		if !m.online {
			continue
		}
		result, err := tx.ExecContext(ctx, "UPDATE machines SET last_seen_at=?,heartbeat_received_ns=? WHERE id=? AND revoked_at IS NULL", now.Unix(), now.UnixNano(), m.name)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		var busy int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runners WHERE machine_id=? AND busy`, m.name).Scan(&busy); err != nil {
			return err
		}
		busy = min(busy, m.runners)
		if err := writeDemoSample(ctx, stmt, i, now, busy); err != nil {
			return err
		}
		if err := storeCores(ctx, tx, m.name, now.Unix(), demoCPUStats(i, demoCPU(i, now, busy))); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runners SET last_seen_at=? WHERE machine_id=?`, now.Unix(), m.name); err != nil {
			return err
		}
	}
	if err := syncDemoBusy(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// DemoAgents are the agent versions the demo fleet reports (SPEC.md §9.1):
// one current, one behind, one unordered build and one ahead that is also
// refused as agent_too_new. Behind is empty when the server version has
// nothing older.
type DemoAgents struct{ Current, Behind, Unknown, Ahead string }

// SeedDemoAgents sets the demo machines' agent versions and protocol, and
// records the refusal of the ahead one.
func (s *Store) SeedDemoAgents(ctx context.Context, now time.Time, v DemoAgents) error {
	now = now.UTC().Truncate(time.Second)
	behind := v.Behind
	if behind == "" {
		behind = v.Unknown
	}
	for _, row := range []struct {
		id, version string
		protocol    int
	}{
		{"mini-1", v.Current, api.ProtocolVersion},
		{"mini-2", behind, api.ProtocolVersion - 1},
		{"box-1", v.Unknown, api.ProtocolVersion},
		{"box-2", v.Ahead, api.ProtocolVersion + 1},
	} {
		if _, err := s.DB.ExecContext(ctx, `UPDATE machines SET agent_version=?, protocol_version=? WHERE id=?`,
			row.version, max(row.protocol, 1), row.id); err != nil {
			return err
		}
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE machines SET rejected_reason=?, rejected_since=last_seen_at+10, rejected_last_at=?
		WHERE id='box-2'`, api.ReasonAgentTooNew, now.Unix())
	return err
}

// demoSynced marks the demo's open jobs as just read from GitHub and records
// a successful sync at now.
func demoSynced(ctx context.Context, tx *sql.Tx, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET synced_at=? WHERE status<>'completed'`, now.Unix()); err != nil {
		return err
	}
	b, err := json.Marshal(api.GitHubStatus{Configured: true, LastSuccessAt: &now})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state(key,value_json,updated_at) VALUES ('github_status',?,?)
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json,updated_at=excluded.updated_at`, string(b), now.Unix())
	return err
}
