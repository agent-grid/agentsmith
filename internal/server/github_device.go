package server

// The device flow (SPEC.md §4.1 steps 1–4). Everything here lives in memory:
// a restart discards a pending flow and any staged token pair.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

const (
	deviceStartLimit  = 5
	deviceStartWindow = 10 * time.Minute
	slowDownStep      = 5 // seconds added on slow_down
	maxTransientPolls = 10
)

// deviceRetryDelay is the pause before the one retry of a failed start.
var deviceRetryDelay = 1500 * time.Millisecond

type deviceState struct {
	gen    uint64
	flow   *deviceFlow
	starts []time.Time
	// unit is one second of GitHub's interval; tests shrink it.
	unit time.Duration
}

type deviceFlow struct {
	gen        uint64
	id         string // opaque, 128 random bits: binds confirm to the flow the admin saw
	session    string // hash of the initiating session
	deviceCode string
	userCode   string // shown again to the initiating session after a reload
	expiresAt  time.Time
	intervalS  int
	state      string
	errCode    string
	staged     *appCredential // verified pair, not yet published
	cancel     context.CancelFunc
	app        githubApp // the app this flow authorizes (flowApp at start)
}

func (f *deviceFlow) active() bool {
	return f != nil && (f.state == "starting" || f.state == api.DevicePending || f.state == api.DeviceAwaiting)
}

// end moves an active flow to a terminal state and drops everything secret.
func (f *deviceFlow) end(state, code string) {
	f.state, f.errCode = state, code
	f.staged, f.deviceCode, f.userCode = nil, "", ""
	if f.cancel != nil {
		f.cancel()
	}
}

// newFlowID returns 128 random bits, hex-encoded.
func newFlowID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Server) sessionHash(r *http.Request) string {
	c, err := r.Cookie(s.sessionCookieName())
	if err != nil {
		return ""
	}
	return hashToken(c.Value)
}

// expireLocked ends an active flow whose code or confirmation window has
// passed. Caller holds s.gh.mu.
func (s *Server) expireLocked(now time.Time) {
	if f := s.gh.device.flow; f.active() && !now.Before(f.expiresAt) {
		f.end(api.DeviceExpired, "")
	}
}

// handleDeviceStart: POST /api/ui/github/device.
func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	app, err := s.flowApp(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	if app.ClientID == "" {
		badRequest(w, "no GitHub App is configured on this server")
		return
	}
	oa, err := s.oauth(app.ClientID)
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	sess := s.sessionHash(r)
	now := s.Now()
	g := s.gh
	g.mu.Lock()
	s.expireLocked(now)
	if f := g.device.flow; f.active() {
		if ok, err := s.sessionValid(r.Context(), f.session, now); err == nil && ok {
			g.mu.Unlock()
			writeError(w, http.StatusConflict, "conflict", "a GitHub connection is already pending")
			return
		}
		f.end(api.DeviceCancelled, "")
	}
	kept := g.device.starts[:0]
	for _, t := range g.device.starts {
		if now.Sub(t) < deviceStartWindow {
			kept = append(kept, t)
		}
	}
	g.device.starts = kept
	if len(kept) >= deviceStartLimit {
		retry := kept[0].Add(deviceStartWindow).Sub(now)
		g.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many connection attempts; try again later")
		return
	}
	flowID, err := newFlowID()
	if err != nil {
		g.mu.Unlock()
		s.internalError(w, r, err)
		return
	}
	g.device.starts = append(g.device.starts, now)
	g.device.gen++
	f := &deviceFlow{gen: g.device.gen, id: flowID, session: sess, state: "starting", expiresAt: now.Add(time.Minute), app: app}
	g.device.flow = f
	base := g.base
	g.mu.Unlock()

	dc, err := oa.DeviceCode(r.Context(), now)
	// The first request can fail transiently (GitHub briefly not knowing a
	// just-registered app's Client ID, a cut-off or non-JSON answer on a cold
	// connection). Ask once more before showing an error, so the first
	// Connect click works.
	if err != nil && github.Retryable(err) && r.Context().Err() == nil {
		code := github.OAuthUnexpected
		var oe *github.OAuthError
		if errors.As(err, &oe) {
			code = oe.Code
		}
		s.Log.Info("GitHub device flow start failed once; retrying", "code", code)
		select {
		case <-r.Context().Done():
		case <-time.After(deviceRetryDelay):
			dc, err = oa.DeviceCode(r.Context(), s.Now())
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.device.flow != f || f.state != "starting" {
		writeError(w, http.StatusConflict, "conflict", "the connection attempt was cancelled")
		return
	}
	if err != nil {
		code := github.OAuthUnexpected
		var oe *github.OAuthError
		if errors.As(err, &oe) {
			code = oe.Code
		}
		f.end(api.DeviceError, code)
		s.Log.Warn("GitHub device flow could not start", "code", code)
		writeError(w, http.StatusBadGateway, "bad_gateway", "GitHub did not start the device flow ("+code+")")
		return
	}
	ctx, cancel := context.WithCancel(base)
	f.deviceCode, f.userCode, f.expiresAt, f.intervalS, f.state, f.cancel = dc.DeviceCode, dc.UserCode, dc.ExpiresAt, int(dc.Interval/time.Second), api.DevicePending, cancel
	go s.pollDevice(ctx, f.gen)
	s.Log.Info("GitHub device flow started")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.GitHubDeviceStart{
		UserCode: dc.UserCode, VerificationURI: github.DeviceVerificationURI, ExpiresAt: dc.ExpiresAt.UTC(),
		IntervalS: f.intervalS, AppSlug: app.Slug, AppOwner: app.Owner,
	})
}

// current returns the flow if it is still generation gen and pending.
func (s *Server) pendingFlow(gen uint64) (f *deviceFlow, ok bool) {
	f = s.gh.device.flow
	return f, f != nil && f.gen == gen && f.state == api.DevicePending
}

// pollDevice exchanges the device code in the background until the flow
// ends. It honours interval and slow_down, and checks before every request
// that the flow is current and its session still valid.
func (s *Server) pollDevice(ctx context.Context, gen uint64) {
	s.gh.mu.Lock()
	f0, ok := s.pendingFlow(gen)
	var app githubApp
	if ok {
		app = f0.app
	}
	s.gh.mu.Unlock()
	if !ok {
		return
	}
	oa, err := s.oauth(app.ClientID)
	if err != nil {
		return
	}
	transient := 0
	for {
		g := s.gh
		g.mu.Lock()
		f, ok := s.pendingFlow(gen)
		if !ok {
			g.mu.Unlock()
			return
		}
		wait := time.Duration(f.intervalS) * g.device.unitOr()
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		now := s.Now()
		g.mu.Lock()
		f, ok = s.pendingFlow(gen)
		if ok && !now.Before(f.expiresAt) {
			f.end(api.DeviceExpired, "")
			ok = false
		}
		var dc, sess string
		if ok {
			dc, sess = f.deviceCode, f.session
		}
		g.mu.Unlock()
		if !ok {
			return
		}
		if valid, err := s.sessionValid(ctx, sess, now); err != nil || !valid {
			s.endFlow(gen, api.DeviceCancelled, "")
			return
		}
		pair, err := oa.PollDevice(ctx, dc, now)
		var oe *github.OAuthError
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			code := github.OAuthUnexpected
			if errors.As(err, &oe) {
				code = oe.Code
			}
			switch code {
			case github.OAuthPending:
				continue
			case github.OAuthSlowDown, github.OAuthRateLimited:
				g.mu.Lock()
				if f, ok := s.pendingFlow(gen); ok {
					f.intervalS += slowDownStep
				}
				g.mu.Unlock()
				continue
			case github.OAuthUnavailable:
				if transient++; transient < maxTransientPolls {
					continue
				}
				s.endFlow(gen, api.DeviceError, code)
			case github.OAuthExpired:
				s.endFlow(gen, api.DeviceExpired, "")
			case github.OAuthDenied:
				s.endFlow(gen, api.DeviceDenied, "")
			default:
				s.endFlow(gen, api.DeviceError, code)
			}
			s.Log.Info("GitHub device flow ended", "code", code)
			return
		}
		// Stage the pair and verify whose it is before anything uses it.
		cred := appCredential{
			ClientID: app.ClientID, AccessToken: pair.AccessToken, AccessExpiresAt: pair.AccessExpiresAt,
			RefreshToken: pair.RefreshToken, RefreshExpiresAt: pair.RefreshExpiresAt,
		}
		if app.Source == api.AppSourceDashboard {
			cred.UIApp, cred.Slug = true, app.Slug
		}
		client, err := github.New(s.jobs.githubBase, pair.AccessToken, api.Version)
		if err != nil {
			s.endFlow(gen, api.DeviceError, "identity_check_failed")
			return
		}
		user, err := client.User(ctx)
		if err != nil {
			s.endFlow(gen, api.DeviceError, "identity_check_failed")
			s.Log.Warn("GitHub device flow: could not verify the account")
			return
		}
		cred.UserID, cred.Login = user.ID, user.Login
		g.mu.Lock()
		if f, ok := s.pendingFlow(gen); ok {
			f.staged, f.deviceCode, f.userCode, f.state = &cred, "", "", api.DeviceAwaiting
		}
		g.mu.Unlock()
		return
	}
}

func (d *deviceState) unitOr() time.Duration {
	if d.unit > 0 {
		return d.unit
	}
	return time.Second
}

func (s *Server) endFlow(gen uint64, state, code string) {
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	if f := s.gh.device.flow; f != nil && f.gen == gen && f.active() {
		f.end(state, code)
	}
}

// handleDeviceStatus: GET /api/ui/github/device. Local status only.
func (s *Server) handleDeviceStatus(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionHash(r)
	g := s.gh
	g.mu.Lock()
	s.expireLocked(s.Now())
	f := g.device.flow
	out := api.GitHubDeviceStatus{State: api.DeviceNone}
	switch {
	case f == nil:
	case f.session != sess:
		if f.active() {
			out.State = api.DeviceOtherSession
		}
	default:
		out.State, out.Error = f.state, f.errCode
		if f.state == "starting" {
			out.State = api.DevicePending
		}
		if f.active() {
			exp := f.expiresAt.UTC()
			out.ExpiresAt = &exp
		}
		// A reload mid-flow shows the same code again, to this session
		// only. The device code never leaves the server.
		if f.state == api.DevicePending && f.userCode != "" {
			out.UserCode, out.IntervalS = f.userCode, f.intervalS
		}
		if f.state == api.DeviceAwaiting && f.staged != nil {
			out.Login, out.UserID, out.FlowID = f.staged.Login, f.staged.UserID, f.id
			// B2: a pasted Client ID becomes the app only when a person
			// confirms the account. The built-in or server.json app has
			// nothing to choose, so the UI confirms at once.
			out.ConfirmRequired = f.app.Source == api.AppSourceDashboard
		}
	}
	g.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleDeviceCancel: DELETE /api/ui/github/device. Idempotent.
func (s *Server) handleDeviceCancel(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionHash(r)
	s.gh.mu.Lock()
	if f := s.gh.device.flow; f.active() && f.session == sess {
		f.end(api.DeviceCancelled, "")
	}
	s.gh.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// discardSessionFlow ends the flow of a session that logged out.
func (s *Server) discardSessionFlow(sess string) {
	s.gh.mu.Lock()
	defer s.gh.mu.Unlock()
	if f := s.gh.device.flow; f.active() && f.session == sess {
		f.end(api.DeviceCancelled, "")
	}
}

// handleDeviceConfirm: POST /api/ui/github/device/confirm. Publishes the
// staged pair as the new connection in one write, holding the flow lock so a
// cancel, logout or disconnect cannot interleave.
func (s *Server) handleDeviceConfirm(w http.ResponseWriter, r *http.Request) {
	var req api.GitHubDeviceConfirm
	if !readObject(w, r, &req, maxJSONBody) {
		return
	}
	sess := s.sessionHash(r)
	now := s.Now()
	g := s.gh
	g.mu.Lock()
	defer g.mu.Unlock()
	s.expireLocked(now)
	f := g.device.flow
	if f == nil || f.session != sess || f.state != api.DeviceAwaiting || f.staged == nil {
		writeError(w, http.StatusConflict, "conflict", "nothing to confirm")
		return
	}
	// The admin confirms the identity they saw: a stale tab showing another
	// flow's account cannot publish this one.
	if req.FlowID == "" || subtle.ConstantTimeCompare([]byte(req.FlowID), []byte(f.id)) != 1 {
		writeError(w, http.StatusConflict, "conflict", "this confirmation is for another connection attempt; reload")
		return
	}
	if ok, err := s.sessionValid(r.Context(), sess, now); err != nil || !ok {
		f.end(api.DeviceCancelled, "")
		writeError(w, http.StatusUnauthorized, "unauthorized", "log in first")
		return
	}
	staged := *f.staged
	// The app a flow would use now must still be the one this flow used: a
	// server.json change or a newer pasted Client ID in between voids it.
	want, err := s.flowApp(r.Context())
	if err != nil {
		f.end(api.DeviceError, "internal")
		s.internalError(w, r, err)
		return
	}
	if staged.ClientID != want.ClientID {
		f.end(api.DeviceError, "client_id_changed")
		writeError(w, http.StatusConflict, "conflict", "the GitHub App changed; connect again")
		return
	}
	staged.ConnectedAt = now.UTC()
	if _, err := s.publishApp(context.WithoutCancel(r.Context()), staged); err != nil {
		f.end(api.DeviceError, "internal")
		s.internalError(w, r, err)
		return
	}
	f.end(api.DeviceConnected, "")
	// The candidate is now the active app (it lives in the connection).
	if staged.UIApp {
		if err := s.dropCandidateIf(context.WithoutCancel(r.Context()), staged.ClientID); err != nil {
			s.Log.Warn("could not clear the connected GitHub App candidate")
		}
	}
	s.Log.Info("GitHub App connected", "github_user_id", staged.UserID)
	s.onSettingsChanged(r.Context())
	conn, err := s.githubConnectionView(r.Context(), false) // s.gh.mu is held
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, conn)
}
