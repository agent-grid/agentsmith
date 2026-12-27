package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Body size limits (SPEC.md §4).
const (
	maxJSONBody      = 64 << 10
	maxSettingsBody  = 1 << 20 // a full price list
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

// The store reads through last (inclusive). Durations, drains and bucket
// overlaps use to instead. Only a preset includes events at to itself.
type overviewWindow struct {
	name, sampleWindow    string
	from, to, last        time.Time
	sampleFrom, queueFrom time.Time
	archiveTo             time.Time // zero unless the selection contains a whole UTC hour that starts before the raw cutoff
	bucket                time.Duration
	custom                *api.OverviewRange
}

func presetOverviewWindow(name string, d time.Duration, now time.Time) overviewWindow {
	now = now.UTC().Truncate(time.Second)
	return newOverviewWindow(name, now.Add(-d), now, now)
}

func newOverviewWindow(name string, from, to, now time.Time) overviewWindow {
	d := to.Sub(from)
	cut := now.Truncate(time.Second).Add(-store.SampleRetention)
	// A retained queue reading just before from may still cover it.
	w := overviewWindow{name: name, from: from, to: to, last: to, sampleFrom: maxTime(from, cut),
		queueFrom: maxTime(from.Add(-queueSampleSpanMax), cut), bucket: bucketFor(d)}
	w.sampleWindow, _ = sampleSpan(name, d)
	// The janitor may already have archived part of the hour at cut.
	// Read that part too when the entire hour fits in the selection.
	afterCut := cut.Add(-time.Second).Truncate(time.Hour).Add(time.Hour)
	if end := minTime(to, afterCut).Truncate(time.Hour); !end.Add(-time.Hour).Before(from) {
		w.archiveTo = end
	}
	switch {
	case d > 30*24*time.Hour:
		w.bucket = 6 * time.Hour
	case d > 14*24*time.Hour:
		w.bucket = 3 * time.Hour
	case d > store.SampleRetention || !w.archiveTo.IsZero():
		w.bucket = time.Hour
	case name == "custom":
		w.bucket = customOverviewBucket(d)
	}
	if name == "custom" {
		w.last, w.sampleWindow = to.Add(-time.Second), name
		w.custom = &api.OverviewRange{From: from, To: to, StepS: int(w.bucket / time.Second)}
		if w.sampleFrom.Before(to) {
			w.custom.SampleFrom = new(w.sampleFrom)
		}
	}
	return w
}

// Only the grid moves. Queries still start at from and the first bucket
// is clipped there, even when the archive has no rows.
func (w overviewWindow) origin(step time.Duration) time.Time {
	if !w.archiveTo.IsZero() {
		return w.from.Truncate(step)
	}
	return w.from
}

func parseOverviewWindow(w http.ResponseWriter, r *http.Request, now time.Time) (overviewWindow, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		badRequest(w, "invalid overview query")
		return overviewWindow{}, false
	}
	if !q.Has("from") && !q.Has("to") {
		name := q.Get("window")
		if name == "" {
			name = "24h"
		}
		d, ok := overviewWindows[name]
		if !ok {
			badRequest(w, "window must be one of 1h, 24h, 7d, 14d, 30d, 90d")
			return overviewWindow{}, false
		}
		return presetOverviewWindow(name, d, now), true
	}
	if q.Has("window") || len(q["from"]) != 1 || len(q["to"]) != 1 {
		badRequest(w, "provide from and to once each, without window")
		return overviewWindow{}, false
	}
	// Parse alone also accepts fractional seconds and non-UTC offsets.
	parse := func(v string) (time.Time, bool) {
		t, err := time.Parse(time.RFC3339, v)
		return t, err == nil && t.UTC().Format(time.RFC3339) == v
	}
	from, fromOK := parse(q.Get("from"))
	to, toOK := parse(q.Get("to"))
	// The store uses Go's zero time for an open bound. Dashboard history
	// uses Unix timestamps and can never predate the epoch.
	if !fromOK || !toOK || from.Unix() < 0 {
		badRequest(w, "use whole-second RFC 3339 UTC times ending in Z from 1970 onward")
		return overviewWindow{}, false
	}
	d := to.Sub(from)
	if d < 10*time.Second || d > store.OverviewRetention || to.After(now) {
		badRequest(w, "range must last 10 seconds to 90 days and end no later than now")
		return overviewWindow{}, false
	}
	return newOverviewWindow("custom", from, to, now), true
}

func customOverviewBucket(d time.Duration) time.Duration {
	switch {
	case d <= 30*time.Minute:
		return 10 * time.Second
	case d <= 4*time.Hour:
		return time.Minute
	case d <= 24*time.Hour:
		return 5 * time.Minute
	case d <= 3*24*time.Hour:
		return 15 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// sampleSpan is the span an answer built from machine samples (kept 7
// days) can cover for a window: the window itself up to 7d, else 7d. The
// answer reports it beside the window asked for, never in its place.
func sampleSpan(window string, d time.Duration) (string, time.Duration) {
	if d > store.SampleRetention {
		return "7d", store.SampleRetention
	}
	return window, d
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
