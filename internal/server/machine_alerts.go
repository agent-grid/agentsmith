package server

// Machine pressure (SPEC.md §6 "Machine pressure", #188): a machine whose
// disk is full, which has been short of memory for a while, or whose
// jobs got slow is a problem in its own right, not only a reason jobs
// wait. One computation feeds the Overview's attention rows, the Machines
// rows and MCP what_needs_attention, so they always agree. Disk reuses
// #195's threshold (attnDiskWarn), and so does memory where the agent reports
// neither stalls nor a pressure level (pressureMemPct, pressureSwapBytes).

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/analytics"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	// memory_pressure is sustained: every sample of a trailing run is short of
	// memory (memEvidence), at least this many samples spanning at least
	// memPressureSustain. Critical once it has lasted memPressureCrit.
	memPressureSustain    = 10 * time.Minute
	memPressureMinSamples = 3
	memPressureCrit       = time.Hour
	// Tasks waited for memory in this share of the last memStallWindow.
	memStallPct    = 10.0
	memStallWindow = time.Minute
	// A sample without stalls or a level is unknown, not calm, when an earlier
	// one this close had them: the first after an agent start has none.
	memUnknownWindow = 10 * time.Minute

	// jobs_slow: p50 duration of the jobs that ran on the machine in the
	// last slowWindow, against the slowBaseline before it, both with at
	// least slowMinJobs jobs; flagged above slowFactor×.
	slowWindow   = 6 * time.Hour
	slowBaseline = 7 * 24 * time.Hour
	slowFactor   = 2.0
	slowMinJobs  = 10
)

// memEvidence is what says that a sample is short of memory: the stalls of the
// minute up to it (Linux) or the pressure level (macOS). Without either, as
// from an older agent and Windows, memory full with swap in use must do. Swap in
// use alone is history: it stays after the shortage is over.
type memEvidence struct {
	stallPct *float64
	level    *int
}

// memEvidenceAt reads samples[i]. One sample's stalls jump about, so a single
// quiet one within a minute neither ends nor starts a run. known is false for a
// sample that lacks the evidence its machine gave shortly before.
func memEvidenceAt(samples []store.UtilSample, i int) (e memEvidence, known bool) {
	s := samples[i]
	if s.MemStallPct == nil && s.MemLevel == nil {
		for i--; i >= 0 && s.T-samples[i].T <= int64(memUnknownWindow/time.Second); i-- {
			if samples[i].MemStallPct != nil || samples[i].MemLevel != nil {
				return memEvidence{}, false
			}
		}
		return memEvidence{}, true
	}
	if s.MemStallPct == nil {
		return memEvidence{level: s.MemLevel}, true
	}
	sum, n := 0.0, 0
	for ; i >= 0 && s.T-samples[i].T < int64(memStallWindow/time.Second); i-- {
		if v := samples[i].MemStallPct; v != nil {
			sum, n = sum+*v, n+1
		}
	}
	return memEvidence{stallPct: new(sum / float64(n))}, true
}

func (e memEvidence) underPressure(memTotal, memUsed, swap uint64) bool {
	switch {
	case e.stallPct != nil:
		return *e.stallPct >= memStallPct
	case e.level != nil:
		return *e.level >= api.MemLevelWarn
	}
	return memTotal > 0 && float64(memUsed)/float64(memTotal)*100 >= pressureMemPct && swap >= pressureSwapBytes
}

// memShort says whether the last sample that can be judged is short of memory:
// the alert's evidence and its age limit, but not for how long (SPEC.md §7
// "Waiting jobs"). samples go back memUnknownWindow from the last one.
func memShort(memTotal uint64, samples []store.UtilSample, now time.Time) bool {
	for i := len(samples) - 1; i >= 0; i-- {
		if e, known := memEvidenceAt(samples, i); known {
			return now.Sub(store.Time(samples[i].T)) < attnOfflineAfter && e.underPressure(memTotal, samples[i].MemUsed, samples[i].SwapUsed)
		}
	}
	return false
}

// memJudged: a fresh sample says whether the machine is short of memory.
func memJudged(memTotal uint64, samples []store.UtilSample, now time.Time) bool {
	for i := len(samples) - 1; i >= 0 && now.Sub(store.Time(samples[i].T)) < attnOfflineAfter; i-- {
		if e, known := memEvidenceAt(samples, i); known {
			return e.stallPct != nil || e.level != nil || memTotal > 0
		}
	}
	return false
}

// memPressureRun is the trailing run of samples under memory pressure: when it
// began, the index of the sample it ends with, and whether it is sustained.
// Unknown samples neither end nor extend it.
func memPressureRun(memTotal uint64, samples []store.UtilSample) (since time.Time, last int, sustained bool) {
	n := 0
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		e, known := memEvidenceAt(samples, i)
		if !known {
			continue
		}
		if !e.underPressure(memTotal, s.MemUsed, s.SwapUsed) {
			break
		}
		if n == 0 {
			last = i
		}
		since, n = store.Time(s.T), n+1
	}
	return since, last, n >= memPressureMinSamples && store.Time(samples[last].T).Sub(since) >= memPressureSustain
}

// slowJobs compares one machine's recent job p50 with its own baseline,
// from GitHub's job durations (never agent samples; which machine a job
// counts against comes from runner identities the agents report, so a
// forged heartbeat can only move jobs onto its own machine or leave them
// unattributed). ok is false when
// either side has too few jobs.
func slowJobs(jobs []store.JobRecord, now time.Time) (p50, base *float64, n, nb int, ok bool) {
	var recent, before []float64
	for _, j := range jobs {
		if j.DurationS == nil || j.Status != "completed" {
			continue
		}
		switch {
		case !j.CreatedAt.Before(now.Add(-slowWindow)):
			recent = append(recent, *j.DurationS)
		case !j.CreatedAt.Before(now.Add(-slowWindow - slowBaseline)):
			before = append(before, *j.DurationS)
		}
	}
	n, nb = len(recent), len(before)
	if n < slowMinJobs || nb < slowMinJobs {
		return nil, nil, n, nb, false
	}
	return analytics.Percentile(recent, .5), analytics.Percentile(before, .5), n, nb, true
}

// machineAlerts evaluates every live machine, worst first. diskUnknown
// lists machines with no disk reading (for MCP's checked list).
// computeMachineAlerts builds the alerts; machineAlerts (steps.go) serves
// a request's repeat call from its memo.
func (s *Server) computeMachineAlerts(ctx context.Context, now time.Time) (alerts []api.MachineAlert, diskUnknown []string, err error) {
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, nil, err
	}
	fleetJobs, err := s.Store.QueryJobs(ctx, store.JobQuery{From: now.Add(-slowWindow - slowBaseline), To: now, RanOn: api.RanOnFleet})
	if err != nil {
		return nil, nil, err
	}
	byMachine := map[string][]store.JobRecord{}
	for _, j := range fleetJobs {
		if j.MachineID != "" {
			byMachine[j.MachineID] = append(byMachine[j.MachineID], j)
		}
	}
	alerts = []api.MachineAlert{}
	for _, m := range rows {
		base := api.MachineAlert{MachineID: m.ID, Machine: m.DisplayName}
		latest, err := s.Store.LatestSample(ctx, m.ID)
		if err != nil {
			return nil, nil, err
		}
		samples, err := s.utilSamples(ctx, m.ID, now.Add(-attnDiskSinceLookbck), now)
		if err != nil {
			return nil, nil, err
		}
		// Disk and memory only from a fresh sample (the machine_offline
		// threshold): an offline machine shows only its offline row, and a
		// stale reading never counts up.
		fresh := latest != nil && now.Sub(latest.T) < attnOfflineAfter
		var lastAt *time.Time
		if latest != nil {
			t := latest.T
			lastAt = &t
		}
		// disk_full: the fullest disk of the latest reading, warn at 90%,
		// critical at 95%.
		d, ok := fullestDisk(latest)
		if !ok {
			diskUnknown = append(diskUnknown, m.ID)
		} else if len(latest.Disks) == 0 && d.pct < attnDiskWarn {
			// The agent gives no list while a disk doesn't answer. The one that was
			// full may still be.
			before, err := s.Store.LastDisks(ctx, m.ID)
			if err != nil {
				return nil, nil, err
			}
			b, had := fullestDisk(&api.Sample{Disks: before})
			ok = !had || b.pct < attnDiskWarn
		}
		if !ok || !fresh {
			unjudged(ctx, api.AlertDiskFull, m.ID)
		} else if d.pct >= attnDiskWarn {
			since := diskFullSince(samples)
			if !d.home {
				if since, err = s.Store.MountFullSince(ctx, m.ID, d.mount, attnDiskWarn, now.Add(-attnDiskSinceLookbck), now); err != nil {
					return nil, nil, err
				}
			}
			a := base
			a.Kind, a.Severity, a.DiskPct, a.DiskFree, a.DiskMount, a.Since, a.LastAt, a.Hint = api.AlertDiskFull, "warning", &d.pct, &d.free, d.mount, since, lastAt, api.HintDiskFull
			if d.pct >= attnDiskCrit {
				a.Severity = "critical"
			}
			alerts = append(alerts, a)
		}
		if !memJudged(m.Host.MemTotal, samples, now) {
			unjudged(ctx, api.AlertMemoryPressure, m.ID)
		}
		// memory_pressure: short of memory, sustained. It rests on the last
		// sample that could be judged, which must be fresh too.
		if since, i, ok := memPressureRun(m.Host.MemTotal, samples); ok && now.Sub(store.Time(samples[i].T)) < attnOfflineAfter {
			last := samples[i]
			at := store.Time(last.T)
			var mem *float64
			if m.Host.MemTotal > 0 {
				mem = new(min(100, float64(last.MemUsed)/float64(m.Host.MemTotal)*100))
			}
			a := base
			e, _ := memEvidenceAt(samples, i)
			a.MemStallPct, a.MemLevel = e.stallPct, e.level
			a.Kind, a.Severity, a.Since, a.LastAt, a.MemPct, a.SwapUsed, a.Hint = api.AlertMemoryPressure, "warning", &since, &at, mem, &last.SwapUsed, api.HintMemoryPressure
			if at.Sub(since) >= memPressureCrit {
				a.Severity = "critical"
			}
			alerts = append(alerts, a)
		} else if memShort(m.Host.MemTotal, samples, now) { // after a day of silence the run begins anew
			stillShows(ctx, api.AlertMemoryPressure, m.ID)
		}
		// jobs_slow: GitHub job durations on this machine.
		if p50, b, n, nb, ok := slowJobs(byMachine[m.ID], now); ok && *b > 0 && *p50 > slowFactor**b {
			f := *p50 / *b
			a := base
			a.Kind, a.Severity, a.P50S, a.BaselineP50S, a.Jobs, a.BaselineJobs, a.Factor, a.Hint = api.AlertJobsSlow, "warning", p50, b, n, nb, &f, api.HintJobsSlow
			alerts = append(alerts, a)
		}
	}
	slices.SortStableFunc(alerts, func(a, b api.MachineAlert) int {
		return cmp.Or(cmp.Compare(alertRank(a.Severity), alertRank(b.Severity)), cmp.Compare(a.Machine, b.Machine), cmp.Compare(a.Kind, b.Kind))
	})
	return alerts, diskUnknown, nil
}

func alertRank(sev string) int {
	if sev == "critical" {
		return 0
	}
	return 1
}

// alertsFor is one machine's alerts.
func alertsFor(all []api.MachineAlert, id string) []api.MachineAlert {
	var out []api.MachineAlert
	for _, a := range all {
		if a.MachineID == id {
			out = append(out, a)
		}
	}
	return out
}
