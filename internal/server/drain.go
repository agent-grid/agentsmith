package server

// Drain (#78, SPEC.md §3.4): the machine's drain view, its writes, and the
// one "safe to reboot" rule shared by the machine page, Overview,
// `server drain --wait` and revoke. Every one of them reads drainView, which
// reads store.DrainReady; none looks at the stored report by itself.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// drainView builds Machine.Drain (nil while serving) and Machine.Returning.
// online is the machine's "current" rule (store.MachineRow.Current).
func drainView(ctx context.Context, st *store.Store, id string, online bool, now time.Time) (*api.MachineDrain, bool, error) {
	d, err := st.MachineDrain(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if !d.Draining() {
		// An undrain the agent has not reported yet. A legacy agent never
		// reports, so it never shows as returning.
		return nil, d.Rev > 0 && d.Capable && !d.Applied(), nil
	}
	md := &api.MachineDrain{Until: d.Until, Rev: d.Rev, RequestedBy: d.RequestedBy, DrainedAt: d.DrainedAt, Runners: []api.DrainRunner{}}
	if d.RequestedAt != nil {
		md.RequestedAt = *d.RequestedAt
	}
	applied := d.Applied()
	if applied {
		md.ReportedAt = d.ReportedAt
	}
	ready, err := drainReady(ctx, st, id, d, now)
	if err != nil {
		return nil, false, err
	}
	ghBusy, err := st.GitHubJobInProgress(ctx, id)
	if err != nil {
		return nil, false, err
	}
	// Offline, a failed scan or a heartbeat whose report was not stored: the
	// state shown is the last one stored, marked stale. Never safe.
	stale := applied && (!online || d.ReportedAt == nil || d.Unreported)
	runners, err := drainRunners(ctx, st, id, d)
	if err != nil {
		return nil, false, err
	}
	md.Runners = runners
	// An observed runner is busy when either source says so: the agent's
	// scan, or GitHub (a poll can show a job the last scan missed).
	ghObserved, err := st.ObservedRunnersWithGitHubJob(ctx, id)
	if err != nil {
		return nil, false, err
	}
	for _, r := range runners {
		if !r.Managed && (r.State == api.RunnerJob || ghObserved[r.RootHash]) {
			md.ObservedJobs++
		}
	}
	if d.RequestedAt != nil {
		if md.JobsStartedSince, err = st.JobsStartedSince(ctx, id, *d.RequestedAt); err != nil {
			return nil, false, err
		}
	}

	switch {
	case applied && d.Override && d.ReportedState == api.ReportServing:
		md.State, md.Stale = api.DrainOverridden, stale
	case !applied:
		md.State = api.DrainPending
		switch {
		case !online:
			md.Reason = api.ReasonOffline
		case !d.Capable:
			md.Reason = api.ReasonUnsupported
		default:
			md.Reason = api.ReasonWaiting
		}
	case stale:
		// Stale comes first: a last-known state is never fresh drained.
		md.State, md.Stale = d.ReportedState, true
		if md.State == api.DrainIdle {
			md.Reason = idleReason(d, runners)
		}
	case ready:
		md.State = api.DrainDrained
		if d.Rebooted {
			md.Reason = api.ReasonRebooted
		}
	case d.ReportedState == api.ReportDraining:
		md.State = api.DrainDraining
	case ghBusy:
		// Nothing on the machine shows a job, but GitHub does.
		md.State, md.Reason = api.DrainDraining, api.ReasonGitHubJob
	case d.ReportedState == api.ReportIdle:
		md.State, md.Reason = api.DrainIdle, idleReason(d, runners)
	default:
		// The agent says drained, but the streak does not hold (yet).
		md.State, md.Reason = api.DrainIdle, idleReason(d, runners)
	}
	return md, false, nil
}

// drainHolds: the drain keeps the machine's runners from serving on purpose.
// One undone on the machine itself (api.DrainOverridden) holds nothing, also
// once the machine is offline: it was serving, so that is an outage (#655).
func drainHolds(d *api.MachineDrain) bool {
	return d != nil && d.State != api.DrainOverridden
}

// drainReady is the one rule, through the store.
func drainReady(ctx context.Context, st *store.Store, id string, d store.DrainRow, now time.Time) (bool, error) {
	if !d.Draining() {
		return false, nil
	}
	return st.DrainReady(ctx, id, now)
}

func idleReason(d store.DrainRow, runners []api.DrainRunner) string {
	if d.LimitedView {
		return api.ReasonLimitedView
	}
	reason := api.ReasonQuiet
	if d.Launcher {
		// A launcher no runner row names: say so, not "confirming".
		reason = api.ReasonLauncher
	}
	for _, r := range runners {
		if !r.Managed {
			continue // only observed: never holds a drain (#122)
		}
		switch r.State {
		case api.RunnerListening:
			return api.ReasonListening
		case api.RunnerWrapper:
			reason = api.ReasonWrapper
		}
	}
	return reason
}

// drainRunners lists every runner of the machine and every stop of this
// drain whose runner is gone, with GitHub's jobs around each stop.
func drainRunners(ctx context.Context, st *store.Store, id string, d store.DrainRow) ([]api.DrainRunner, error) {
	rows, err := st.DrainRunners(ctx, id)
	if err != nil {
		return nil, err
	}
	stops, err := st.DrainStops(ctx, id, d.Rev)
	if err != nil {
		return nil, err
	}
	out := []api.DrainRunner{}
	seen := map[string]bool{}
	uncertainTime := map[string]bool{}
	for _, stop := range stops {
		uncertainTime[stop.RootHash] = stop.TimeUncertain
	}
	add := func(r api.DrainRunner, gid int64) error {
		r.TimeUncertain = r.SignalledAt != nil && uncertainTime[r.RootHash]
		around := r.SignalledAt
		if r.TimeUncertain {
			around = nil // no 30 s window around a time that is not reliable
		}
		jobs, err := st.RunnerJobsAround(ctx, id, gid, r.Name, around)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			r.Jobs = append(r.Jobs, j.Job)
			if around != nil && j.StartedAt != nil && within30(*j.StartedAt, j.CompletedAt, *around) {
				r.Interrupted = true
			}
		}
		out = append(out, r)
		return nil
	}
	for _, r := range rows {
		seen[r.RootHash] = true
		dr := api.DrainRunner{RootHash: r.RootHash, Name: r.Name, Managed: r.Managed, State: r.Drain, SignalledAt: r.SignalledAt, Interrupted: r.Interrupted}
		if !d.Applied() {
			// The agent has not applied this drain: its runner states, if
			// any, belong to another rev.
			dr.State, dr.SignalledAt, dr.Interrupted = "", nil, false
		}
		if err := add(dr, r.GitHubRunnerID); err != nil {
			return nil, err
		}
	}
	for _, stop := range stops {
		if seen[stop.RootHash] {
			continue
		}
		at := stop.SignalledAt
		if err := add(api.DrainRunner{RootHash: stop.RootHash, Name: stop.Name, Managed: true, State: api.RunnerStopped,
			SignalledAt: &at, Interrupted: stop.Interrupted}, stop.GitHubRunnerID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// within30: a job in progress within 30 s of the signal.
func within30(started time.Time, completed *time.Time, signal time.Time) bool {
	return !started.After(signal.Add(30*time.Second)) && (completed == nil || !completed.Before(signal.Add(-30*time.Second)))
}

// drainSummaries is Overview.Draining: one entry per machine with a drain,
// by name.
func (s *Server) drainSummaries(ctx context.Context, now time.Time) ([]api.DrainSummary, error) {
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	out := []api.DrainSummary{}
	for _, m := range rows {
		md, _, err := drainView(ctx, s.Store, m.ID, m.Current(now), now)
		if err != nil {
			return nil, err
		}
		if md == nil {
			continue
		}
		sum := api.DrainSummary{MachineID: m.ID, MachineName: m.DisplayName, State: md.State, Reason: md.Reason,
			Until: md.Until, Stale: md.Stale, ReportedAt: md.ReportedAt, ObservedJobs: md.ObservedJobs}
		for _, r := range md.Runners {
			if !r.Managed {
				continue // only observed: never holds a drain (#122)
			}
			switch r.State {
			case api.RunnerJob, api.RunnerStopping, api.RunnerStuck, api.RunnerUncertain:
				sum.Waiting++
			case api.RunnerListening, api.RunnerWrapper:
				sum.Listening++
			}
		}
		out = append(out, sum)
	}
	return out, nil
}

// The host CLI writes the same intent and audit through its own database
// handle. Only the running server owns provision tokens and the HTTP limit.
func (s *Server) startDrain(ctx context.Context, id, until string, by store.DrainActor) (store.DrainChange, error) {
	httpWrite := by.Actor != store.ActorCLI
	change, err := s.Store.SetDrain(ctx, id, until, by, s.Now(), httpWrite)
	if err == nil && httpWrite {
		s.logDrain(id, change, by.Actor)
		// Preserve the dashboard's reconciliation on repeat PUTs. A repeat
		// MCP call must not change anything, including waiting orders.
		if change.Action != "" || by.Actor == store.ActorDashboard {
			s.endMachineOrders(ctx, id, api.ProvisionRefused, "Draining", by.Actor)
		}
	}
	return change, err
}

func (s *Server) undrain(ctx context.Context, id string, by store.DrainActor) (store.DrainChange, error) {
	change, err := s.Store.Undrain(ctx, id, by, s.Now())
	if err == nil && by.Actor != store.ActorCLI {
		s.logDrain(id, change, by.Actor)
	}
	return change, err
}

// handleDrainPut: PUT /api/ui/machines/{id}/drain body DrainRequest.
func (s *Server) handleDrainPut(w http.ResponseWriter, r *http.Request) {
	var req api.DrainRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	if req.Until != api.UntilReboot && req.Until != api.UntilUndrain {
		badRequest(w, "until must be reboot or undrain")
		return
	}
	id := r.PathValue("id")
	_, err := s.startDrain(r.Context(), id, req.Until, store.DrainActor{Actor: store.ActorDashboard, IP: clientIP(r)})
	var limited *store.RateLimitError
	switch {
	case errors.As(err, &limited):
		secs := int(math.Ceil(limited.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, "rate_limited",
			fmt.Sprintf("This machine was drained %d times in the last hour; try again in %s.", store.DrainStartsPerHour, retryWords(secs)))
		return
	case errors.Is(err, store.ErrNotFound):
		notFound(w)
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	if m, ok := s.machineOr404(w, r); ok {
		writeJSON(w, http.StatusOK, m)
	}
}

// handleDrainDelete: DELETE /api/ui/machines/{id}/drain. Never limited.
func (s *Server) handleDrainDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, err := s.undrain(r.Context(), id, store.DrainActor{Actor: store.ActorDashboard, IP: clientIP(r)})
	if errors.Is(err, store.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if m, ok := s.machineOr404(w, r); ok {
		writeJSON(w, http.StatusOK, m)
	}
}

// logDrain writes the one INFO line of a real transition.
func (s *Server) logDrain(id string, change store.DrainChange, actor string) {
	if change.Action != "" {
		s.Log.Info("drain", "action", change.Action, "machine_id", id, "actor", actor, "rev", change.Rev)
	}
}

func retryWords(secs int) string {
	if secs < 60 {
		return fmt.Sprintf("%d s", secs)
	}
	return fmt.Sprintf("%d min", (secs+59)/60)
}
