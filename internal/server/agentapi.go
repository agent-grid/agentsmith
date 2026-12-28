package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/provcmd"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Heartbeat bounds (SPEC.md §4).
const (
	maxSamples      = 120
	maxRunners      = 128
	maxString       = 256
	maxRunnerLabels = 64
	maxTokenLen     = 128
	// Heartbeat.provision bounds (SPEC.md §3.5): the agent keeps at most 50
	// orders, so at most 50 unacknowledged reports.
	maxProvisionAllow   = 64
	maxProvisionReports = 50
	// An agent sends api.MaxJobUsage at a time and keeps this many.
	maxJobUsage = 200
)

var rootHash = regexp.MustCompile(`^[0-9a-f]{12}$`)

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

// checkExposed accepts RunnerState.exposed only from a Windows agent, for an
// observed runner, as distinct fixed codes in SPEC.md §3.6's order.
func checkExposed(os string, rs api.RunnerState) error {
	if len(rs.Exposed) == 0 {
		return nil
	}
	if os != "windows" || rs.Managed {
		return errors.New("runner exposed codes are for observed Windows runners only")
	}
	order := []string{api.ExposedWrite, api.ExposedCredentialsRead, api.ExposedUnknown}
	next := 0
	for _, code := range rs.Exposed {
		i := slices.Index(order[next:], code)
		if i < 0 {
			return errors.New("runner exposed codes must be distinct write, credentials_read or unknown, in that order")
		}
		next += i + 1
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
	// Order (SPEC.md §9.1): envelope (400) → join token usable (401) →
	// window (426) → everything else. A 426 consumes, mints and creates
	// nothing.
	raw, members, ok := readRawObject(w, r, maxJSONBody)
	if !ok {
		return
	}
	var joinToken string
	if t, present := members["join_token"]; present && json.Unmarshal(t, &joinToken) != nil {
		badRequest(w, "join_token must be a string")
		return
	}
	protocol, ok := envelopeProtocol(members)
	if !ok {
		badRequest(w, "protocol_version must be a non-negative integer")
		return
	}
	ctx, now := r.Context(), s.Now()
	// A short code (asc_) shares the /join miss counters, checked before
	// any lookup; a refused one counts as a miss (SPEC.md §4, rule R2).
	short := strings.HasPrefix(joinToken, shortCodePrefix)
	if short {
		if wait := s.joinLimit.check(clientIP(r), now, false); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many join attempts; try again later")
			return
		}
	}
	refuse := func() {
		if short {
			s.joinLimit.miss(clientIP(r), now)
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid, expired or used-up join token")
	}
	if (!strings.HasPrefix(joinToken, "asj_") && !ascTokenRE.MatchString(joinToken)) || len(joinToken) > maxTokenLen {
		refuse()
		return
	}
	joinHash := hashToken(joinToken)
	jt, err := s.Store.UsableJoinToken(ctx, joinHash, now)
	if errors.Is(err, store.ErrJoinToken) {
		refuse()
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	// A short code's row must still be one: single use, at most 60 minutes.
	if short && (jt.Kind != store.JoinKindShort || !shortRowOK(jt)) {
		s.Log.Warn("enroll refused: short join code row is not single-use and short-lived", "join_token_id", jt.ID)
		writeError(w, http.StatusForbidden, "forbidden", "this join code is not single-use and short-lived; create a new one")
		return
	}
	if reason := windowReason(protocol); reason != "" {
		s.Log.Info("enroll refused: agent protocol outside window", "reason", reason, "agent_protocol", protocol)
		writeUpgradeRequired(w, s.serverInfo(), reason, protocol)
		return
	}
	var req api.EnrollRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	if err := checkHost(req.Host); err != nil {
		badRequest(w, "%s", err.Error())
		return
	}
	clampHost(&req.Host)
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

	// Mint the registration token before consuming a use, so a GitHub failure
	// leaves the join token usable for a retry.
	var prov *api.RunnerProvision
	if jt.RunnerSpecJSON != "" {
		spec, ok := runnerJoinSpec(jt)
		if !ok {
			s.Log.Warn("enroll refused: runner-spec join token is not single-use and short-lived")
			writeError(w, http.StatusForbidden, "forbidden",
				"this join token creates a runner but is not single-use and short-lived; create a new join token")
			return
		}
		settings, err := s.Store.Settings(ctx)
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		if !slices.ContainsFunc(settings.WatchedRepos, func(r string) bool { return strings.EqualFold(r, spec.Repo) }) {
			writeError(w, http.StatusForbidden, "forbidden",
				fmt.Sprintf("repo %s is no longer on the watch list; add it in Settings or create a join token without a runner", spec.Repo))
			return
		}
		// A token issued before capability runners may carry labels the
		// rules now refuse: refuse it before the machine enrolls or any
		// registration token is taken or minted (SPEC.md §3.2).
		if msg, err := s.specProblem(ctx, &spec, settings.WatchedRepos); err != nil {
			s.internalError(w, r, err)
			return
		} else if msg != "" {
			s.Log.Warn("enroll refused: join token's runner labels are no longer allowed", "join_token_id", jt.ID)
			writeError(w, http.StatusForbidden, "forbidden",
				"this join token's runner labels are no longer allowed ("+msg+"); create a new join token")
			return
		}
		tok, exp, ok := s.premints.take(jt.ID, spec.Repo, s.Now())
		if !ok {
			tok, exp, err = s.mintRegistrationToken(ctx, spec.Repo)
		}
		if err != nil {
			// The error may carry upstream text or credentials: log a category only.
			s.Log.Warn("runner registration token mint failed", "category", "github_mint", "repo", spec.Repo)
			writeError(w, http.StatusBadGateway, "bad_gateway",
				"GitHub refused to create a runner registration token; the join token was not used")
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
	err = s.Store.EnrollMachine(ctx, joinHash, s.Now, store.NewMachine{ID: id, DisplayName: name, TokenHash: hashToken(cred), Host: req.Host, FromIP: clientIP(r)})
	if errors.Is(err, store.ErrJoinToken) {
		refuse()
		return
	}
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("machine enrolled", "machine_id", id, "name", name, "runner_spec", prov != nil, "join_token_id", jt.ID)
	w.Header().Set("Cache-Control", "no-store")
	info := s.serverInfo()
	writeJSON(w, http.StatusOK, api.EnrollResponse{MachineID: id, AgentToken: cred, ServerTime: s.Now().UTC(), Provision: prov, Server: &info})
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

// Caps for numbers an agent reports. Values are clamped, not rejected, so one
// odd reading does not drop a whole heartbeat.
const (
	maxLoad       = 1e6
	maxBytes      = 1 << 60 // 1 EiB
	maxRunnerTick = 10000
)

func clampF(v, lo, hi float64) float64 {
	if math.IsNaN(v) {
		return lo
	}
	return math.Min(math.Max(v, lo), hi)
}

func clampCount(p *int) *int {
	if p == nil {
		return nil
	}
	v := min(max(*p, 0), maxRunnerTick)
	return &v
}

// clampLoad keeps a load average in 0–maxLoad; null (no load average, as on
// Windows) stays null, never 0.
func clampLoad(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := clampF(*p, 0, maxLoad)
	return &v
}

func clampHost(h *api.Host) {
	h.MemTotal, h.UptimeS = min(h.MemTotal, maxBytes), min(h.UptimeS, maxBytes)
	if h.SwapTotal != nil {
		h.SwapTotal = new(min(*h.SwapTotal, maxBytes))
	}
}

// sanitizeDisks keeps at most api.MaxDisks well-formed entries, one per
// mount, used ≤ total.
func sanitizeDisks(in []api.DiskMount) []api.DiskMount {
	var out []api.DiskMount
	for _, d := range in {
		if len(out) == api.MaxDisks {
			break
		}
		if d.Mount == "" || len(d.Mount) > api.MaxMountLen || d.Total == 0 || strings.ContainsFunc(d.Mount, unicode.IsControl) ||
			slices.ContainsFunc(out, func(o api.DiskMount) bool { return o.Mount == d.Mount }) {
			continue
		}
		d.Total = min(d.Total, maxBytes)
		d.Used = min(d.Used, d.Total)
		out = append(out, d)
	}
	return out
}

// sanitizeCPU clamps percentages to 0–100 and drops what makes no sense: all
// of it without a positive time, the core lists unless they are of one length,
// at most api.MaxCores.
func sanitizeCPU(c *api.CPUStats) *api.CPUStats {
	if c == nil || !(c.Seconds > 0) {
		return nil
	}
	c.Seconds = min(c.Seconds, 3600)
	for _, v := range []*float64{&c.MaxPct, &c.SaturatedPct, &c.UserPct, &c.SystemPct, c.IOWaitPct, c.StealPct} {
		if v != nil {
			*v = clampF(*v, 0, 100)
		}
	}
	if len(c.CoresAvg) != len(c.CoresMax) || len(c.CoresAvg) > api.MaxCores {
		c.CoresAvg, c.CoresMax = nil, nil
	}
	for i := range c.CoresAvg {
		c.CoresAvg[i], c.CoresMax[i] = min(100, max(0, c.CoresAvg[i])), min(100, max(0, c.CoresMax[i]))
	}
	if c.RunQueueMax != nil {
		*c.RunQueueMax = min(1e6, max(0, *c.RunQueueMax))
	}
	return c
}

// sanitizePressure clamps shares to 0–100 and rates to 1 EiB/s, and drops a
// level it does not know.
func sanitizePressure(p *api.Pressure) *api.Pressure {
	if p == nil {
		return nil
	}
	for _, v := range []*float64{p.CPUSomePct, p.MemSomePct, p.MemFullPct, p.IOSomePct, p.IOFullPct} {
		if v != nil {
			*v = clampF(*v, 0, 100)
		}
	}
	for _, v := range []*uint64{p.SwapInBps, p.SwapOutBps} {
		if v != nil {
			*v = min(*v, maxBytes)
		}
	}
	if v := p.MemLevel; v != nil && *v != api.MemLevelNormal && *v != api.MemLevelWarn && *v != api.MemLevelCritical {
		p.MemLevel = nil
	}
	if v := p.Thermal; v != nil && (*v < 0 || *v > api.MaxThermal) {
		p.Thermal = nil
	}
	return p
}

// sanitizeSample clamps a sample into the contract: cpu 0–100, loads 0–1e6
// or null, byte counts ≤ 1 EiB, runner counts 0–10000 with busy ≤ online.
func sanitizeSample(sm api.Sample) api.Sample {
	sm.CPUPct = clampF(sm.CPUPct, 0, 100)
	sm.Load1, sm.Load5, sm.Load15 = clampLoad(sm.Load1), clampLoad(sm.Load5), clampLoad(sm.Load15)
	sm.MemUsed, sm.SwapUsed = min(sm.MemUsed, maxBytes), min(sm.SwapUsed, maxBytes)
	sm.DiskTotal, sm.DiskUsed = min(sm.DiskTotal, maxBytes), min(sm.DiskUsed, maxBytes)
	sm.Disks = sanitizeDisks(sm.Disks)
	sm.CPU = sanitizeCPU(sm.CPU)
	sm.Pressure = sanitizePressure(sm.Pressure)
	sm.RunnersOnline, sm.RunnersBusy = clampCount(sm.RunnersOnline), clampCount(sm.RunnersBusy)
	if sm.RunnersOnline != nil && sm.RunnersBusy != nil && *sm.RunnersBusy > *sm.RunnersOnline {
		*sm.RunnersBusy = *sm.RunnersOnline
	}
	return sm
}

// validateHeartbeat enforces the bounds and sanitises numbers in place.
// When runners_ok is false the runner list is ignored entirely (only its
// length is bounded), so it can never reject the samples.
func validateHeartbeat(hb *api.Heartbeat) error {
	if !api.ValidDegraded(hb.Degraded) {
		return errors.New("invalid degraded codes")
	}
	if hb.Provision != nil && !api.ValidAdmissionClosed(hb.Provision.AdmissionClosed) {
		return errors.New("invalid admission closed reason")
	}
	if len(hb.Samples) > maxSamples {
		return fmt.Errorf("at most %d samples per heartbeat", maxSamples)
	}
	if len(hb.Runners) > maxRunners {
		return fmt.Errorf("at most %d runners per heartbeat", maxRunners)
	}
	if err := checkHost(hb.Host); err != nil {
		return err
	}
	clampHost(&hb.Host)
	for i := range hb.Samples {
		hb.Samples[i] = sanitizeSample(hb.Samples[i])
	}
	if d := hb.Drain; d != nil {
		for _, f := range []struct{ name, v string }{{"drain state", d.State}, {"drain boot", d.Boot}} {
			if err := checkString(f.name, f.v); err != nil {
				return err
			}
		}
		if len(d.Stops) > maxRunners {
			return fmt.Errorf("at most %d stops per heartbeat", maxRunners)
		}
		for _, st := range d.Stops {
			if !rootHash.MatchString(st.RootHash) {
				return errors.New("stop root_hash must be 12 lowercase hex digits")
			}
			if err := checkString("stop name", st.Name); err != nil {
				return err
			}
		}
	}
	if hb.Pause != nil {
		// A value this server does not know is not known, never a refusal.
		*hb.Pause = hb.Pause.Checked()
	}
	if len(hb.JobUsage) > maxJobUsage {
		return fmt.Errorf("at most %d job usage records per heartbeat", maxJobUsage)
	}
	for i := range hb.JobUsage {
		u := &hb.JobUsage[i]
		if !rootHash.MatchString(u.RootHash) {
			return errors.New("job usage root_hash must be 12 lowercase hex digits")
		}
		if err := checkString("job usage runner name", u.Name); err != nil {
			return err
		}
		if u.Seq < 1 || u.GitHubRunnerID < 0 {
			return errors.New("invalid job usage record")
		}
		u.CPUS, u.PeakCores = clampF(u.CPUS, 0, 1e9), clampF(u.PeakCores, 0, 1e5)
		u.MemPeak, u.MemAvg = min(u.MemPeak, maxBytes), min(u.MemAvg, maxBytes)
		for _, v := range []*uint64{u.SwapPeak, u.DiskReadBytes, u.DiskWrittenBytes} {
			if v != nil {
				*v = min(*v, maxBytes)
			}
		}
	}
	if p := hb.Provision; p != nil {
		if len(p.Allow) > maxProvisionAllow {
			return fmt.Errorf("at most %d provision allowlist entries", maxProvisionAllow)
		}
		if len(p.Roles) > maxProvisionAllow {
			return fmt.Errorf("at most %d provision role entries", maxProvisionAllow)
		}
		for k, list := range p.Roles {
			if err := checkString("provision role entry", k); err != nil {
				return err
			}
			if len(list) > 8 {
				return errors.New("at most 8 roles per provision allowlist entry")
			}
			for _, r := range list {
				if err := checkString("provision role", r); err != nil {
					return err
				}
			}
		}
		for _, a := range p.Allow {
			if err := checkString("provision allow", a); err != nil {
				return err
			}
		}
		if len(p.Reports) > maxProvisionReports {
			return fmt.Errorf("at most %d provision reports per heartbeat", maxProvisionReports)
		}
		for _, rp := range p.Reports {
			if !orderIDRE.MatchString(rp.ID) {
				return errors.New("provision report id must be 32 lowercase hex digits")
			}
			if len(rp.RunnerNames) > provMaxManaged || len(rp.RunnerIDs) > provMaxManaged {
				return fmt.Errorf("at most %d runners per provision report", provMaxManaged)
			}
			for _, f := range append([]string{rp.State, rp.Error}, rp.RunnerNames...) {
				if err := checkString("provision report", f); err != nil {
					return err
				}
			}
		}
	}
	if !hb.RunnersOK {
		hb.Runners = nil
		return nil
	}
	for i, rs := range hb.Runners {
		// A state this server does not know is not known, never a refusal.
		hb.Runners[i].ServiceState = api.KnownServiceState(rs.ServiceState)
		// The first 12 hex digits of a SHA-256: anything else is refused, so
		// no text an agent chose reaches a terminal through it (§3.2).
		if !rootHash.MatchString(rs.RootHash) {
			return errors.New("runner root_hash must be 12 lowercase hex digits")
		}
		for _, f := range []struct{ name, v string }{
			{"runner root_hash", rs.RootHash}, {"runner name", rs.Name}, {"runner scope", rs.Scope}, {"runner version", rs.Version},
			{"runner service scope hint", rs.ServiceScopeHint},
		} {
			if err := checkString(f.name, f.v); err != nil {
				return err
			}
		}
		if err := checkExposed(hb.Host.OS, rs); err != nil {
			return err
		}
		switch rs.IdentitySource {
		case "", "config", "observe":
			if rs.ServiceScopeHint != "" {
				return errors.New("runner service hint requires service identity")
			}
		case "service":
			if hb.Host.OS != "windows" || rs.Managed || rs.Scope != "" || rs.GitHubRunnerID != 0 ||
				rs.Name == "" || rs.ServiceScopeHint == "" || strings.Contains(rs.ServiceScopeHint, "/") {
				return errors.New("invalid Windows runner service identity")
			}
		default:
			return errors.New("unknown runner identity source")
		}
		switch rs.Drain {
		case "", api.RunnerJob, api.RunnerStopping, api.RunnerStuck, api.RunnerUncertain, api.RunnerStopped,
			api.RunnerListening, api.RunnerWrapper:
		default:
			return errors.New("unknown runner drain state")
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
	// Order (SPEC.md §9.1): credential (401) → body and object (400) →
	// envelope (400) → window (426) → today's decoding (400).
	raw, members, ok := readRawObject(w, r, maxHeartbeatBody)
	if !ok {
		return
	}
	protocol, ok := envelopeProtocol(members)
	if !ok {
		badRequest(w, "protocol_version must be a non-negative integer")
		return
	}
	if reason := windowReason(protocol); reason != "" {
		err := s.Store.RecordRefusal(r.Context(), id, s.Now(), store.Refusal{
			ProtocolVersion: protocol, AgentVersion: refusedAgentVersion(members), Reason: reason,
		})
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "unknown or revoked agent credential")
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		writeUpgradeRequired(w, s.serverInfo(), reason, protocol)
		return
	}
	var hb api.Heartbeat
	if err := json.Unmarshal(raw, &hb); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	hb.ProtocolVersion = protocol
	if err := validateHeartbeat(&hb); err != nil {
		badRequest(w, "%s", err.Error())
		return
	}
	// Allowlist entries and roles end up in commands an admin copies: keep
	// only lower-case owner or owner/repo entries and valid role labels.
	// The values are never logged.
	if n := provcmd.Sanitize(hb.Provision); n > 0 {
		s.Log.Warn("heartbeat: dropped invalid provision allowlist values", "code", "provision_invalid_entry", "machine_id", id, "dropped", n)
	}
	now := s.Now()
	// A zero sent_at counts as now; one far in the future is clamped so a
	// skewed clock cannot freeze the stored snapshot.
	// The rewritten sent_at still orders the runner snapshot, but it is not
	// a usable scan time for drain readiness (SPEC.md §3.4).
	hc := store.HeartbeatContext{Since: s.started, AgentSentAt: hb.SentAt}
	if hb.SentAt.IsZero() {
		hb.SentAt, hc.SentClamped = now, true
	} else if lim := now.Add(store.SampleMaxFuture); hb.SentAt.After(lim) {
		hb.SentAt, hc.SentClamped = lim, true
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
	res, err := s.Store.ApplyHeartbeatWith(r.Context(), id, now, hc, hb)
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
	orders, err := s.provisionHeartbeat(r.Context(), id, hb.Provision)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	info := s.serverInfo()
	order := res.Drain
	// The reply may carry a registration token: never cached.
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.HeartbeatResponse{ServerTime: now.UTC(), Server: &info, Drain: &order, StopsRecorded: res.StopsRecorded, JobUsageRecorded: res.JobUsageRecorded,
		Provision: orders})
}
