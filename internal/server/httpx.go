package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Body size limits (SPEC.md §4).
const (
	maxJSONBody      = 64 << 10
	maxHeartbeatBody = 256 << 10
)

// writeJSON writes v as JSON with the given status. It encodes to a buffer
// first, so an encoding failure becomes a 500 envelope rather than a status
// already sent with an empty body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		buf.Reset()
		_ = json.NewEncoder(&buf).Encode(api.ErrorResponse{Error: api.ErrorBody{Code: "internal", Message: "internal error"}})
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// writeError writes the standard error envelope. code is one of:
// bad_request, unauthorized, forbidden, not_found, rate_limited, internal.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, api.ErrorResponse{Error: api.ErrorBody{Code: code, Message: message}})
}

// Shorthands for the common cases.
func badRequest(w http.ResponseWriter, format string, args ...any) {
	writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf(format, args...))
}

func notFound(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "not_found", "not found")
}

// internalError logs err (never the request body) and writes a generic 500.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

// readJSON decodes a JSON body of at most limit bytes into dst and rejects
// trailing data. On failure it has already written a 400.
func readJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "bad_request", "request body too large")
			return false
		}
		badRequest(w, "invalid JSON body")
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		badRequest(w, "invalid JSON body")
		return false
	}
	return true
}

// windows are the accepted values of the `window` query parameter.
var windows = map[string]time.Duration{
	"1h":  time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"14d": 14 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
}

// overviewWindows are the Overview's windows (SPEC.md §7): the shared ones
// plus 90d, which the dashboard offers once job history reaches back
// historyFor90d (Overview.windows) but the API always answers.
var overviewWindows = map[string]time.Duration{
	"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour,
	"14d": 14 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "90d": 90 * 24 * time.Hour,
}

// historyFor90d is how far back job history must reach before the
// Overview offers 90d.
const historyFor90d = 60 * 24 * time.Hour

// offeredWindows are the Overview's windows given the oldest job record.
func offeredWindows(oldest *time.Time, now time.Time) []string {
	out := []string{"1h", "24h", "7d", "14d", "30d"}
	if oldest != nil && !oldest.After(now.Add(-historyFor90d)) {
		out = append(out, "90d")
	}
	return out
}

// parseOverviewWindow is parseWindow for the Overview's windows.
func parseOverviewWindow(w http.ResponseWriter, r *http.Request, def string) (string, time.Duration, bool) {
	name := r.URL.Query().Get("window")
	if name == "" {
		name = def
	}
	d, ok := overviewWindows[name]
	if !ok {
		badRequest(w, "window must be one of 1h, 24h, 7d, 14d, 30d, 90d")
		return "", 0, false
	}
	return name, d, true
}

// parseSampleWindow is parseWindow for answers built from machine samples,
// which are kept 7 days (Capacity): a longer window is refused, never
// quietly answered for 7 days.
func parseSampleWindow(w http.ResponseWriter, r *http.Request, def string) (string, time.Duration, bool) {
	name, d, ok := parseWindow(w, r, def)
	if ok && d > store.SampleRetention {
		badRequest(w, "window must be one of 1h, 24h, 7d: machine samples are kept 7 days")
		return "", 0, false
	}
	return name, d, ok
}

// parseWindow reads ?window=, falling back to def (which must be a valid
// key). On an unknown value it writes a 400 and returns ok=false.
func parseWindow(w http.ResponseWriter, r *http.Request, def string) (name string, d time.Duration, ok bool) {
	name = r.URL.Query().Get("window")
	if name == "" {
		name = def
	}
	d, ok = windows[name]
	if !ok {
		badRequest(w, "window must be one of 1h, 24h, 7d, 14d, 30d")
		return "", 0, false
	}
	return name, d, true
}

// bucketFor is the chart bucket size for a window: 1 min for 1h, 5 min for
// 24h, 1 h for longer windows.
func bucketFor(d time.Duration) time.Duration {
	switch {
	case d <= time.Hour:
		return time.Minute
	case d <= 24*time.Hour:
		return 5 * time.Minute
	default:
		return time.Hour
	}
}
