package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The state of on-demand VMs, Resume and Delete all (SPEC.md §3.8 "In the API").

func (s *Server) initBurstAPI() {
	s.mux.HandleFunc("GET /api/ui/burst", s.requireSession(s.handleBurst))
	s.mux.HandleFunc("POST /api/ui/burst/resume", s.requireSession(s.handleBurstResume))
	s.mux.HandleFunc("POST /api/ui/burst/delete-all", s.requireSession(s.handleBurstDeleteAll))
}

func (s *Server) handleBurst(w http.ResponseWriter, r *http.Request) {
	out, err := s.burstStatus(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// burstStatus is what is stored and why nothing starts. It asks nobody outside.
func (s *Server) burstStatus(ctx context.Context) (api.BurstStatus, error) {
	now := s.Now().UTC().Truncate(time.Second)
	out := api.BurstStatus{AsOf: now, Blocked: []string{}, States: map[string]int{}, VMs: []api.BurstVM{}, Pools: []api.BurstPoolStatus{}}
	set, err := s.Store.BurstSettings(ctx)
	if err != nil {
		return out, err
	}
	out.Mode = set.Mode
	if s.burst.closed || s.Cfg.Demo || s.Cfg.Dev {
		out.Blocked = append(out.Blocked, api.BurstBlockedUnavailable)
	}
	if set.Azure == nil {
		out.Blocked = append(out.Blocked, api.BurstBlockedAzureUnset)
	}
	for _, c := range [][2]string{{store.SecretBurstAzure, api.BurstBlockedAzureSecret}, {store.SecretBurstGitHub, api.BurstBlockedGitHubToken}} {
		v, _, err := s.Store.GetSecret(ctx, c[0])
		if err != nil {
			return out, err
		}
		if v == "" {
			out.Blocked = append(out.Blocked, c[1])
		}
	}
	known, err := s.burstQueueKnown(ctx)
	if err != nil {
		return out, err
	}
	if !known {
		out.Blocked = append(out.Blocked, api.BurstBlockedSyncStale)
	}
	if len(set.Pools) == 0 {
		out.Blocked = append(out.Blocked, api.BurstBlockedNoPools)
	}
	var pools []burst.Pool
	for _, p := range set.Pools {
		pools = append(pools, burst.Pool{Org: poolOrg(p), Group: p.Group, Labels: p.Labels})
	}
	st, err := s.burst.engine.Status(ctx, pools)
	if err != nil {
		return out, err
	}
	ref := func(p burst.Pool) api.BurstPoolRef {
		return api.BurstPoolRef{Org: p.Org, Group: p.Group, Labels: nonNil(p.Labels)}
	}
	if p := st.Pause; p.Paused() {
		out.Pause = &api.BurstPause{Since: p.At.UTC(), Reason: p.Reason}
		if p.Pool != nil {
			pool := ref(*p.Pool)
			out.Pause.Pool = &pool
		}
	}
	for i, p := range pools {
		out.Pools = append(out.Pools, api.BurstPoolStatus{BurstPoolRef: ref(p), Reason: st.Held[i]})
	}
	for _, v := range st.Live {
		out.States[string(v.State)]++
		out.VMs = append(out.VMs, api.BurstVM{BurstPoolRef: ref(v.Pool()), Name: v.Name, State: string(v.State), Repo: v.Repo,
			StateSince: v.StateAt, CreatedAt: v.CreatedAt, ExpiresAt: v.ExpiresAt, EndReason: v.EndReason})
	}
	out.Day.VMHours = math.Round(st.VMHours*10) / 10
	if st.USD != nil {
		usd := math.Round(*st.USD*100) / 100
		out.Day.USD = &usd
	}
	return out, nil
}

// confirmBurst reads the body and checks the admin password under the login
// limiter. It answers the request itself and returns "" on any failure.
func (s *Server) confirmBurst(w http.ResponseWriter, r *http.Request, what string) string {
	if s.Cfg.Demo { // its password is public
		writeError(w, http.StatusForbidden, "forbidden", "On-demand VMs can't be changed in demo mode.")
		return ""
	}
	var req api.BurstConfirm
	return s.confirmedPasswordHash(w, r, func() bool { return readObject(w, r, &req, maxJSONBody) }, func() string { return req.Password }, what)
}

func (s *Server) handleBurstResume(w http.ResponseWriter, r *http.Request) {
	hash := s.confirmBurst(w, r, "burst resume")
	if hash == "" {
		return
	}
	switch err := s.burst.engine.Resume(r.Context(), store.ActorDashboard, hash); {
	case errors.Is(err, store.ErrPasswordChanged):
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
	case err != nil:
		s.internalError(w, r, err)
	default:
		s.handleBurst(w, r)
	}
}

// handleBurstDeleteAll pauses first, whatever comes after, and deletes in the
// background: many VMs take longer than a request may.
func (s *Server) handleBurstDeleteAll(w http.ResponseWriter, r *http.Request) {
	hash := s.confirmBurst(w, r, "burst delete all")
	if hash == "" {
		return
	}
	ctx := context.WithoutCancel(r.Context()) // it goes on when the one who asked is gone
	err := s.Store.AuditBurstDeleteAll(ctx, store.ActorDashboard, hash, s.Now())
	if errors.Is(err, store.ErrPasswordChanged) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
		return
	}
	// A row that can't be written stops no delete. A pause that can't be
	// stored holds in this process.
	s.logBurst(ctx, "delete all", errors.Join(err, s.burst.engine.PauseForDeleteAll(ctx, store.ActorDashboard)))
	st, statusErr := s.burstStatus(ctx)
	ready, err := s.burstCanEnd(ctx)
	s.logBurst(ctx, "delete all", errors.Join(statusErr, err))
	if ready {
		s.burst.mu.Lock()
		ctx := s.burst.base
		s.burst.mu.Unlock()
		s.goBackground(func() { s.logBurst(ctx, "delete all", s.burst.engine.DeleteAll(ctx, store.ActorDashboard)) })
	}
	if statusErr != nil {
		writeError(w, http.StatusInternalServerError, "burst_state_unknown", "No new on-demand VM starts, but which VMs exist could not be read. Look again in a minute.")
		return
	}
	out := api.BurstDeleteAll{Result: api.BurstDeleteAllNothing, Status: st}
	switch {
	case len(st.VMs) == 0:
	case ready:
		out.Result = api.BurstDeleteAllDeleting
	default:
		out.Result = api.BurstDeleteAllUnreachable
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) mcpBurstTool() mcp.Tool {
	return mcp.Tool{
		Access: mcp.ReadTool,
		Name:   "burst_status", Title: "On-demand VMs",
		Description: "The on-demand cloud VMs that exist now, by state, with their labels and times; whether new ones are paused and why; every reason why none can start; and the VM-hours and estimated cost of the last 24 hours. " +
			"What the waiting jobs call for is fleet_summary's burst. Nothing here can be changed over MCP.",
		InputSchema: mcp.Obj(nil), OutputSchema: mcp.BurstStatusSchema,
		Call: func(ctx context.Context, _ json.RawMessage) (any, int, error) {
			st, err := s.burstStatus(ctx)
			clean := func(p *api.BurstPoolRef) {
				p.Org, p.Group, p.Labels = mcp.Clean(p.Org), mcp.Clean(p.Group), nonNil(cleanLabels(p.Labels))
			}
			if st.Pause != nil && st.Pause.Pool != nil {
				clean(st.Pause.Pool)
			}
			for i := range st.Pools {
				clean(&st.Pools[i].BurstPoolRef)
			}
			for i := range st.VMs {
				clean(&st.VMs[i].BurstPoolRef)
				st.VMs[i].Repo = mcp.Clean(st.VMs[i].Repo)
			}
			return &mcp.BurstStatus{BurstStatus: st}, len(st.VMs), err
		},
	}
}
