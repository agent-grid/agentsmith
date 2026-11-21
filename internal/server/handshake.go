package server

// Version handshake (SPEC.md §9.1, issue #77): the protocol window on enroll
// and heartbeat, the 426 reply, GET /api/agent/v1/info and the read-only
// credential check, and the agent fields of Machine and Overview.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/version"
)

// demoServerVersion stands in for an unordered build version (a dev build)
// under --demo, so the demo fleet can show every drift marker.
const demoServerVersion = "v0.4.0"

// buildVersion is the server's build version as agents and the dashboard see
// it: api.Version, except a dev build under --demo.
func (s *Server) buildVersion() string {
	if s.Cfg.Demo && !version.Orderable(api.Version) {
		return demoServerVersion
	}
	return api.Version
}

// serverInfo is this server's build version and protocol window.
func (s *Server) serverInfo() api.ServerInfo {
	return api.ServerInfo{Version: s.buildVersion(), ProtocolVersion: api.ProtocolVersion, ProtocolMin: api.ProtocolMin}
}

// readRawObject reads a body of at most limit bytes that must be one JSON
// object, and returns it with its top-level members. On failure it has
// written a 400 (or 413 for an oversized body).
func readRawObject(w http.ResponseWriter, r *http.Request, limit int64) (json.RawMessage, map[string]json.RawMessage, bool) {
	var raw json.RawMessage
	if !readJSON(w, r, &raw, limit) {
		return nil, nil, false
	}
	if t := bytes.TrimLeft(raw, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		badRequest(w, "request body must be a JSON object")
		return nil, nil, false
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		badRequest(w, "invalid JSON body")
		return nil, nil, false
	}
	return raw, members, true
}

// envelopeProtocol reads the frozen envelope's protocol_version: absent or 0
// is legacy (1); otherwise a non-negative integer literal. ok is false for any
// other type or value (null included), which is a 400.
func envelopeProtocol(members map[string]json.RawMessage) (int, bool) {
	v, present := members["protocol_version"]
	if !present {
		return 1, true
	}
	t := string(bytes.TrimSpace(v))
	// Only a plain decimal integer literal: no fraction, exponent or sign.
	if t == "" || len(t) > 9 {
		return 0, false
	}
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(t)
	if err != nil {
		return 0, false
	}
	if n == 0 {
		n = 1
	}
	return n, true
}

// windowReason is "" inside the window, else the 426 reason.
func windowReason(protocol int) string {
	switch {
	case protocol < api.ProtocolMin:
		return api.ReasonAgentTooOld
	case protocol > api.ProtocolVersion:
		return api.ReasonAgentTooNew
	}
	return ""
}

// writeUpgradeRequired writes the fixed 426 body. The message is a template
// filled with integers and this server's own version; nothing the agent sent
// is echoed.
func writeUpgradeRequired(w http.ResponseWriter, info api.ServerInfo, reason string, protocol int) {
	var msg string
	if reason == api.ReasonAgentTooOld {
		msg = fmt.Sprintf("agent protocol %d is older than this server accepts (%d to %d); upgrade the agent to server version %s",
			protocol, info.ProtocolMin, info.ProtocolVersion, version.Untrusted(info.Version))
	} else {
		msg = fmt.Sprintf("agent protocol %d is newer than this server accepts (%d to %d); upgrade the server, or run agentsmith upgrade --allow-downgrade on the machine",
			protocol, info.ProtocolMin, info.ProtocolVersion)
	}
	writeJSON(w, http.StatusUpgradeRequired, api.UpgradeRequired{
		Error:  api.ErrorBody{Code: "upgrade_required", Message: msg},
		Reason: reason, Server: info,
	})
}

// refusedAgentVersion reads host.agent_version from a refused heartbeat when
// it is a string of at most maxString bytes. Any other host shape is ignored.
func refusedAgentVersion(members map[string]json.RawMessage) *string {
	host, ok := members["host"]
	if !ok {
		return nil
	}
	var h map[string]json.RawMessage
	if json.Unmarshal(host, &h) != nil {
		return nil
	}
	var v string
	if raw, ok := h["agent_version"]; !ok || json.Unmarshal(raw, &v) != nil || len(v) > maxString {
		return nil
	}
	return &v
}

// handleInfo: GET /api/agent/v1/info (no auth). Independent of dist/.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.serverInfo())
}

// handleCredential: GET /api/agent/v1/credential. A read-only check of the
// bearer credential: it writes nothing (no last_seen_at, host facts,
// snapshot, refusal or drain effect) and tells the credential only what its
// own heartbeat status already would.
func (s *Server) handleCredential(w http.ResponseWriter, r *http.Request) {
	id, ok := s.agentMachine(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.CredentialCheck{MachineID: id, Server: s.serverInfo()})
}

// agentInfo is Machine.agent for a stored machine. Drift is the comparison
// of the two build version strings; when that cannot order them (unknown or
// different) but the agent speaks an older protocol than this server, the
// agent is certainly behind.
func (s *Server) agentInfo(m store.MachineRow) api.AgentInfo {
	protocol := max(m.ProtocolVersion, 1)
	drift := version.Compare(m.Host.AgentVersion, s.buildVersion())
	if (drift == api.DriftUnknown || drift == api.DriftDifferent) && protocol < api.ProtocolVersion {
		drift = api.DriftBehind
	}
	return api.AgentInfo{
		Version:         m.Host.AgentVersion,
		ProtocolVersion: protocol,
		Drift:           drift,
		Rejected:        m.Rejected,
	}
}

// agentCounts is Overview.agents over machines that are not revoked. One
// machine can be in two counts (behind and refused).
func (s *Server) agentCounts(rows []store.MachineRow) api.AgentCounts {
	var c api.AgentCounts
	for _, m := range rows {
		switch s.agentInfo(m).Drift {
		case api.DriftBehind:
			c.Behind++
		case api.DriftAhead:
			c.Ahead++
		}
		if m.Rejected != nil {
			c.Rejected++
		}
	}
	return c
}

// logOutOfWindow logs each machine whose last reported protocol is outside
// this server's window (called at start).
func (s *Server) logOutOfWindow(rows []store.MachineRow) {
	for _, m := range rows {
		if reason := windowReason(max(m.ProtocolVersion, 1)); reason != "" {
			s.Log.Warn("machine agent protocol is outside this server's window; its heartbeats will be refused",
				"machine_id", m.ID, "agent_protocol", m.ProtocolVersion, "reason", reason,
				"protocol_min", api.ProtocolMin, "protocol_version", api.ProtocolVersion)
		}
	}
}
