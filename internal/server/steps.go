package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// slowRequest: an overview build or MCP tool call that takes longer than
// this logs one line with how long each of its steps took (issue #189). A
// variable only so a test can lower it.
var slowRequest = time.Second

// stepTimer records how long each step of one request takes. Step names are
// fixed strings in the code: no repo, job, runner or machine name is ever
// one, so the line carries none. It measures wall time (time.Now), never
// the server's clock, which tests fake.
type stepTimer struct {
	mu          sync.Mutex
	what        string
	start, last time.Time
	order       []string
	ms          map[string]time.Duration
}

type stepKey struct{}

// withSteps starts a step timer for a request named what (a fixed string:
// "overview 24h", "mcp capacity"), unless ctx already carries one: then the
// steps of a nested build (the overview inside fleet_summary) go into the
// outer request's line. done logs the line when the whole was slow.
func (s *Server) withSteps(ctx context.Context, what string) (context.Context, func()) {
	if _, ok := ctx.Value(stepKey{}).(*stepTimer); ok {
		return ctx, func() {}
	}
	now := time.Now()
	t := &stepTimer{what: what, start: now, last: now, ms: map[string]time.Duration{}}
	return context.WithValue(ctx, stepKey{}, t), func() { t.done(s.Log) }
}

// step ends the current step of ctx's request under name: the time since
// the previous step (or the start) is added to it. A no-op without a timer.
func step(ctx context.Context, name string) {
	t, ok := ctx.Value(stepKey{}).(*stepTimer)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if _, seen := t.ms[name]; !seen {
		t.order = append(t.order, name)
	}
	t.ms[name] += now.Sub(t.last)
	t.last = now
}

// line is the steps as "name=12ms name=340ms", in first-seen order.
func (t *stepTimer) line() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	parts := make([]string, 0, len(t.order))
	for _, n := range t.order {
		parts = append(parts, fmt.Sprintf("%s=%dms", n, t.ms[n].Milliseconds()))
	}
	return strings.Join(parts, " ")
}

func (t *stepTimer) done(log *slog.Logger) {
	total := time.Since(t.start)
	if total < slowRequest || log == nil {
		return
	}
	steps := t.line()
	if steps == "" {
		steps = "none" // a tool with no named steps
	}
	log.Warn("slow request", "what", t.what, "total_ms", total.Milliseconds(), "steps", steps)
}

// One request's instant and its machine-sample read (issue #189). The MCP
// fleet_summary builds the overview and then what_needs_attention, whose
// load check computes a 7-day capacity: both read machine samples. With
// the instant pinned for the request, both see the same now, and one 7-day
// read serves the overview's window too: the same rows, in the same order.

type nowKey struct{}

// withRequestNow pins the request's instant in ctx (once).
func (s *Server) withRequestNow(ctx context.Context) context.Context {
	if _, ok := ctx.Value(nowKey{}).(time.Time); ok {
		return ctx
	}
	return context.WithValue(ctx, nowKey{}, s.Now().UTC())
}

// requestNow is the instant pinned in ctx, else the server's clock now.
func (s *Server) requestNow(ctx context.Context) time.Time {
	if t, ok := ctx.Value(nowKey{}).(time.Time); ok {
		return t
	}
	return s.Now().UTC()
}

type samplesKey struct{}

// samplesMemo holds one read of machine samples for a request. rows is
// READ-ONLY: every caller of jobSamples gets this slice (or one cut from
// it) and must never write to it or the ints it points at.
type samplesMemo struct {
	mu       sync.Mutex
	from, to int64
	rows     []store.JobSample
	have     bool
}

// withSamplesMemo lets the request's machine-sample reads share one read.
func withSamplesMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(samplesKey{}).(*samplesMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, samplesKey{}, &samplesMemo{})
}

// jobSamples is Store.JobSamples, served from the request's earlier read
// when that covered [from, to] up to the same second: its rows from from
// on, which is exactly what the store would return (they are ordered by
// machine, then time).
func (s *Server) jobSamples(ctx context.Context, from, to time.Time) ([]store.JobSample, error) {
	m, _ := ctx.Value(samplesKey{}).(*samplesMemo)
	if m == nil {
		return s.Store.JobSamples(ctx, from, to)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.have && m.to == to.Unix() && m.from <= from.Unix() {
		if m.from == from.Unix() {
			return m.rows, nil
		}
		out := make([]store.JobSample, 0, len(m.rows))
		for _, r := range m.rows {
			if r.T.Unix() >= from.Unix() {
				out = append(out, r)
			}
		}
		return out, nil
	}
	rows, err := s.Store.JobSamples(ctx, from, to)
	if err != nil {
		return nil, err
	}
	if !m.have || to.Unix() != m.to || from.Unix() < m.from {
		m.from, m.to, m.rows, m.have = from.Unix(), to.Unix(), rows, true
	}
	return rows, nil
}

// One request's per-machine utilization samples and machine alerts (issue
// #189, after #204): what_needs_attention reads each machine's last 24 h of
// samples, then machineAlerts reads the same range again; fleet_summary
// builds the overview's alerts and then attention's. Within a request the
// second read is served from the first: the same rows for the same machine
// and range, the same alerts for the same instant.

type reqMemoKey struct{}

// reqMemo's slices are READ-ONLY: every caller in the request gets the
// same backing arrays, so none may append to, sort or write into them.
type reqMemo struct {
	mu     sync.Mutex
	util   map[string][]store.UtilSample // machine \x00 since \x00 until
	alerts map[int64]alertsMemo          // by now (unix nanoseconds)
}

type alertsMemo struct {
	alerts      []api.MachineAlert
	diskUnknown []string
}

// withRequestMemo lets the request share its utilization and alert reads.
func withRequestMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(reqMemoKey{}).(*reqMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, reqMemoKey{}, &reqMemo{util: map[string][]store.UtilSample{}, alerts: map[int64]alertsMemo{}})
}

// utilSamples is Store.UtilSamples, read once per machine and range in a
// request with a memo. The slice is shared: read only.
func (s *Server) utilSamples(ctx context.Context, machineID string, since, until time.Time) ([]store.UtilSample, error) {
	m, _ := ctx.Value(reqMemoKey{}).(*reqMemo)
	if m == nil {
		return s.Store.UtilSamples(ctx, machineID, since, until)
	}
	key := fmt.Sprintf("%s\x00%d\x00%d", machineID, since.UnixNano(), until.UnixNano())
	m.mu.Lock()
	rows, ok := m.util[key]
	m.mu.Unlock()
	if ok {
		return rows, nil
	}
	rows, err := s.Store.UtilSamples(ctx, machineID, since, until)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.util[key] = rows
	m.mu.Unlock()
	return rows, nil
}

// machineAlerts is computeMachineAlerts, once per instant in a request with
// a memo. The slices are shared: read only.
func (s *Server) machineAlerts(ctx context.Context, now time.Time) ([]api.MachineAlert, []string, error) {
	m, _ := ctx.Value(reqMemoKey{}).(*reqMemo)
	if m == nil {
		return s.computeMachineAlerts(ctx, now)
	}
	m.mu.Lock()
	got, ok := m.alerts[now.UnixNano()]
	m.mu.Unlock()
	if ok {
		return got.alerts, got.diskUnknown, nil
	}
	alerts, unknown, err := s.computeMachineAlerts(ctx, now)
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	m.alerts[now.UnixNano()] = alertsMemo{alerts, unknown}
	m.mu.Unlock()
	return alerts, unknown, nil
}
