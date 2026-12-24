package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// drainServer answers heartbeats with a settable drain instruction and
// records what it received, and when the keeper ran.
type drainServer struct {
	mu     sync.Mutex
	order  *api.DrainOrder
	raw    string // a raw reply body instead of order, when set
	acks   []api.StopAck
	beats  []api.Heartbeat
	events []string
	srv    *httptest.Server
}

func newDrainServer(t *testing.T) *drainServer {
	d := &drainServer{}
	d.srv = testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hb api.Heartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.beats = append(d.beats, hb)
		d.events = append(d.events, "heartbeat")
		w.Header().Set("Content-Type", "application/json")
		if d.raw != "" {
			_, _ = w.Write([]byte(d.raw))
			return
		}
		_ = json.NewEncoder(w).Encode(api.HeartbeatResponse{ServerTime: time.Now(), Drain: d.order, StopsRecorded: d.acks})
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *drainServer) set(desired string, rev int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.order, d.raw = &api.DrainOrder{Desired: desired, Rev: rev}, ""
}

func (d *drainServer) ack(acks ...api.StopAck) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.acks = acks
}

func (d *drainServer) last() api.Heartbeat {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.beats[len(d.beats)-1]
}

type recordingKeeper struct{ d *drainServer }

func (k recordingKeeper) Reconcile(_ context.Context, home string, _ []runner.Local) {
	cfg, _ := config.Load(home)
	k.d.mu.Lock()
	defer k.d.mu.Unlock()
	if cfg.Draining() {
		k.d.events = append(k.d.events, "keeper-off")
	} else {
		k.d.events = append(k.d.events, "keeper")
	}
}

func drainLoop(t *testing.T, d *drainServer) *agentLoop {
	t.Helper()
	home := testAgentHome(t)
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.ServerURL, cfg.AllowHTTP, cfg.MachineID, cfg.AgentToken = d.srv.URL, true, "m_build1", "asa_TESTTOKEN"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cfg, info, err := config.LoadVersion(home)
	if err != nil {
		t.Fatal(err)
	}
	return &agentLoop{
		home: home, cfg: cfg, cfgFile: info, client: newClient(), keeper: recordingKeeper{d}, started: time.Now(),
		drainer: runner.NewDrainer(), boot: "0123456789ab",
		sample: func(_ context.Context, now time.Time) (api.Sample, api.Host, error) {
			return api.Sample{T: now}, api.Host{Hostname: "build-1"}, nil
		},
		scan: func(context.Context) (runner.Scan, error) { return runner.Scan{}, nil },
	}
}

func held(t *testing.T, home string) (config.DrainState, bool) {
	t.Helper()
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	d, ok, err := cfg.DrainState()
	if err != nil {
		t.Fatal(err)
	}
	return d, ok
}

func TestAgentFirstHeartbeatGoesOutBeforeTheFirstKeeperPass(t *testing.T) {
	d := newDrainServer(t)
	d.set(api.DesiredDrain, 42) // requested while the machine was down
	a := drainLoop(t, d)
	a.tick(t.Context(), time.Now())
	if strings.Join(d.events, ",") != "heartbeat,keeper-off" {
		t.Fatalf("order = %v: the drain must apply before anything starts", d.events)
	}
	if h, _ := held(t, a.home); h.Desired != config.DesiredDrain || h.Rev != 42 || h.MachineID != "m_build1" {
		t.Fatalf("instruction not written first: %+v", h)
	}
	if first := d.beats[0].Drain; first == nil || first.Rev != nil || first.State != api.ReportServing {
		t.Fatalf("first report: %+v", first)
	}
	a.tick(t.Context(), time.Now())
	if got := d.last().Drain; got == nil || got.Rev == nil || *got.Rev != 42 || got.State == api.ReportServing || got.Boot != "0123456789ab" {
		t.Fatalf("report after applying: %+v", got)
	}
}

// After a reboot the agent still holds drain; with the server down nothing
// starts.
func TestAgentStartsNothingBeforeTheServerAnswersAfterAReboot(t *testing.T) {
	d := newDrainServer(t)
	d.srv.Close()
	d.srv.URL = "http://" + testutil.RefusedAddr(t)
	a := drainLoop(t, d)
	if err := config.Update(a.home, func(cfg *config.Config) error {
		return cfg.SetDrainState(config.DrainState{Desired: config.DesiredDrain, Rev: 7, MachineID: "m_build1"})
	}); err != nil {
		t.Fatal(err)
	}
	a.reload()
	a.tick(t.Context(), time.Now())
	a.tick(t.Context(), time.Now())
	for _, e := range d.events {
		if e == "keeper" {
			t.Fatal("the keeper ran with the stored drain")
		}
	}
}

func TestAgentInstructionRules(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	logs := captureLog(t)

	d.set(api.DesiredDrain, 10)
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Rev != 10 {
		t.Fatal("drain not taken")
	}
	// Unknown desired: ignored, one log line.
	d.set("reboot-now", 11)
	a.tick(t.Context(), time.Now())
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Desired != config.DesiredDrain || h.Rev != 10 {
		t.Fatalf("unknown instruction applied: %+v", h)
	}
	if strings.Count(logs.String(), "unknown drain instruction") != 1 {
		t.Fatalf("log: %s", logs)
	}
	// A reply without drain (an older server): left alone.
	d.mu.Lock()
	d.order = nil
	d.mu.Unlock()
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Rev != 10 || h.Desired != config.DesiredDrain {
		t.Fatal("a missing instruction changed the state")
	}
	// The pair is compared, not desired alone: same desired, new rev.
	if err := config.Update(a.home, func(cfg *config.Config) error {
		h, _, _ := cfg.DrainState()
		h.Override = true
		return cfg.SetDrainState(h)
	}); err != nil {
		t.Fatal(err)
	}
	d.set(api.DesiredDrain, 10)
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); !h.Override {
		t.Fatal("the same pair cleared the local undrain")
	}
	if got := d.last().Drain; got.State != api.ReportServing || !got.Override || *got.Rev != 10 {
		t.Fatalf("override report: %+v", got)
	}
	d.set(api.DesiredDrain, 12)
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Override || h.Rev != 12 {
		t.Fatalf("a new rev did not end the override: %+v", h)
	}
	d.set(api.DesiredServe, 13)
	a.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Desired != config.DesiredServe || h.Rev != 13 {
		t.Fatalf("undrain not taken: %+v", h)
	}
}

func TestAgentDropsAReplyForAnOldMachineID(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	// join replaced the identity between the send and the reply.
	if err := config.Update(a.home, func(cfg *config.Config) error { cfg.MachineID = "m_new"; cfg.Drain = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	a.applyDrain(&api.DrainOrder{Desired: api.DesiredDrain, Rev: 5}, "m_build1")
	if _, ok := held(t, a.home); ok {
		t.Fatal("a late reply brought an old instruction back after join")
	}
}

func TestAgentReportOmitsBootWithoutABootID(t *testing.T) {
	a := &agentLoop{}
	raw, _ := json.Marshal(a.drainReport(runner.DrainResult{}))
	if bytes.Contains(raw, []byte("boot")) || !bytes.Contains(raw, []byte(`"rev":null`)) {
		t.Fatalf("report = %s", raw)
	}
}

func TestAgentUndrainSetsOverrideSurvivesARestartAndEndsOnANewInstruction(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	d.set(api.DesiredDrain, 20)
	a.tick(t.Context(), time.Now())
	var out bytes.Buffer
	if err := undrain(a.home, nil, &out); err != nil || !strings.HasPrefix(out.String(), "serving") {
		t.Fatalf("undrain: %v %q", err, out.String())
	}
	if h, _ := held(t, a.home); !h.Override || h.Rev != 20 {
		t.Fatalf("override not set: %+v", h)
	}
	// A restart: a new loop reads agent.json; the server still says drain 20.
	b := drainLoop(t, d)
	b.home = a.home
	b.cfg, _ = config.Load(a.home)
	b.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); !h.Override {
		t.Fatal("the override did not survive a restart")
	}
	if strings.Count(strings.Join(d.events, ","), "keeper,") == 0 && d.events[len(d.events)-1] != "keeper" {
		t.Fatalf("the keeper did not run after a local undrain: %v", d.events)
	}
	d.set(api.DesiredDrain, 21)
	b.tick(t.Context(), time.Now())
	if h, _ := held(t, a.home); h.Override || h.Rev != 21 {
		t.Fatal("a different instruction did not end the override")
	}
	// Serving already: exit 0, nothing changes.
	out.Reset()
	d.set(api.DesiredServe, 22)
	b.tick(t.Context(), time.Now())
	if err := undrain(a.home, nil, &out); err != nil || !strings.Contains(out.String(), "no drain") {
		t.Fatalf("undrain while serving: %v %q", err, out.String())
	}
}

func TestAgentUndrainExitCodes(t *testing.T) {
	home := testAgentHome(t)
	if err := undrain(home, []string{"x"}, os.Stdout); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("usage: %v", err)
	}
	err := undrain(home, nil, os.Stdout)
	if err == nil {
		t.Fatal("not enrolled must fail")
	}
	if code := cliutil.Code(err); code != 1 {
		t.Fatalf("not enrolled exit %d, want 1", code)
	}
}

// Round 1, finding 2: a failed process scan restarts the quiet minute, so
// the agent cannot report drained sooner than 60 s of uninterrupted, clean
// scans after it.
func TestAgentFailedScanRestartsTheQuietMinute(t *testing.T) {
	d := newDrainServer(t)
	d.set(api.DesiredDrain, 30)
	a := drainLoop(t, d)
	visible := runner.Scan{Lines: []runner.PSLine{{PID: 1, User: "root", Args: "/sbin/init"}, {PID: 50, User: "someone-else", Args: "/usr/sbin/sshd"}}}
	failing := false
	a.scan = func(context.Context) (runner.Scan, error) {
		if failing {
			return runner.Scan{}, errors.New("ps failed")
		}
		return visible, nil
	}
	if runner.ProcHidden != nil {
		if hidden, err := runner.ProcHidden(); err != nil || hidden {
			t.Skip("this host hides other users' processes")
		}
	}
	t0 := time.Now()
	state := func(at int) string {
		failing = at == 50
		a.tick(t.Context(), t0.Add(time.Duration(at)*time.Second))
		return d.last().Drain.State
	}
	for _, at := range []int{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100, 110} {
		if got := state(at); got == api.ReportDrained {
			t.Fatalf("drained at %d s, less than 60 s after the failed scan at 50 s", at)
		}
	}
	if got := state(120); got != api.ReportDrained {
		t.Fatalf("at 120 s: %s, want drained 60 s after the clean scans resumed", got)
	}
}

// Round 3: a stop reservation is kept, and reported, until the server
// acknowledges storing it: receiving serve is not enough. A stop of the rev
// the agent still holds is never forgotten, whatever the reply says.
func TestAgentKeepsAStopUntilTheServerAcknowledgesIt(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	if err := config.Update(a.home, func(cfg *config.Config) error {
		return cfg.SetDrainState(config.DrainState{Desired: config.DesiredDrain, Rev: 40, MachineID: "m_build1",
			Stops: []config.StopReservation{{Rev: 40, Runner: "build-1-abcd", RootHash: "aaaaaaaaaaaa", PID: 99, Start: 1, At: at, Sent: true, Interrupted: true}}})
	}); err != nil {
		t.Fatal(err)
	}
	a.reload()
	stops := func() []config.StopReservation { h, _ := held(t, a.home); return h.Stops }

	// An ack for the rev it still holds marks the stop, never drops it.
	d.set(api.DesiredDrain, 40)
	d.ack(api.StopAck{Rev: 40, RootHash: "aaaaaaaaaaaa"})
	a.tick(t.Context(), time.Now())
	if got := stops(); len(got) != 1 || !got[0].Recorded {
		t.Fatalf("held-rev stop after an ack: %+v", got)
	}
	// Undo the mark: the server has not stored it after all.
	if err := config.Update(a.home, func(cfg *config.Config) error {
		h, _, _ := cfg.DrainState()
		h.Stops[0].Recorded = false
		return cfg.SetDrainState(h)
	}); err != nil {
		t.Fatal(err)
	}
	a.reload()

	// serve without an ack: kept, and still reported.
	d.ack()
	d.set(api.DesiredServe, 41)
	a.tick(t.Context(), time.Now())
	if got := stops(); len(got) != 1 {
		t.Fatalf("serve dropped an unacknowledged stop: %+v", got)
	}
	a.tick(t.Context(), time.Now())
	rep := d.last().Drain
	if len(rep.Stops) != 1 || rep.Stops[0].Rev != 40 || rep.Stops[0].RootHash != "aaaaaaaaaaaa" || !rep.Stops[0].Interrupted || !rep.Stops[0].SignalledAt.Equal(at) {
		t.Fatalf("the stop is not reported: %+v", rep.Stops)
	}
	// The ack: now it goes.
	d.ack(api.StopAck{Rev: 40, RootHash: "aaaaaaaaaaaa"})
	a.tick(t.Context(), time.Now())
	if got := stops(); len(got) != 0 {
		t.Fatalf("an acknowledged stop of an old rev stayed: %+v", got)
	}
}

func TestAgentIncompleteDiscoverySkipsManagementAndRunnerCounts(t *testing.T) {
	d := newDrainServer(t)
	d.set(api.DesiredDrain, 42)
	a := drainLoop(t, d)
	root := t.TempDir()
	a.scan = func(context.Context) (runner.Scan, error) {
		return runner.Scan{Incomplete: true, Processes: []runner.Process{{PID: 11, Root: root}}}, nil
	}
	now := time.Now()
	a.tick(t.Context(), now)
	a.tick(t.Context(), now.Add(time.Second))
	if want := "heartbeat,heartbeat"; strings.Join(d.events, ",") != want {
		t.Fatalf("events = %v, want only heartbeats", d.events)
	}
	for _, beat := range d.beats {
		if beat.RunnersOK || len(beat.Runners) != 0 {
			t.Fatal("partial inventory must not be sent as a runner snapshot")
		}
		for _, sample := range beat.Samples {
			if sample.RunnersOnline != nil || sample.RunnersBusy != nil {
				t.Fatal("runner counts from an incomplete scan must remain unknown")
			}
		}
	}
	if got := d.last().Drain; got == nil || !got.LimitedView || got.State != api.ReportDraining {
		t.Fatal("the drain report should retain limited visibility")
	}
}

// More runners than one heartbeat carries is a complete scan the server
// cannot receive: the keeper still runs on the first and later ticks, and
// the samples keep their runner counts; only the snapshot is withheld.
func TestAgentOverHeartbeatRunnerCapKeepsLocalSupervision(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	base := t.TempDir()
	var processes []runner.Process
	for i := range 129 {
		processes = append(processes, runner.Process{PID: 100 + i, Root: filepath.Join(base, fmt.Sprintf("runner-%03d", i))})
	}
	a.scan = func(context.Context) (runner.Scan, error) { return runner.Scan{Processes: processes}, nil }
	now := time.Now()
	a.tick(t.Context(), now)
	if want := "heartbeat,keeper"; strings.Join(d.events, ",") != want {
		t.Fatalf("first tick events = %v, want %s", d.events, want)
	}
	a.tick(t.Context(), now.Add(10*time.Second))
	if want := "heartbeat,keeper,keeper,heartbeat"; strings.Join(d.events, ",") != want {
		t.Fatalf("events = %v, want %s", d.events, want)
	}
	samples := 0
	for _, beat := range d.beats {
		if beat.RunnersOK || len(beat.Runners) != 0 {
			t.Fatal("a snapshot over the heartbeat cap must not be sent")
		}
		for _, sample := range beat.Samples {
			samples++
			if sample.RunnersOnline == nil || *sample.RunnersOnline != 129 || sample.RunnersBusy == nil || *sample.RunnersBusy != 0 {
				t.Fatalf("sample runner counts = %v/%v, want 129/0", sample.RunnersOnline, sample.RunnersBusy)
			}
		}
	}
	if samples == 0 {
		t.Fatal("no samples were sent")
	}
}
