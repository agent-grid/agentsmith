package server

// The MCP endpoint (SPEC.md §5.5): POST /mcp with an API token
// (ask_). The protocol lives in internal/mcp; this file authenticates the
// request, applies the HTTP-level checks and limits, and owns the token
// lifecycle. The tools are in mcp_tools.go.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// apiTokenPrefix marks an MCP API token.
const apiTokenPrefix = "ask_"

// Demo tokens live for one day, with at most three active at once.
const (
	demoMaxAPITokens = 3
	demoAPITokenTTL  = 24 * time.Hour
	maxAPITokenName  = 64
)

// mcpState is the MCP server and its limiters.
type mcpState struct {
	srv    *mcp.Server
	limits *mcp.Limits
}

func (s *Server) initMCP() {
	limits := mcp.NewLimits()
	s.mcp = &mcpState{limits: limits, srv: &mcp.Server{
		Name: "agentsmith", Version: api.Version, Limits: limits,
		Log: func() *slog.Logger { return s.Log }, Now: func() time.Time { return s.Now() },
		Tools: s.mcpTools(),
	}}
	// Every method reaches the handler, so GET and DELETE get 405 with Allow.
	s.mux.HandleFunc("/mcp", s.handleMCP)
	s.initAPITokenUI()
}

// handleMCP: /mcp. The checks run cheapest first, and a token is looked up
// only after the request passes the browser and transport checks.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// A token is never taken from a URL, and the query is never logged.
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeMCPError(w, http.StatusBadRequest, "no query string; send the token in the Authorization header")
		return
	}
	if s.Cfg.transportRefused() {
		writeMCPError(w, http.StatusForbidden, "this dashboard has not approved plain HTTP; serve it over https or approve plain HTTP on an encrypted network")
		return
	}
	// v1 serves no browser client: any Origin or Sec-Fetch-Site is refused,
	// which also covers DNS rebinding and cross-site requests.
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		writeMCPError(w, http.StatusForbidden, "browser requests are refused; use an MCP client")
		return
	}
	if !mcp.CheckRequest(w, r) {
		return
	}
	now := s.Now()
	key := mcp.AddrKey(clientIP(r))
	// The token is looked up even for a blocked address, so a valid token
	// is always served: only failures are limited, and an attacker sharing
	// an address (a NAT, a proxy, an IPv6 /64) cannot lock a real client
	// out. A bad token from a blocked address gets 429, not 401, and is not
	// counted again. Guessing stays bounded: 256-bit tokens, one hash lookup.
	tok, ok := s.mcpToken(r, now)
	if !ok {
		if blocked, retry := s.mcp.limits.AuthBlocked(key, now); blocked {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeMCPError(w, http.StatusTooManyRequests, "too many failed authentications; try again later")
			return
		}
		s.mcp.limits.AuthFailed(key, now)
		w.Header().Set("WWW-Authenticate", `Bearer realm="agentsmith", error="invalid_token"`)
		writeMCPError(w, http.StatusUnauthorized, "missing, unknown, expired or revoked API token")
		return
	}
	release, ok := s.mcp.limits.Acquire(tok.ID)
	if !ok {
		w.Header().Set("Retry-After", "1")
		writeMCPError(w, http.StatusTooManyRequests, "too many requests in flight; wait for one to finish")
		return
	}
	defer release()
	if err := s.Store.TouchAPIToken(r.Context(), tok.ID, now, clientIP(r)); err != nil {
		s.Log.Warn("api token last_used_at not recorded", "token_id", tok.ID, "err", err)
	}
	principal := mcp.Principal{TokenID: tok.ID}
	if tok.Scope == store.APIScopeOperate && len(tok.Tools) > 0 {
		enabled, err := s.Store.MCPOperateEnabled(r.Context())
		if err != nil {
			s.Log.Warn("mcp operate setting lookup failed", "err", err)
		} else if enabled {
			principal.OperateTools = tok.Tools
		}
	}
	s.mcp.srv.Serve(w, r, principal)
}

// mcpToken authenticates the request by its bearer API token. Only ask_
// counts: the session cookie is ignored, and asa_, asj_, asc_ or asr_ are
// refused like an unknown token.
func (s *Server) mcpToken(r *http.Request, now time.Time) (store.APITokenRow, bool) {
	auth := r.Header.Get("Authorization")
	scheme, tok, found := strings.Cut(auth, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return store.APITokenRow{}, false
	}
	tok = strings.TrimSpace(tok)
	if !strings.HasPrefix(tok, apiTokenPrefix) || len(tok) < 32 || len(tok) > 128 {
		return store.APITokenRow{}, false
	}
	row, ok, err := s.Store.APITokenByHash(r.Context(), hashToken(tok), now)
	if err != nil {
		s.Log.Error("api token lookup failed", "err", err)
		return store.APITokenRow{}, false
	}
	return row, ok && (row.Scope == store.APIScopeRead || row.Scope == store.APIScopeOperate)
}

func writeMCPError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": mcp.CodeInvalidRequest, "message": msg},
	})
}

// apiTokenInputError is a bad create request (400).
type apiTokenInputError struct{ msg string }

func (e *apiTokenInputError) Error() string { return e.msg }

// checkAPITokenName applies the free-text rules (SPEC.md §4.2): 1–64 bytes,
// printable, no bidi or invisible characters.
func checkAPITokenName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > maxAPITokenName {
		return "", &apiTokenInputError{"name must be 1-64 bytes"}
	}
	if mcp.Clean(name) != name {
		return "", &apiTokenInputError{"name must be printable text without control, bidi or invisible characters"}
	}
	return name, nil
}

// createAPIToken validates and stores a new token. The bearer is shown once
// and only its hash is stored.
func (s *Server) createAPIToken(ctx context.Context, req api.APITokenCreate, actor, passwordHash string) (store.APITokenRow, string, error) {
	name, err := checkAPITokenName(req.Name)
	if err != nil {
		return store.APITokenRow{}, "", err
	}
	scope, days := req.Scope, req.ExpiresDays
	if scope == "" {
		scope = store.APIScopeRead
	}
	switch scope {
	case store.APIScopeRead:
		if len(req.Tools) != 0 {
			return store.APITokenRow{}, "", &apiTokenInputError{"read tokens cannot grant operate tools"}
		}
		if days == 0 {
			days = 90
		}
		if days != 30 && days != 90 && days != 365 {
			return store.APITokenRow{}, "", &apiTokenInputError{"read token expiry must be 30, 90 or 365 days"}
		}
	case store.APIScopeOperate:
		if days == 0 {
			days = 7
		}
		if days != 7 && days != 30 {
			return store.APITokenRow{}, "", &apiTokenInputError{"operate token expiry must be 7 or 30 days"}
		}
		if len(req.Tools) == 0 {
			return store.APITokenRow{}, "", &apiTokenInputError{"operate tokens must grant at least one tool"}
		}
		for i, tool := range req.Tools {
			if !mcp.IsOperateTool(tool) || slices.Contains(req.Tools[:i], tool) {
				return store.APITokenRow{}, "", &apiTokenInputError{"tools must be distinct operate tool names"}
			}
		}
	default:
		return store.APITokenRow{}, "", &apiTokenInputError{"scope must be read or operate"}
	}
	tok, err := newToken(apiTokenPrefix)
	if err != nil {
		return store.APITokenRow{}, "", err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return store.APITokenRow{}, "", err
	}
	now := s.Now().UTC().Truncate(time.Second)
	row := store.APITokenRow{
		ID: "tk_" + hex.EncodeToString(b), Name: name, Scope: scope, Tools: req.Tools,
		CreatedAt: now, ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour),
	}
	maxActive := store.MaxActiveAPITokens
	if s.Cfg.Demo {
		maxActive = demoMaxAPITokens
		row.ExpiresAt = now.Add(demoAPITokenTTL)
	}
	if err := s.Store.CreateAPITokenWithPolicy(ctx, row, hashToken(tok), actor, passwordHash, maxActive); err != nil {
		return store.APITokenRow{}, "", err
	}
	s.Log.Info("api token created", "token_id", row.ID, "scope", scope, "expires_days", days, "actor", actor)
	return row, tok, nil
}

// apiTokenState is active, expired or revoked.
func apiTokenState(t store.APITokenRow, now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case !now.Before(t.ExpiresAt):
		return "expired"
	}
	return "active"
}
