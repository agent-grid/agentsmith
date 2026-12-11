package server

// UI API for MCP API tokens (SPEC.md §5.5): the Settings card "Connect an
// agent" lists, creates and revokes MCP tokens.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// apiTokenNewFor is how long the card marks a token as new.
const apiTokenNewFor = 24 * time.Hour

func (s *Server) initAPITokenUI() {
	s.mux.HandleFunc("PUT /api/ui/settings/mcp-operate", s.requireSession(s.handleMCPOperateUpdate))
	s.mux.HandleFunc("GET /api/ui/api-tokens", s.requireSession(s.handleAPITokenList))
	s.mux.HandleFunc("POST /api/ui/api-tokens", s.requireSession(s.handleAPITokenCreate))
	s.mux.HandleFunc("DELETE /api/ui/api-tokens/{id}", s.requireSession(s.handleAPITokenRevoke))
}

func apiTokenView(t store.APITokenRow, now time.Time) api.APIToken {
	return api.APIToken{
		ID: t.ID, Name: t.Name, Scope: t.Scope, Tools: t.Tools, CreatedAt: t.CreatedAt, ExpiresAt: t.ExpiresAt,
		LastUsedAt: t.LastUsedAt, LastUsedIP: t.LastUsedIP, State: apiTokenState(t, now),
		New: t.RevokedAt == nil && now.Sub(t.CreatedAt) < apiTokenNewFor,
	}
}

func (s *Server) mcpURL() string { return strings.TrimRight(s.Cfg.PublicURL, "/") + "/mcp" }

// handleAPITokenList: GET /api/ui/api-tokens.
func (s *Server) handleAPITokenList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.Store.ListAPITokens(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	now := s.Now()
	out := api.List[api.APIToken]{Items: []api.APIToken{}}
	for _, t := range rows {
		out.Items = append(out.Items, apiTokenView(t, now))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAPITokenCreate: POST /api/ui/api-tokens body APITokenCreate. The
// admin password is checked again, under the login limiter, so a stolen
// session alone cannot mint a token.
func (s *Server) handleAPITokenCreate(w http.ResponseWriter, r *http.Request) {
	var req api.APITokenCreate
	hash := s.confirmedPasswordHash(w, r, func() bool { return readObject(w, r, &req, maxJSONBody) },
		func() string { return req.Password }, "api token create")
	if hash == "" {
		return
	}
	row, tok, err := s.createAPIToken(r.Context(), req, store.ActorDashboard, hash)
	var ie *apiTokenInputError
	switch {
	case errors.As(err, &ie):
		badRequest(w, "%s", ie.msg)
		return
	case errors.Is(err, store.ErrMCPOperateDisabled):
		badRequest(w, "MCP operate is disabled.")
		return
	case errors.Is(err, store.ErrPasswordChanged):
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
		return
	case errors.Is(err, store.ErrTooManyAPITokens):
		writeError(w, http.StatusConflict, "conflict", "Too many active tokens; revoke one first.")
		return
	case errors.Is(err, store.ErrAPITokenRate):
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "Too many tokens created in the last hour; try again later.")
		return
	case err != nil:
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.APITokenCreated{APIToken: apiTokenView(row, s.Now()), Token: tok, MCPURL: s.mcpURL()})
}

// handleAPITokenRevoke: DELETE /api/ui/api-tokens/{id}; 204, idempotent.
func (s *Server) handleAPITokenRevoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !strings.HasPrefix(id, "tk_") || len(id) > 64 {
		notFound(w)
		return
	}
	if err := s.Store.RevokeAPIToken(r.Context(), id, s.Now(), store.ActorDashboard); err != nil {
		s.internalError(w, r, err)
		return
	}
	s.Log.Info("api token revoked", "token_id", id, "actor", store.ActorDashboard)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMCPOperateUpdate(w http.ResponseWriter, r *http.Request) {
	var req api.MCPOperateUpdate
	hash := s.confirmedPasswordHash(w, r, func() bool { return readObject(w, r, &req, maxJSONBody) },
		func() string { return req.Password }, "mcp operate update")
	if hash == "" {
		return
	}
	if req.Enabled == nil {
		badRequest(w, "mcp_operate must be a boolean")
		return
	}
	err := s.Store.SetMCPOperate(r.Context(), *req.Enabled, store.ActorDashboard, hash, s.Now())
	switch {
	case errors.Is(err, store.ErrPasswordChanged):
		writeError(w, http.StatusUnauthorized, "unauthorized", "The admin password changed; sign in again.")
	case err != nil:
		s.internalError(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// passwordConfirmed reads the JSON body into req and checks the admin
// password it carries (password(req)), with the login rate limit. It
// answers the request itself and returns false on any failure.
func (s *Server) passwordConfirmed(w http.ResponseWriter, r *http.Request, req any, password func() string, what string) bool {
	return s.checkPassword(w, r, func() bool { return readObject(w, r, req, maxJSONBody) }, password, what)
}

// checkPassword is passwordConfirmed for a body already read: read (which
// may be nil) runs under the login limiter before the check.
func (s *Server) checkPassword(w http.ResponseWriter, r *http.Request, read func() bool, password func() string, what string) bool {
	return s.confirmedPasswordHash(w, r, read, password, what) != ""
}

// confirmedPasswordHash returns the verified hash for a transactional recheck.
func (s *Server) confirmedPasswordHash(w http.ResponseWriter, r *http.Request, read func() bool, password func() string, what string) string {
	ip, now := clientIP(r), s.Now()
	ok, retry := s.fleet.logins.admit(ip, now)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many wrong passwords; try again later")
		return ""
	}
	failed := false
	defer func() { s.fleet.logins.done(ip, failed, s.Now()) }()
	if read != nil && !read() {
		return ""
	}
	hash, found, err := s.Store.AdminPasswordHash(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return ""
	}
	pw := password()
	match := false
	if found && len(pw) <= 72 {
		match = bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
	} else {
		_ = bcrypt.CompareHashAndPassword(noPasswordHash(), []byte(pw))
	}
	if !match {
		failed = true
		s.Log.Warn(what+": wrong password", "ip", ip)
		writeError(w, http.StatusUnauthorized, "wrong_password", "Wrong admin password.")
		return ""
	}
	return hash
}
