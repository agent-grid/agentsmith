package cloud

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// Metadata and public keys belong to one configured relying party. A new
// handler (including a restart with a new issuer) starts with empty caches.
type authRouter struct {
	*Server
	oidc oidcCache
}

type authProvider struct {
	name, clientID, clientSecret  string
	authorize, exchange, callback string
}

func (s *Server) authProvider(name string) (authProvider, bool) {
	p := authProvider{name: name, callback: s.Config.Origin + "/auth/" + name + "/callback"}
	if !s.Config.validLogin() || s.Config.agentGridMode() != (name == "agentgrid") {
		return p, false
	}
	switch name {
	case "agentgrid":
		p.clientID, p.clientSecret = s.Config.AgentGridClientID, s.Config.AgentGridClientSecret
		p.authorize = s.Config.AgentGridIssuer + oidcAuthorize
		p.exchange = s.Config.AgentGridIssuer + oidcToken
	case "google":
		p.clientID, p.clientSecret = s.Config.GoogleClientID, s.Config.GoogleClientSecret
		p.authorize = "https://accounts.google.com/o/oauth2/v2/auth"
		p.exchange = "https://oauth2.googleapis.com/token"
	case "github":
		p.clientID, p.clientSecret = s.Config.GitHubClientID, s.Config.GitHubClientSecret
		p.authorize = "https://github.com/login/oauth/authorize"
		p.exchange = "https://github.com/login/oauth/access_token"
	default:
		return p, false
	}
	return p, true
}

func authChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func authNonce(verifier string) string {
	return digest("google-oidc-nonce:" + verifier)
}

// An ambient cookie alone must not let another site initiate a link. In
// particular, a Lax cookie is sent even for cross-site top-level navigation.
func (s *Server) authSameOrigin(r *http.Request) bool {
	if len(r.Header.Values("Origin")) > 1 || len(r.Header.Values("Sec-Fetch-Site")) > 1 ||
		(len(r.Header.Values("Origin")) == 1 && r.Header.Get("Origin") != s.Config.Origin) {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}
	u, err := url.Parse(r.Referer())
	return r.Header.Get("Origin") == s.Config.Origin || (err == nil && u.Scheme+"://"+u.Host == s.Config.Origin)
}

func (s *authRouter) authStart(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authProvider(r.PathValue("provider"))
	if !ok {
		fail(w, 404, "not_found")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if r.Method != http.MethodGet || err != nil || len(q["intent"]) != 1 {
		fail(w, 400, "invalid_intent")
		return
	}
	intent := q.Get("intent")
	if intent == "link" && p.name == "agentgrid" {
		fail(w, 400, "invalid_intent")
		return
	}
	now := s.Now()
	a, err := s.authLookup(s.DB, r, now.Unix())
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		fail(w, 500, "internal")
		return
	}
	var sessionID string
	switch intent {
	case "login":
		if err == nil {
			// A second tab may have signed in since this page was rendered.
			// Do not rotate a session or create another provider challenge.
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
	case "link", "reauth":
		if err != nil {
			fail(w, 401, "unauthorized")
			return
		}
		if !s.authSameOrigin(r) {
			fail(w, 403, "forbidden")
			return
		}
		if intent == "link" && !a.fresh(now.Unix()) {
			fail(w, 403, "reauth_required")
			return
		}
		sessionID = a.ID
	default:
		fail(w, 400, "invalid_intent")
		return
	}
	ctx := r.Context()
	if p.name == "agentgrid" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if !s.discover(ctx) {
			fail(w, 503, "auth_unavailable")
			return
		}
		now = s.Now()
	}
	// No pending login needs a server-side plaintext secret. The browser
	// holds the PKCE verifier in a short-lived HttpOnly cookie.
	state, verifier := secret(), secret()
	err = s.saveChallenge(ctx, now, p.name, intent, sessionID, s.Config.authHash(state), digest(verifier))
	if errors.Is(err, errCloudFull) {
		w.Header().Set("Retry-After", "30")
		fail(w, 503, "capacity")
		return
	}
	if err != nil {
		fail(w, 500, "internal")
		return
	}
	params := url.Values{
		"client_id": {p.clientID}, "redirect_uri": {p.callback}, "response_type": {"code"},
		"state": {state}, "code_challenge": {authChallenge(verifier)}, "code_challenge_method": {"S256"},
	}
	switch p.name {
	case "agentgrid":
		params.Set("scope", "openid")
		params.Set("nonce", oidcNonce(verifier))
		if intent == "reauth" {
			params.Set("prompt", "login")
		}
	case "google":
		params.Set("prompt", "select_account")
		params.Set("scope", "openid email")
		params.Set("nonce", authNonce(verifier))
	case "github":
		params.Set("prompt", "select_account")
	}
	setAuthCookie(w, authFlowCookie, verifier, authFlowLifetime)
	http.Redirect(w, r, p.authorize+"?"+params.Encode(), http.StatusFound)
}

type authFlow struct {
	stateHash, intent, sessionID string
	expiresAt                    int64
}

func (s *Server) flowSession(f authFlow, q authQuerier, r *http.Request, now int64) (authSession, bool) {
	a, err := s.authLookup(q, r, now)
	if f.intent == "login" {
		return a, errors.Is(err, sql.ErrNoRows) && f.sessionID == ""
	}
	return a, err == nil && a.ID == f.sessionID
}

func (s *authRouter) authCallback(w http.ResponseWriter, r *http.Request) {
	// Never reflect codes, upstream diagnostics, or arbitrary return URLs.
	redirect := func(reason string) {
		path := "/"
		if reason != "" {
			path += "?auth=" + reason
		}
		http.Redirect(w, r, path, http.StatusSeeOther)
	}
	p, ok := s.authProvider(r.PathValue("provider"))
	q, err := url.ParseQuery(r.URL.RawQuery)
	verifier := authCookieValue(r, authFlowCookie)
	if r.Method != http.MethodGet || !ok || err != nil || len(q["state"]) != 1 || q.Get("state") == "" || verifier == "" {
		redirect("invalid")
		return
	}
	// Atomically claim even a denial. Keep the row until finalization so
	// session revocation and unlink can fence an exchange in progress.
	now := s.Now().Unix()
	f := authFlow{stateHash: s.Config.authHash(q.Get("state"))}
	err = s.DB.QueryRowContext(r.Context(), `UPDATE auth_challenges SET consumed=1
        WHERE state_hash=? AND browser_hash=? AND provider=? AND expires_at>? AND consumed=0
        RETURNING intent,coalesce(session_id,''),expires_at`, f.stateHash, digest(verifier), p.name, now).Scan(&f.intent, &f.sessionID, &f.expiresAt)
	if err != nil {
		redirect("invalid")
		return
	}
	clearAuthCookie(w, authFlowCookie)
	// Failed or denied exchanges cannot be retried. Release their receipts
	// promptly as well as retaining the expiry sweep for interrupted calls.
	finalized := false
	defer func() {
		if finalized {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		_, _ = s.DB.ExecContext(ctx, "DELETE FROM auth_challenges WHERE state_hash=? AND consumed=1", f.stateHash)
	}()
	a, ok := s.flowSession(f, s.DB, r, now)
	if !ok || (p.name == "agentgrid" && (f.intent != "login" && f.intent != "reauth" ||
		q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != s.Config.AgentGridIssuer))) {
		redirect("invalid")
		return
	}
	if f.intent == "link" && !a.fresh(now) {
		redirect("reauth")
		return
	}
	if q.Has("error") {
		redirect("cancelled")
		return
	}
	if len(q["code"]) != 1 || q.Get("code") == "" {
		redirect("invalid")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var subject string
	var authenticated int64
	if p.name == "agentgrid" {
		subject, authenticated, ok = s.agentGridSubject(ctx, p, q.Get("code"), verifier, f)
	} else {
		subject, ok = s.authSubject(ctx, p, q.Get("code"), verifier)
		authenticated = s.Now().Unix()
	}
	if !ok {
		redirect("failed")
		return
	}
	token, lifetime, err := s.finishAuth(r, f, p.name, subject, authenticated)
	switch {
	case errors.Is(err, errCloudFull):
		w.Header().Set("Retry-After", "30")
		fail(w, 503, "capacity")
	case errors.Is(err, errIdentityConflict):
		redirect("conflict")
	case errors.Is(err, sql.ErrNoRows):
		redirect("invalid")
	case err != nil:
		redirect("failed")
	default:
		finalized = true
		setAuthCookie(w, authCookie, token, lifetime)
		redirect("")
	}
}

var errIdentityConflict = errors.New("identity conflict")

func (s *Server) finishAuth(r *http.Request, f authFlow, provider, subject string, authenticated int64) (string, time.Duration, error) {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	now := s.Now()
	var claimed int
	if err := tx.QueryRowContext(ctx, `DELETE FROM auth_challenges WHERE state_hash=? AND consumed=1 AND expires_at>? RETURNING 1`, f.stateHash, now.Unix()).Scan(&claimed); err != nil {
		return "", 0, err
	}
	a, ok := s.flowSession(f, tx, r, now.Unix())
	if !ok || (f.intent == "link" && !a.fresh(now.Unix())) {
		return "", 0, sql.ErrNoRows
	}

	var userID string
	err = tx.QueryRowContext(ctx, `SELECT user_id FROM identities WHERE provider=? AND subject=?`, provider, subject).Scan(&userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	expires := now.Add(authLifetime).Unix()
	switch f.intent {
	case "login":
		if errors.Is(err, sql.ErrNoRows) {
			if s.pressure.storageFull.Load() {
				return "", 0, errCloudFull
			}
			userID = randomID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,created_at) VALUES(?,?)`, userID, now.Unix()); err != nil {
				return "", 0, err
			}
			if err := addAuthIdentity(ctx, tx, userID, provider, subject); err != nil {
				return "", 0, err
			}
			if err := ensureWorkspace(ctx, tx, userID, now.Unix()); err != nil {
				return "", 0, err
			}
		} else if s.pressure.storageFull.Load() {
			if err := makeSessionRoom(ctx, tx, userID); err != nil {
				return "", 0, err
			}
		}
	case "link":
		if s.pressure.storageFull.Load() {
			return "", 0, errCloudFull
		}
		// No merging, provider replacement, or implicit elevation from
		// authenticating with an identity that wasn't previously trusted.
		if userID != "" {
			return "", 0, errIdentityConflict
		}
		userID = a.userID
		if err := addAuthIdentity(ctx, tx, userID, provider, subject); err != nil {
			return "", 0, err
		}
		authenticated, expires = a.authenticatedAt, a.ExpiresAt
	case "reauth":
		if userID != a.userID {
			return "", 0, errIdentityConflict
		}
		expires = a.ExpiresAt
	default:
		return "", 0, sql.ErrNoRows
	}
	if a.ID != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, a.ID); err != nil {
			return "", 0, err
		}
	}
	token, err := s.Config.newAuthSession(ctx, tx, userID, now.Unix(), expires, authenticated)
	if err != nil {
		return "", 0, err
	}
	return token, time.Duration(expires-now.Unix()) * time.Second, tx.Commit()
}

func addAuthIdentity(ctx context.Context, tx *sql.Tx, userID, provider, subject string) error {
	var id string
	err := tx.QueryRowContext(ctx, `INSERT INTO identities(user_id,provider,subject) VALUES(?,?,?)
        ON CONFLICT DO NOTHING RETURNING user_id`, userID, provider, subject).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return errIdentityConflict
	}
	return err
}
