package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Heartbeat bounds (SPEC.md §4).
const (
	maxSamples      = 120
	maxRunners      = 128
	maxString       = 256
	maxRunnerLabels = 64
	maxTokenLen     = 128
)

// newMachineID returns "m_" + 16 hex characters.
func newMachineID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "m_" + hex.EncodeToString(b), nil
}

func checkString(field, v string) error {
	if len(v) > maxString {
		return fmt.Errorf("%s is longer than %d bytes", field, maxString)
	}
	return nil
}

func checkHost(h api.Host) error {
	for _, f := range []struct{ name, v string }{
		{"host.hostname", h.Hostname}, {"host.os", h.OS}, {"host.arch", h.Arch}, {"host.cpu_model", h.CPUModel},
		{"host.kernel", h.Kernel}, {"host.agent_version", h.AgentVersion},
	} {
		if err := checkString(f.name, f.v); err != nil {
			return err
		}
	}
	if h.Cores < 0 || h.Cores > 1<<16 {
		return errors.New("host.cores is out of range")
	}
	return nil
}

// handleEnroll: POST /api/agent/v1/enroll.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	var req api.EnrollRequest
	if !readJSON(w, r, &req, maxJSONBody) {
		return
	}
	if !strings.HasPrefix(req.JoinToken, "asj_") || len(req.JoinToken) > maxTokenLen {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired or used-up join token")
		return
	}
	if err := checkHost(req.Host); err != nil {
		badRequest(w, "%s", err.Error())
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		name = strings.TrimSpace(req.Host.Hostname)
	}
	if name == "" {
		name = "machine"
	}
	if err := checkString("display_name", name); err != nil {
		badRequest(w, "%s", err.Error())
		return
	}

	ctx, now := r.Context(), s.Now()
	joinHash := hashToken(req.JoinToken)
	jt, err := s.Store.UsableJoinToken(ctx, joinHash, now)
	if errors.Is(err, store.ErrJoinToken) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired or used-up join token")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}

	// Mint the registration token before consuming a use, so a GitHub failure
	// leaves the join token usable for a retry.
	var prov *api.RunnerProvision
	if jt.RunnerSpecJSON != "" {
		var spec api.RunnerSpec
		if err := json.Unmarshal([]byte(jt.RunnerSpecJSON), &spec); err != nil {
			s.internalError(w, r, fmt.Errorf("stored runner spec: %w", err))
			return
		}
		settings, err := s.Store.Settings(ctx)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if !slices.Contains(settings.WatchedRepos, spec.Repo) {
			writeError(w, http.StatusForbidden, "forbidden",
				fmt.Sprintf("repo %s is no longer on the watch list; add it in Settings or create a join token without a runner", spec.Repo))
			return
		}
		tok, exp, err := s.mintRegistrationToken(ctx, spec.Repo)
		if err != nil {
			s.Log.Warn("minting a runner registration token failed", "repo", spec.Repo, "err", err)
			writeError(w, http.StatusBadGateway, "bad_gateway",
				fmt.Sprintf("could not get a runner registration token from GitHub for %s: %s; the join token was not used, retry after fixing the GitHub token in Settings",
					spec.Repo, redact.String(err.Error())))
			return
		}
		if spec.Count == 0 {
			spec.Count = 1
		}
		prov = &api.RunnerProvision{RunnerSpec: spec, URL: "https://github.com/" + spec.Repo, RegistrationToken: tok, ExpiresAt: exp.UTC()}
	}

	id, err := newMachineID()
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	cred, err := newToken("asa_")
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	err = s.Store.EnrollMachine(ctx, joinHash, now, store.NewMachine{ID: id, DisplayName: name, TokenHash: hashToken(cred), Host: req.Host})
	if errors.Is(err, store.ErrJoinToken) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired or used-up join token")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("machine enrolled", "machine_id", id, "name", name, "runner_spec", prov != nil)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.EnrollResponse{MachineID: id, AgentToken: cred, ServerTime: now.UTC(), Provision: prov})
}

// agentMachine resolves the bearer credential to a machine id. The machine
// never comes from the body. On failure it writes a 401.
func (s *Server) agentMachine(w http.ResponseWriter, r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || !strings.HasPrefix(tok, "asa_") || len(tok) > maxTokenLen {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid agent credential")
		return "", false
	}
	id, err := s.Store.MachineIDByTokenHash(r.Context(), hashToken(tok))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "unknown or revoked agent credential")
		return "", false
	}
	if err != nil {
		s.internalError(w, r, err)
		return "", false
	}
	return id, true
}

func validateHeartbeat(hb *api.Heartbeat) error {
	if len(hb.Samples) > maxSamples {
		return fmt.Errorf("at most %d samples per heartbeat", maxSamples)
	}
	if len(hb.Runners) > maxRunners {
		return fmt.Errorf("at most %d runners per heartbeat", maxRunners)
	}
	if err := checkHost(hb.Host); err != nil {
		return err
	}
	for _, sm := range hb.Samples {
		if (sm.RunnersOnline != nil && *sm.RunnersOnline < 0) || (sm.RunnersBusy != nil && *sm.RunnersBusy < 0) {
			return errors.New("sample runner counts must not be negative")
		}
	}
	for _, rs := range hb.Runners {
		if rs.RootHash == "" {
			return errors.New("runner root_hash is required")
		}
		for _, f := range []struct{ name, v string }{
			{"runner root_hash", rs.RootHash}, {"runner name", rs.Name}, {"runner scope", rs.Scope}, {"runner version", rs.Version},
		} {
			if err := checkString(f.name, f.v); err != nil {
				return err
			}
		}
		if len(rs.Labels) > maxRunnerLabels {
			return fmt.Errorf("at most %d labels per runner", maxRunnerLabels)
		}
		for _, l := range rs.Labels {
			if err := checkString("runner label", l); err != nil {
				return err
			}
		}
	}
	return nil
}

// handleHeartbeat: POST /api/agent/v1/heartbeat.
func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	id, ok := s.agentMachine(w, r)
	if !ok {
		return
	}
	var hb api.Heartbeat
	if !readJSON(w, r, &hb, maxHeartbeatBody) {
		return
	}
	if err := validateHeartbeat(&hb); err != nil {
		badRequest(w, "%s", err.Error())
		return
	}
	now := s.Now()
	// A zero sent_at counts as now; one far in the future is clamped so a
	// skewed clock cannot freeze the stored snapshot.
	if hb.SentAt.IsZero() {
		hb.SentAt = now
	} else if lim := now.Add(store.SampleMaxFuture); hb.SentAt.After(lim) {
		hb.SentAt = lim
	}
	// Last entry wins when an agent reports the same root twice.
	if len(hb.Runners) > 1 {
		idx := map[string]int{}
		var dedup []api.RunnerState
		for _, rs := range hb.Runners {
			if i, dup := idx[rs.RootHash]; dup {
				dedup[i] = rs
				continue
			}
			idx[rs.RootHash] = len(dedup)
			dedup = append(dedup, rs)
		}
		hb.Runners = dedup
	}
	res, err := s.Store.ApplyHeartbeat(r.Context(), id, now, hb)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "unknown or revoked agent credential")
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if res.RunnersChanged {
		s.onRunnersChanged(r.Context(), id)
	}
	writeJSON(w, http.StatusOK, api.HeartbeatResponse{ServerTime: now.UTC()})
}
