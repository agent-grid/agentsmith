package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

// drainEnv is a logged-in test server with one enrolled machine.
type drainEnv struct {
	*testEnv
	id, tok string
}

func newDrainEnv(t *testing.T) *drainEnv {
	t.Helper()
	e := newTestEnv(t)
	e.login()
	er := e.mustEnroll()
	if err := saveConfig(e.srv.Cfg); err != nil {
		t.Fatal(err)
	}
	return &drainEnv{testEnv: e, id: er.MachineID, tok: er.AgentToken}
}

const bootA, bootB, bootC = "aaaaaaaaaaa1", "bbbbbbbbbbb2", "ccccccccccc3"

var stoppedRunner = api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Drain: api.RunnerStopped}

// beat sends one heartbeat 10 s after the last (sent_at = now) and returns
// the instruction in the reply.
func (d *drainEnv) beat(rep *api.DrainReport, runners []api.RunnerState, ok bool) api.DrainOrder {
	d.t.Helper()
	d.advance(10 * time.Second)
	return d.beatAt(d.now(), rep, runners, ok)
}

func (d *drainEnv) beatAt(sent time.Time, rep *api.DrainReport, runners []api.RunnerState, ok bool) api.DrainOrder {
	d.t.Helper()
	if runners == nil {
		runners = []api.RunnerState{}
	}
	code, body := d.heartbeat(d.tok, api.Heartbeat{SentAt: sent, Host: testHost("build-1"), RunnersOK: ok, Runners: runners, Drain: rep})
	if code != http.StatusOK {
		d.t.Fatalf("heartbeat: %d %s", code, body)
	}
	var resp api.HeartbeatResponse
	if err := json.Unmarshal(body, &resp); err != nil || resp.Drain == nil {
		d.t.Fatalf("reply without drain: %s", body)
	}
	return *resp.Drain
}

func report(rev int64, state, boot string) *api.DrainReport {
	return &api.DrainReport{Rev: &rev, State: state, Boot: boot}
}

func (d *drainEnv) machine() api.Machine {
	d.t.Helper()
	var m api.Machine
	if err := json.Unmarshal(d.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+d.id, nil), &m); err != nil {
		d.t.Fatal(err)
	}
	return m
}

func (d *drainEnv) drain(until string) int64 {
	d.t.Helper()
	var m api.Machine
	if err := json.Unmarshal(d.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+d.id+"/drain", api.DrainRequest{Until: until}), &m); err != nil || m.Drain == nil {
		d.t.Fatalf("drain: %v %+v", err, m)
	}
	return m.Drain.Rev
}

func (d *drainEnv) audit() []store.AuditRow {
	rows, err := d.st.AuditLog(context.Background(), d.id)
	if err != nil {
		d.t.Fatal(err)
	}
	return rows
}

// cli runs `agentsmith server <args>` against this env's data directory.
func (d *drainEnv) cli(args ...string) (string, error) {
	var out bytes.Buffer
	c := &cli{stdout: &out, stderr: &out, now: d.now, sleep: d.advance}
	err := c.main(append(args, "--data-dir", d.srv.Cfg.DataDir))
	return out.String(), err
}

// consumers reads the one rule through its four consumers: the machine
// page, Overview, `server drain --wait` (timeout 0) and revoke without
// force (last: it revokes on success).
func (d *drainEnv) consumers() [4]bool {
	d.t.Helper()
	var got [4]bool
	m := d.machine()
	got[0] = m.Drain != nil && m.Drain.State == api.DrainDrained && !m.Drain.Stale
	var ov api.Overview
	if err := json.Unmarshal(d.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil), &ov); err != nil {
		d.t.Fatal(err)
	}
	for _, s := range ov.Draining {
		if s.MachineID == d.id {
			got[1] = s.State == api.DrainDrained && !s.Stale
		}
	}
	if m.Drain != nil {
		_, err := d.cli("drain", d.id, "--until", m.Drain.Until, "--wait", "--timeout", "0")
		got[2] = err == nil
	}
	resp, _ := d.do("POST", "/api/ui/machines/"+d.id+"/revoke", api.MachineRevoke{})
	switch resp.StatusCode {
	case http.StatusNoContent:
		got[3] = true
	case http.StatusConflict:
	default:
		d.t.Fatalf("revoke: %d", resp.StatusCode)
	}
	return got
}

func TestDrainOneRuleThroughAllFourConsumers(t *testing.T) {
	listener := api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: "ci-1", Listener: true, Drain: api.RunnerListening}
	wrapper := api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: "ci-1", Drain: api.RunnerWrapper}
	busy := api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: "ci-1", Listener: true, Busy: true, Drain: api.RunnerJob}
	for _, tc := range []struct {
		name string
		run  func(d *drainEnv, rev int64)
		want bool
	}{
		{"no runners, two clean scans", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		}, true},
		{"stopped managed runner, two clean scans", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{stoppedRunner}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{stoppedRunner}, true)
		}, true},
		{"one clean scan only", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		}, false},
		{"the same clean scan twice", func(d *drainEnv, rev int64) {
			sent := d.now().Add(time.Second)
			d.advance(10 * time.Second)
			d.beatAt(sent, report(rev, api.ReportDrained, bootA), nil, true)
			d.advance(10 * time.Second)
			d.beatAt(sent, report(rev, api.ReportDrained, bootA), nil, true)
		}, false},
		{"observed runner listening", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportIdle, bootA), []api.RunnerState{listener}, true)
			d.beat(report(rev, api.ReportIdle, bootA), []api.RunnerState{listener}, true)
		}, false},
		{"observed runner busy", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{busy}, true)
			d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{busy}, true)
		}, false},
		// #122: runners the agent only observes never hold a drain back.
		{"observed runner in its update gap", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{wrapper}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{wrapper}, true)
		}, true},
		{"observed runner listening", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{listener}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{listener}, true)
		}, true},
		{"a managed wrapper contradicts drained (a forged drained)", func(d *drainEnv, rev int64) {
			w := wrapper
			w.Managed = true
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{w}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{w}, true)
		}, false},
		{"a managed listener in the snapshot contradicts drained", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{{RootHash: "cccccccccccc", Managed: true, Listener: true, Drain: api.RunnerStopped}}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{{RootHash: "cccccccccccc", Managed: true, Listener: true, Drain: api.RunnerStopped}}, true)
		}, false},
		{"limited view", func(d *drainEnv, rev int64) {
			r := report(rev, api.ReportDrained, bootA)
			r.LimitedView = true
			d.beat(r, nil, true)
			d.beat(r, nil, true)
		}, false},
		{"offline after drained", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.advance(31 * time.Second)
		}, false},
		{"two clean, then a failed scan", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDraining, bootA), nil, false)
		}, false},
		{"two clean, then a legacy heartbeat", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(nil, nil, true)
		}, false},
		{"two clean, then another rev", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev-1, api.ReportDrained, bootA), nil, true)
		}, false},
		{"two clean, then an older contradicting heartbeat", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beatAt(d.now().Add(-time.Minute), report(rev, api.ReportIdle, bootA), []api.RunnerState{listener}, true)
		}, false},
		{"a job in progress on GitHub", func(d *drainEnv, rev int64) {
			if _, err := d.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, machine_id) VALUES (1, 1, 'acme/web', 'build', 'in_progress', 1, ?)`, d.id); err != nil {
				d.t.Fatal(err)
			}
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		}, false},
		// #122: a job GitHub shows on a runner the agent only observes never
		// holds the drain back; one on a managed runner, or on no known
		// runner of the machine, does.
		// A job GitHub shows on an observed runner: drained, but not safe to
		// reboot (TestDrainObservedJobFromGitHubIsNotSafeToReboot).
		{"a job on GitHub on a managed runner", func(d *drainEnv, rev int64) {
			managed := api.RunnerState{RootHash: "dddddddddddd", Name: "build-1-abcd", GitHubRunnerID: 78, Managed: true, Drain: api.RunnerStopped}
			if _, err := d.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, runner_id, runner_name) VALUES (1, 1, 'acme/web', 'build', 'in_progress', 1, 78, 'build-1-abcd')`); err != nil {
				d.t.Fatal(err)
			}
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{managed}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{managed}, true)
		}, false},
		{"a server restart between the two scans", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.restart()
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		}, true},
		{"a server restart right after the streak ended", func(d *drainEnv, rev int64) {
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
			d.beat(report(rev, api.ReportIdle, bootA), nil, true)
			d.restart()
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDrainEnv(t)
			rev := d.drain(api.UntilUndrain)
			tc.run(d, rev)
			got := d.consumers()
			for i, name := range []string{"machine page", "Overview", "server drain --wait", "revoke"} {
				if got[i] != tc.want {
					t.Errorf("%s: drained=%t, want %t", name, got[i], tc.want)
				}
			}
		})
	}
}

// restart replaces the server with a new one on the same database.
func (d *drainEnv) restart() {
	d.t.Helper()
	srv, err := New(d.srv.Cfg, d.st, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		d.t.Fatal(err)
	}
	srv.Now, srv.started = d.now, d.now()
	d.srv = srv
	d.ts.Config.Handler = srv.Handler()
}

func TestDrainStreakRepeatDoesNotRefreshTheTime(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	// The repeat must carry the very sent_at of the last counted scan. The
	// env clock follows the wall clock, so a later d.now() is a newer scan
	// whenever the round trip crosses a second boundary (#288).
	d.advance(10 * time.Second)
	last := d.now()
	d.beatAt(last, report(rev, api.ReportDrained, bootA), nil, true)
	if m := d.machine(); m.Drain.State != api.DrainDrained {
		t.Fatalf("not drained: %+v", m.Drain)
	}
	d.advance(20 * time.Second)
	d.beatAt(last, report(rev, api.ReportDrained, bootA), nil, true) // a repeat
	d.advance(11 * time.Second)                                      // 31 s after the last scan counted
	if m := d.machine(); m.Drain.State == api.DrainDrained {
		t.Fatal("a repeated scan refreshed the readiness time")
	}
}

func TestDrainLateReportCannotBringDrainedBack(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	first := d.now().Add(10 * time.Second)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.beat(report(rev, api.ReportIdle, bootA), nil, true)
	d.beatAt(first, report(rev, api.ReportDrained, bootA), nil, true) // late
	if m := d.machine(); m.Drain.State == api.DrainDrained {
		t.Fatal("a late report brought drained back")
	}
}

func TestDrainPendingReasonsAndStoredReports(t *testing.T) {
	d := newDrainEnv(t)
	// rev 0 at the start; a never-drained machine gets serve.
	if order := d.beat(&api.DrainReport{State: api.ReportServing}, nil, true); order != (api.DrainOrder{Desired: api.DesiredServe}) {
		t.Fatalf("start: %+v", order)
	}
	// A legacy heartbeat: the reply still carries drain, which a legacy agent
	// ignores (an unknown field).
	if order := d.beat(nil, nil, true); order.Desired != api.DesiredServe {
		t.Fatal("legacy reply")
	}
	rev := d.drain(api.UntilUndrain)
	if m := d.machine(); m.Drain.State != api.DrainPending || m.Drain.Reason != api.ReasonUnsupported {
		t.Fatalf("legacy agent online: %+v", m.Drain)
	}
	// A capable agent that has not applied it yet (a lost reply).
	if order := d.beat(&api.DrainReport{State: api.ReportServing}, nil, true); order.Rev != rev || order.Desired != api.DesiredDrain {
		t.Fatalf("instruction: %+v", order)
	}
	if m := d.machine(); m.Drain.State != api.DrainPending || m.Drain.Reason != api.ReasonWaiting {
		t.Fatalf("waiting: %+v", m.Drain)
	}
	// A report without an accepted snapshot is not stored.
	d.beat(report(rev, api.ReportDraining, bootA), nil, false)
	if m := d.machine(); m.Drain.State != api.DrainPending {
		t.Fatalf("stored without a snapshot: %+v", m.Drain)
	}
	// A state that does not fit the instruction is not stored.
	d.beat(report(rev, api.ReportServing, bootA), nil, true)
	if m := d.machine(); m.Drain.State != api.DrainPending {
		t.Fatalf("serving without override stored: %+v", m.Drain)
	}
	d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Listener: true, Busy: true, Drain: api.RunnerJob}}, true)
	if m := d.machine(); m.Drain.State != api.DrainDraining || len(m.Drain.Runners) != 1 || m.Drain.Runners[0].State != api.RunnerJob {
		t.Fatalf("draining: %+v", m.Drain)
	}
	// A legacy heartbeat after a downgrade clears the report.
	d.beat(nil, nil, true)
	if m := d.machine(); m.Drain.State != api.DrainPending || m.Drain.Reason != api.ReasonUnsupported {
		t.Fatalf("after a downgrade: %+v", m.Drain)
	}
	d.advance(40 * time.Second)
	if m := d.machine(); m.Drain.Reason != api.ReasonOffline {
		t.Fatalf("offline: %+v", m.Drain)
	}
}

func TestDrainStaleShowsLastKnown(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.beat(report(rev, api.ReportDraining, bootA), nil, true)
	d.beat(report(rev, api.ReportDraining, bootA), nil, false) // failed scan
	if m := d.machine(); m.Drain.State != api.DrainDraining || !m.Drain.Stale {
		t.Fatalf("after a failed scan: %+v", m.Drain)
	}
	// An unverified listener in a managed root holds the drain back.
	d.beat(report(rev, api.ReportIdle, bootA), []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Managed: true, Listener: true, Drain: api.RunnerListening}}, true)
	m := d.machine()
	if m.Drain.State != api.DrainIdle || m.Drain.Reason != api.ReasonListening || m.Drain.Stale {
		t.Fatalf("idle: %+v", m.Drain)
	}
}

func TestDrainRebootReturn(t *testing.T) {
	t.Run("needs until reboot, the applied rev, a new boot and the silence", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true) // baseline A
		d.advance(40 * time.Second)                              // the reboot
		order := d.beat(report(rev, api.ReportDrained, bootB), nil, true)
		if order.Desired != api.DesiredServe || order.Rev <= rev {
			t.Fatalf("no return: %+v", order)
		}
		m := d.machine()
		if m.Drain != nil || !m.Returning {
			t.Fatalf("after the return: %+v returning=%t", m.Drain, m.Returning)
		}
		// A repeated report after a lost reply changes nothing.
		d.beat(report(rev, api.ReportDrained, bootB), nil, true)
		rows := d.audit()
		if n := countAction(rows, store.ActionRebootReturn); n != 1 {
			t.Fatalf("reboot_return rows: %d", n)
		}
		if last := rows[len(rows)-1]; last.Actor != store.ActorAgent {
			t.Fatalf("actor %s", last.Actor)
		}
		d.beat(report(order.Rev, api.ReportServing, bootB), nil, true)
		if m := d.machine(); m.Returning {
			t.Fatal("still returning after the agent reported the new rev")
		}
	})
	t.Run("a forged boot without silence does nothing", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("returned without silence")
		}
		d.beat(report(rev, api.ReportDrained, bootB), nil, true)
		if m := d.machine(); m.Drain.State != api.DrainDrained || m.Drain.Reason != api.ReasonRebooted {
			t.Fatalf("fast reboot: %+v", m.Drain)
		}
		// A later network blip with the same boot does not return it either.
		d.advance(40 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("a blip returned the machine")
		}
	})
	t.Run("a clock set back is no silence", func(t *testing.T) {
		d := newDrainEnv(t)
		d.freeze()
		rev := d.drain(api.UntilReboot)
		for range 12 { // the server is up for longer than the step
			d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		}
		agent := d.now().Add(10 * time.Second) // its clock goes on
		d.advance(-time.Minute)
		if err := d.st.ForgetReadsAhead(t.Context()); err != nil { // as each fast queue read does
			t.Fatal(err)
		}
		d.advance(10 * time.Second)
		if order := d.beatAt(agent, report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("returned without silence")
		}
		// A silence after that counts again, for a new boot.
		d.advance(2 * time.Minute)
		if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
			t.Fatal("no return after a real silence")
		}
	})
	t.Run("until undrain survives a reboot", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilUndrain)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		d.advance(60 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("until undrain returned at a reboot")
		}
	})
	t.Run("switching to until reboot after a reboot waits for the next one", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilUndrain)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		d.advance(60 * time.Second)
		d.beat(report(rev, api.ReportDrained, bootB), nil, true)
		if r2 := d.drain(api.UntilReboot); r2 != rev {
			t.Fatal("a change of until changed the rev")
		}
		d.advance(60 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("returned without a new boot")
		}
		d.advance(60 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
			t.Fatal("no return at the next boot")
		}
	})
	t.Run("an until edit while offline", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilUndrain)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		d.advance(30 * time.Second) // the machine went down
		d.drain(api.UntilReboot)    // changed mind while it is down
		d.advance(30 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredServe {
			t.Fatal("the latest choice did not win")
		}
	})
	t.Run("the agent offline at the request", func(t *testing.T) {
		d := newDrainEnv(t)
		d.beat(&api.DrainReport{State: api.ReportServing, Boot: bootA}, nil, true)
		d.advance(60 * time.Second)
		rev := d.drain(api.UntilReboot)
		if m := d.machine(); m.Drain.State != api.DrainPending || m.Drain.Reason != api.ReasonOffline {
			t.Fatalf("offline: %+v", m.Drain)
		}
		d.advance(30 * time.Second)
		// It boots (B), hears the drain, applies it: the baseline is taken then.
		d.beat(&api.DrainReport{State: api.ReportServing, Boot: bootB}, nil, true)
		if order := d.beat(report(rev, api.ReportDraining, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("returned at the boot that applied the drain")
		}
		d.advance(60 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
			t.Fatal("no return at the boot that followed")
		}
	})
	t.Run("a boot without the server stays drained until it answers", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilUndrain)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		d.advance(10 * time.Minute)
		d.restart()
		if m := d.machine(); m.Drain == nil || !m.Drain.Stale || m.Drain.Until != api.UntilUndrain {
			t.Fatalf("after a server restart: %+v", m.Drain)
		}
	})
	t.Run("no boot id: only undrain ends it", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDrained, ""), nil, true)
		d.advance(60 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, ""), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("returned without a boot id")
		}
	})
}

func countAction(rows []store.AuditRow, action string) int {
	n := 0
	for _, r := range rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestDrainWritesNeedASessionAndTheBrowserRules(t *testing.T) {
	d := newDrainEnv(t)
	path := "/api/ui/machines/" + d.id + "/drain"
	d.mustStatus(http.StatusForbidden, "PUT", path, api.DrainRequest{Until: api.UntilReboot}, withoutHeader("Origin"))
	d.mustStatus(http.StatusForbidden, "DELETE", path, nil, withoutHeader("Origin"))
	d.mustStatus(http.StatusForbidden, "DELETE", path, nil, withHeader("Content-Type", "text/plain"))
	d.mustStatus(http.StatusBadRequest, "PUT", path, api.DrainRequest{Until: "never"})
	d.mustStatus(http.StatusBadRequest, "PUT", path, map[string]any{})
	d.mustStatus(http.StatusNotFound, "PUT", "/api/ui/machines/m_nope/drain", api.DrainRequest{Until: api.UntilReboot})
	d.mustStatus(http.StatusNoContent, "POST", "/api/ui/logout", map[string]any{})
	d.mustStatus(http.StatusUnauthorized, "PUT", path, api.DrainRequest{Until: api.UntilReboot})
	d.mustStatus(http.StatusUnauthorized, "DELETE", path, nil)
	if rows := d.audit(); len(rows) != 0 {
		t.Fatalf("refused writes wrote rows: %+v", rows)
	}
}

func TestDrainRateLimitOnlyOnDashboardStarts(t *testing.T) {
	d := newDrainEnv(t)
	path := "/api/ui/machines/" + d.id + "/drain"
	for i := 0; i < store.DrainStartsPerHour; i++ {
		d.drain(api.UntilReboot)
		d.mustStatus(http.StatusOK, "PUT", path, api.DrainRequest{Until: api.UntilUndrain}) // until: never limited
		d.mustStatus(http.StatusOK, "DELETE", path, nil)                                    // undrain: never limited
		d.advance(time.Minute)
	}
	resp, body := d.do("PUT", path, api.DrainRequest{Until: api.UntilReboot})
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("seventh start: %d %s", resp.StatusCode, body)
	}
	// The CLI is never limited, and its starts count for the dashboard.
	if _, err := d.cli("drain", d.id, "--until", "undrain"); err != nil {
		t.Fatalf("CLI drain: %v", err)
	}
	d.mustStatus(http.StatusOK, "DELETE", path, nil)
	d.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+d.id+"/revoke", api.MachineRevoke{Force: true})
	// An hour later the window has moved.
	if n := countAction(d.audit(), store.ActionDrain); n != store.DrainStartsPerHour+1 {
		t.Fatalf("drain rows: %d", n)
	}
}

func TestDrainNoOpWritesNoRow(t *testing.T) {
	d := newDrainEnv(t)
	path := "/api/ui/machines/" + d.id + "/drain"
	var m api.Machine
	_ = json.Unmarshal(d.mustStatus(http.StatusOK, "DELETE", path, nil), &m)
	if m.Drain != nil || len(d.audit()) != 0 {
		t.Fatal("undrain while serving wrote something")
	}
	d.drain(api.UntilReboot)
	d.drain(api.UntilReboot)
	if out, err := d.cli("undrain", d.id); err != nil || !strings.HasPrefix(out, "returning") {
		t.Fatalf("cli undrain: %v %q", err, out)
	}
	if out, err := d.cli("undrain", d.id); err != nil || !strings.HasPrefix(out, "serving") {
		t.Fatalf("cli undrain while serving: %v %q", err, out)
	}
	rows := d.audit()
	if len(rows) != 2 || rows[0].Action != store.ActionDrain || rows[1].Action != store.ActionUndrain || rows[1].Actor != store.ActorCLI {
		t.Fatalf("rows: %+v", rows)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(rows[0].Detail), &detail); err != nil {
		t.Fatal(err)
	}
	for k := range detail {
		switch k {
		case "until", "forced", "state", "prev_rev", "rev", "name", "ip":
		default:
			t.Fatalf("audit detail has a free field %q", k)
		}
	}
	if detail["ip"] == nil || detail["until"] != api.UntilReboot {
		t.Fatalf("dashboard detail: %v", detail)
	}
	var cliDetail map[string]any
	_ = json.Unmarshal([]byte(rows[1].Detail), &cliDetail)
	if cliDetail["ip"] != nil {
		t.Fatal("a CLI row carries an ip")
	}
}

func TestDrainRevokeNeedsDrainedOrForce(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	resp, body := d.do("POST", "/api/ui/machines/"+d.id+"/revoke", api.MachineRevoke{})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "conflict") {
		t.Fatalf("not drained: %d %s", resp.StatusCode, body)
	}
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(31 * time.Second) // last known drained, now offline
	d.mustStatus(http.StatusConflict, "POST", "/api/ui/machines/"+d.id+"/revoke", api.MachineRevoke{})
	d.mustStatus(http.StatusNoContent, "POST", "/api/ui/machines/"+d.id+"/revoke", api.MachineRevoke{Force: true})
	rows := d.audit()
	last := rows[len(rows)-1]
	if last.Action != store.ActionRevoke || !strings.Contains(last.Detail, `"forced":true`) {
		t.Fatalf("revoke row: %+v", last)
	}
	// Rows outlive the machine.
	if code, _ := d.heartbeat(d.tok, api.Heartbeat{SentAt: d.now(), Host: testHost("build-1")}); code != http.StatusUnauthorized {
		t.Fatal("revoked credential accepted")
	}
	if len(d.audit()) != len(rows) {
		t.Fatal("audit rows changed")
	}
}

// A heartbeat cannot set the intent; a forged override only changes what is
// shown and writes one audit row per rev.
func TestDrainHeartbeatCannotSetTheIntent(t *testing.T) {
	d := newDrainEnv(t)
	for _, rep := range []*api.DrainReport{
		{State: api.ReportDraining}, report(999, api.ReportDrained, bootA),
	} {
		if order := d.beat(rep, nil, true); order.Desired != api.DesiredServe || order.Rev != 0 {
			t.Fatalf("a heartbeat changed the intent: %+v", order)
		}
	}
	rev := d.drain(api.UntilUndrain)
	forged := report(rev, api.ReportServing, bootA)
	forged.Override = true
	for range 3 {
		if order := d.beat(forged, nil, true); order.Desired != api.DesiredDrain || order.Rev != rev {
			t.Fatal("override changed the intent")
		}
	}
	if m := d.machine(); m.Drain.State != api.DrainOverridden {
		t.Fatalf("override: %+v", m.Drain)
	}
	if n := countAction(d.audit(), store.ActionLocalUndrain); n != 1 {
		t.Fatalf("local_undrain rows: %d", n)
	}
	// Drain again after a local undrain issues a new rev.
	if r2 := d.drain(api.UntilUndrain); r2 <= rev {
		t.Fatal("no new rev after a local undrain")
	}
}

// The CLI and the dashboard racing each other leave one open interval at
// most, and one audit row per real transition.
func TestDrainConcurrentWritersLeaveOneIntervalPerTransition(t *testing.T) {
	d := newDrainEnv(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	transitions := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var change store.DrainChange
			var err error
			by := store.DrainActor{Actor: store.ActorCLI}
			switch i % 3 {
			case 0:
				change, err = d.st.SetDrain(context.Background(), d.id, api.UntilReboot, by, d.now(), false)
			case 1:
				change, err = d.st.Undrain(context.Background(), d.id, by, d.now())
			default:
				change, err = d.st.SetDrain(context.Background(), d.id, api.UntilUndrain, by, d.now(), false)
			}
			if err != nil {
				t.Error(err)
			}
			if change.Action != "" {
				mu.Lock()
				transitions++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	var open int
	_ = d.st.DB.QueryRow(`SELECT COUNT(*) FROM drains WHERE machine_id = ? AND ended_at IS NULL`, d.id).Scan(&open)
	if open > 1 {
		t.Fatalf("%d open intervals", open)
	}
	if n := len(d.audit()); n != transitions {
		t.Fatalf("%d audit rows for %d transitions", n, transitions)
	}
}

func TestDrainStopsOutliveTheirRunners(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	sig := d.now().Add(5 * time.Second).UTC().Truncate(time.Second)
	stop := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Listener: true, Drain: api.RunnerStopping,
		SignalledAt: &sig, GitHubRunnerID: 77}
	d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{stop}, true)
	// GitHub shows a job on that runner that started 3 s after the signal.
	started := sig.Add(3 * time.Second).Unix()
	if _, err := d.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, conclusion, created_at, started_at, completed_at, runner_id, machine_id, html_url)
		VALUES (5, 1, 'acme/web', 'build', 'completed', 'failure', ?, ?, ?, 77, ?, 'https://github.com/acme/web/actions/runs/1/job/5')`,
		started, started, started+20, d.id); err != nil {
		t.Fatal(err)
	}
	d.beat(report(rev, api.ReportDrained, bootA), nil, true) // the runner is gone
	m := d.machine()
	if len(m.Drain.Runners) != 1 {
		t.Fatalf("runners: %+v", m.Drain.Runners)
	}
	r := m.Drain.Runners[0]
	if r.State != api.RunnerStopped || r.SignalledAt == nil || !r.Interrupted || len(r.Jobs) != 1 || m.Drain.JobsStartedSince != 1 {
		t.Fatalf("stop: %+v jobs since %d", r, m.Drain.JobsStartedSince)
	}
}

func TestDrainCLI(t *testing.T) {
	d := newDrainEnv(t)
	other := d.mustEnroll()
	d.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+other.MachineID, api.MachinePatch{DisplayName: d.id})
	evil := d.mustEnroll()
	d.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+evil.MachineID, api.MachinePatch{DisplayName: "evil\x1b[31m\u009b-name"})
	twin := d.mustEnroll()
	d.mustStatus(http.StatusOK, "PATCH", "/api/ui/machines/"+twin.MachineID, api.MachinePatch{DisplayName: "EVIL\x1b[31m\u009b-NAME"})

	code := func(err error) int { return cliutil.Code(err) }
	// Usage.
	for _, args := range [][]string{{"drain"}, {"drain", d.id}, {"drain", d.id, "--until", "later"}, {"undrain"}} {
		if _, err := d.cli(args...); code(err) != cliutil.Usage {
			t.Fatalf("%v: exit %d", args, code(err))
		}
	}
	// An id against another machine's name is ambiguous.
	if _, err := d.cli("drain", d.id, "--until", "reboot"); code(err) != 1 || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("id vs name: %v", err)
	}
	// A name that matches two machines lists the ids, without escapes.
	_, err := d.cli("drain", "evil\x1b[31m\u009b-name", "--until", "reboot")
	if code(err) != 1 || !strings.Contains(err.Error(), evil.MachineID) || !strings.Contains(err.Error(), twin.MachineID) {
		t.Fatalf("two names: %v", err)
	}
	if strings.ContainsAny(err.Error(), "\x1b\u009b") {
		t.Fatalf("control characters printed: %q", err.Error())
	}
	if _, err := d.cli("drain", "nope", "--until", "reboot"); code(err) != 1 {
		t.Fatalf("unknown: %v", err)
	}
	// A recorded drain prints one line.
	out, err := d.cli("drain", other.MachineID, "--until", "undrain")
	if err != nil || !strings.HasPrefix(out, "pending: ") || strings.Count(out, "\n") != 1 {
		t.Fatalf("drain: %v %q", err, out)
	}
	// --wait timeouts: pending (4), draining (3), idle (5), gave up (6), drained (0).
	if _, err := d.cli("drain", other.MachineID, "--until", "undrain", "--wait", "--timeout", "0"); code(err) != 4 {
		t.Fatalf("pending: %v", err)
	}
	rev := d.machineDrain(other.MachineID).Rev
	beat := func(rep *api.DrainReport, runners []api.RunnerState) {
		d.advance(10 * time.Second)
		if runners == nil {
			runners = []api.RunnerState{}
		}
		if c, b := d.heartbeat(other.AgentToken, api.Heartbeat{SentAt: d.now(), Host: testHost("b"), RunnersOK: true, Runners: runners, Drain: rep}); c != 200 {
			t.Fatalf("%d %s", c, b)
		}
	}
	beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Name: "r\x1b1", Managed: true, Listener: true, Busy: true, Drain: api.RunnerJob}})
	_, err = d.cli("drain", other.MachineID, "--until", "undrain", "--wait", "--timeout", "5s")
	if code(err) != 3 || !strings.Contains(err.Error(), "r1 (job)") {
		t.Fatalf("draining: %v", err)
	}
	beat(report(rev, api.ReportIdle, bootA), []api.RunnerState{{RootHash: "aaaaaaaaaaaa", Managed: true, Listener: true, Drain: api.RunnerListening}})
	if _, err := d.cli("drain", other.MachineID, "--until", "undrain", "--wait", "--timeout", "0"); code(err) != 5 {
		t.Fatalf("idle: %v", err)
	}
	beat(report(rev, api.ReportDrained, bootA), nil)
	beat(report(rev, api.ReportDrained, bootA), nil)
	if out, err := d.cli("drain", other.MachineID, "--until", "undrain", "--wait", "--timeout", "0"); err != nil || !strings.Contains(out, "safe to reboot") {
		t.Fatalf("drained: %v %q", err, out)
	}
	// A superseded wait: the drain is ended while waiting.
	beat(report(rev, api.ReportIdle, bootA), nil)
	c := &cli{stdout: io.Discard, stderr: io.Discard, now: d.now, sleep: func(dur time.Duration) {
		d.advance(dur)
		_, _ = d.st.Undrain(context.Background(), other.MachineID, store.DrainActor{Actor: store.ActorDashboard}, d.now())
	}}
	err = c.main([]string{"drain", other.MachineID, "--until", "undrain", "--wait", "--timeout", "1m", "--data-dir", d.srv.Cfg.DataDir})
	if code(err) != 6 {
		t.Fatalf("superseded: %v", err)
	}
	// Data directory rules: a missing database, and a directory owned by
	// someone else.
	empty := t.TempDir()
	if err := saveConfig(Config{DataDir: empty, Listen: "127.0.0.1:7878", PublicURL: "http://127.0.0.1:7878"}); err != nil {
		t.Fatal(err)
	}
	cc := &cli{stdout: io.Discard, stderr: io.Discard}
	if err := cc.main([]string{"drain", d.id, "--until", "reboot", "--data-dir", empty}); code(err) != 1 || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("missing database: %v", err)
	}
	if _, err := os.Stat(empty + "/" + dbFileName); err == nil {
		t.Fatal("the CLI created a database")
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err := checkDataDirOwner("/"); err == nil {
			t.Fatal("a root-owned data directory was accepted")
		}
		if err := cc.main([]string{"watch", "list", "--data-dir", "/"}); err == nil {
			t.Fatal("server watch accepted another user's data directory")
		}
	}
}

func (d *drainEnv) machineDrain(id string) *api.MachineDrain {
	d.t.Helper()
	var m api.Machine
	if err := json.Unmarshal(d.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+id, nil), &m); err != nil {
		d.t.Fatal(err)
	}
	return m.Drain
}

func TestDrainLineText(t *testing.T) {
	at := time.Date(2026, 1, 2, 14, 2, 0, 0, time.UTC)
	for _, tc := range []struct {
		md   *api.MachineDrain
		want string
	}{
		{nil, "serving"},
		{&api.MachineDrain{State: api.DrainPending, Reason: api.ReasonUnsupported}, "pending: agent too old to drain"},
		{&api.MachineDrain{State: api.DrainDraining, Runners: []api.DrainRunner{{Managed: true, State: api.RunnerJob}, {Managed: true, State: api.RunnerJob}, {State: api.RunnerJob}}}, "draining: 2 jobs running"},
		{&api.MachineDrain{State: api.DrainIdle, Reason: api.ReasonListening, Runners: []api.DrainRunner{{Managed: true, State: api.RunnerListening}, {State: api.RunnerListening}}}, "idle: stop 1 listening runner"},
		{&api.MachineDrain{State: api.DrainDrained}, "drained: safe to reboot"},
		{&api.MachineDrain{State: api.DrainDraining, Stale: true, ReportedAt: &at, Runners: []api.DrainRunner{{Managed: true, State: api.RunnerJob}}}, "draining: 1 job running · offline, last known 14:02 UTC"},
	} {
		if got := drainLine(tc.md, false); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
	_ = fmt.Sprint
}

// Round 1, finding 3: two clean scans already counted, replayed after a
// newer busy snapshot, must not rebuild the streak.
func TestDrainReplayedOldScansCannotOverruleANewerBusySnapshot(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.advance(10 * time.Second)
	s1 := d.now()
	d.beatAt(s1, report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(10 * time.Second)
	s2 := d.now()
	d.beatAt(s2, report(rev, api.ReportDrained, bootA), nil, true)
	busy := []api.RunnerState{{RootHash: "bbbbbbbbbbbb", Name: "ci-1", Listener: true, Busy: true, Drain: api.RunnerJob}}
	d.beat(report(rev, api.ReportDraining, bootA), busy, true)
	d.advance(time.Second)
	d.beatAt(s1, report(rev, api.ReportDrained, bootA), nil, true)
	d.beatAt(s2, report(rev, api.ReportDrained, bootA), nil, true)
	if got := d.consumers(); got != [4]bool{} {
		t.Fatalf("replayed scans overruled a newer busy snapshot: %v", got)
	}
}

// Round 1, finding 4: a protocol-refused (426) agent cannot authorize a
// reboot or an unforced revoke.
func TestDrainProtocolRefusalInvalidatesReadiness(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(time.Second)
	if code, body := d.heartbeat(d.tok, map[string]any{"protocol_version": 99, "sent_at": d.now()}); code != http.StatusUpgradeRequired {
		t.Fatalf("refusal: %d %s", code, body)
	}
	if m := d.machine(); m.Drain == nil || !m.Drain.Stale {
		t.Fatalf("a refused machine is not stale: %+v", m.Drain)
	}
	if got := d.consumers(); got != [4]bool{} {
		t.Fatalf("a refused agent authorized readiness: %v", got)
	}
}

// Round 1, finding 5: the boot a heartbeat reports counts even when its
// runner scan failed, so changing until to reboot takes it as the baseline
// and the same boot never returns the machine.
func TestDrainUntilChangeUsesTheLatestBootEvenFromAFailedScan(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(40 * time.Second)                                // the reboot
	d.beat(report(rev, api.ReportDraining, bootB), nil, false) // first scan after boot failed
	d.drain(api.UntilReboot)
	d.advance(40 * time.Second) // a gap on the very same boot
	if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
		t.Fatal("returned to service on the boot that was current when until changed")
	}
	d.advance(40 * time.Second)
	if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
		t.Fatal("no return at the next boot")
	}
}

// Round 1, finding 6: an undrain that closes the interval before the
// heartbeat reporting a stop arrives keeps that stop with its drain.
func TestDrainUndrainRacingAStopKeepsTheStop(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.beat(report(rev, api.ReportDraining, bootA), nil, true)
	sig := d.now().Add(5 * time.Second).UTC().Truncate(time.Second)
	d.advance(6 * time.Second)
	d.mustStatus(http.StatusOK, "DELETE", "/api/ui/machines/"+d.id+"/drain", nil)
	stop := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Listener: true,
		Drain: api.RunnerStopping, SignalledAt: &sig, Interrupted: true}
	d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{stop}, true)
	stops, err := d.st.DrainStops(context.Background(), d.id, rev)
	if err != nil {
		t.Fatal(err)
	}
	if len(stops) != 1 || !stops[0].SignalledAt.Equal(sig) || !stops[0].Interrupted {
		t.Fatalf("the stop was lost: %+v", stops)
	}
	// A stop dated before the drain's request is kept, its time marked
	// uncertain (round 3: a clock correction never discards a stop).
	early := d.now().Add(-time.Hour)
	stop.RootHash, stop.SignalledAt = "cccccccccccc", &early
	d.beat(report(rev, api.ReportDraining, bootA), []api.RunnerState{stop}, true)
	stops, _ = d.st.DrainStops(context.Background(), d.id, rev)
	if len(stops) != 2 || !stops[1].TimeUncertain || !stops[1].Interrupted || stops[0].TimeUncertain {
		t.Fatalf("an early-dated stop: %+v", stops)
	}
}

// Round 1, Security L-B: a silence that began before this server process
// started was not seen by it, so it cannot return the machine.
func TestDrainSilenceBeforeServerStartDoesNotReturn(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilReboot)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(5 * time.Second)
	d.restart() // the server restarts while the machine is silent
	d.advance(40 * time.Second)
	if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
		t.Fatal("a silence that began before the server started returned the machine")
	}
	d.advance(40 * time.Second) // a silence this server saw, and a new boot
	if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
		t.Fatal("no return after a silence the server saw")
	}
}

// Round 1, Security L-A: the server refuses a root_hash that is not 12
// lowercase hex digits, and the CLI strips control characters from one.
func TestDrainRootHashIsHexAndStrippedInTheCLI(t *testing.T) {
	d := newDrainEnv(t)
	for _, bad := range []string{"\x1b]0;pwned\a", "ABCDEF012345", "abcdef01234", "abcdef0123456", "zzzzzzzzzzzz"} {
		code, _ := d.heartbeat(d.tok, api.Heartbeat{SentAt: d.now(), Host: testHost("b"), RunnersOK: true,
			Runners: []api.RunnerState{{RootHash: bad}}})
		if code != http.StatusBadRequest {
			t.Fatalf("root_hash %q: %d", bad, code)
		}
	}
	err := waitTimeout(&api.MachineDrain{State: api.DrainDraining, Runners: []api.DrainRunner{{RootHash: "\x1b[2J\u009bx", State: api.RunnerJob}}})
	if strings.ContainsAny(err.Error(), "\x1b\u009b") {
		t.Fatalf("control characters printed: %q", err.Error())
	}
}

// Round 2, finding 1: an older boot report never replaces the baseline and
// never returns the machine, with or without a silence before it.
func TestDrainOutOfOrderBootReportDoesNotReturn(t *testing.T) {
	t.Run("after a gap", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		old := d.now()
		d.beat(report(rev, api.ReportDrained, bootB), nil, true) // fast reboot to B
		d.advance(40 * time.Second)
		if order := d.beatAt(old, report(rev, api.ReportDrained, bootA), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("an older boot report returned the machine")
		}
	})
	t.Run("without a gap, then a real gap on the same boot", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDrained, bootA), nil, true)
		old := d.now()
		d.beat(report(rev, api.ReportDrained, bootB), nil, true)
		d.advance(5 * time.Second)
		d.beatAt(old, report(rev, api.ReportDrained, bootA), nil, true) // late copy of A
		d.advance(40 * time.Second)
		if order := d.beat(report(rev, api.ReportDrained, bootB), nil, true); order.Desired != api.DesiredDrain {
			t.Fatal("a late report replaced the baseline, and the same boot returned the machine")
		}
	})
}

// Round 2, finding 2: an until edit before the first acknowledgement does
// not make the first acknowledgement look like a second boot.
func TestDrainUntilEditBeforeAcknowledgementDoesNotReturnOnTheApplyingBoot(t *testing.T) {
	d := newDrainEnv(t)
	d.beat(&api.DrainReport{State: api.ReportServing, Boot: bootA}, nil, true)
	d.advance(60 * time.Second) // offline, last seen on boot A
	rev := d.drain(api.UntilUndrain)
	d.drain(api.UntilReboot)
	d.advance(30 * time.Second)
	// Boot B receives the instruction; its first acknowledgement comes after
	// a gap.
	if order := d.beat(report(rev, api.ReportDraining, bootB), nil, true); order.Desired != api.DesiredDrain {
		t.Fatal("the boot that applied the drain returned the machine")
	}
	d.advance(40 * time.Second)
	if order := d.beat(report(rev, api.ReportDrained, bootC), nil, true); order.Desired != api.DesiredServe {
		t.Fatal("no return at the boot after the acknowledgement")
	}
}

// Round 2, finding 3: a stop is recorded even when the same report returns
// the machine, and an agent clock behind the server's does not make a real
// stop look older than the request.
func TestDrainStopEvidenceSurvivesAReturnAndClockSkew(t *testing.T) {
	t.Run("the report that returns the machine", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilReboot)
		d.beat(report(rev, api.ReportDraining, bootA), nil, true)
		sig := d.now().Add(2 * time.Second).UTC().Truncate(time.Second)
		d.advance(40 * time.Second)
		stop := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Drain: api.RunnerStopped, SignalledAt: &sig, Interrupted: true}
		if order := d.beat(report(rev, api.ReportDrained, bootB), []api.RunnerState{stop}, true); order.Desired != api.DesiredServe {
			t.Fatal("setup: no return")
		}
		stops, _ := d.st.DrainStops(context.Background(), d.id, rev)
		if len(stops) != 1 || !stops[0].Interrupted {
			t.Fatalf("the stop was lost on return: %+v", stops)
		}
	})
	t.Run("an agent clock 25 s slow", func(t *testing.T) {
		d := newDrainEnv(t)
		rev := d.drain(api.UntilUndrain)
		requested := d.now()
		d.advance(20 * time.Second)
		slow := -25 * time.Second
		sig := d.now().Add(slow).UTC().Truncate(time.Second) // 20 s after the request, by a slow clock
		stop := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Listener: true, Drain: api.RunnerStopping, SignalledAt: &sig}
		d.beatAt(d.now().Add(slow), report(rev, api.ReportDraining, bootA), []api.RunnerState{stop}, true)
		stops, _ := d.st.DrainStops(context.Background(), d.id, rev)
		if len(stops) != 1 {
			t.Fatal("a stop from a slow agent clock was discarded as older than the request")
		}
		if got := stops[0].SignalledAt.Sub(requested); got < 15*time.Second || got > 25*time.Second {
			t.Fatalf("stop time not on the server's clock: %s after the request", got)
		}
	})
}

// Round 2, finding 4: copies of one future-dated clean scan get rewritten
// sent_at values; they never extend the streak.
func TestDrainFutureDatedScansDoNotAuthorize(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	future := d.now().Add(time.Hour)
	d.advance(10 * time.Second)
	d.beatAt(future, report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(10 * time.Second)
	d.beatAt(future, report(rev, api.ReportDrained, bootA), nil, true)
	if got := d.consumers(); got != [4]bool{} {
		t.Fatalf("two copies of a future-dated scan authorized readiness: %v", got)
	}
}

// Round 2, follow-up: an older clean repeat, which snapshot ordering
// rejects, leaves a fresh streak as it is.
func TestDrainOlderCleanRepeatLeavesTheStreak(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	d.advance(10 * time.Second)
	first := d.now()
	d.beatAt(first, report(rev, api.ReportDrained, bootA), nil, true)
	d.beat(report(rev, api.ReportDrained, bootA), nil, true)
	d.advance(time.Second)
	d.beatAt(first, report(rev, api.ReportDrained, bootA), nil, true)
	if got := d.consumers(); got != [4]bool{true, true, true, true} {
		t.Fatalf("an older clean repeat changed the streak: %v", got)
	}
}

// Round 2, follow-up: a launcher no runner row names reads "stop this
// launcher", not "confirming for 60 s".
func TestDrainOrphanLauncherHasItsOwnReason(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	r := report(rev, api.ReportIdle, bootA)
	r.Launchers = 1
	d.beat(r, nil, true)
	if m := d.machine(); m.Drain.State != api.DrainIdle || m.Drain.Reason != api.ReasonLauncher {
		t.Fatalf("orphan launcher: %+v", m.Drain)
	}
	if line := drainLine(d.machine().Drain, false); !strings.Contains(line, "launcher with no known runner is still running") || strings.Contains(line, "stop") {
		t.Fatalf("CLI line %q", line)
	}
}

// Round 3: a wall-clock correction never discards a genuine stop. Both of
// the reviewer's fixtures, through the runner snapshot and through the
// report's own stop list.
func TestDrainClockCorrectionNeverDiscardsAStop(t *testing.T) {
	type via func(d *drainEnv, rev int64, sent time.Time, sig time.Time, state string) api.DrainOrder
	viaRunners := func(d *drainEnv, rev int64, sent, sig time.Time, state string) api.DrainOrder {
		stop := api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", Managed: true, Drain: api.RunnerStopped, SignalledAt: &sig, Interrupted: true}
		return d.beatAt(sent, report(rev, state, bootB), []api.RunnerState{stop}, true)
	}
	viaReport := func(d *drainEnv, rev int64, sent, sig time.Time, state string) api.DrainOrder {
		r := report(rev, state, bootB)
		r.Stops = []api.StopReport{{Rev: rev, RootHash: "aaaaaaaaaaaa", Name: "build-1-abcd", SignalledAt: sig, Interrupted: true}}
		return d.beatAt(sent, r, nil, true)
	}
	for name, send := range map[string]via{"runner snapshot": viaRunners, "report stops": viaReport} {
		t.Run(name+": clock corrected between the stop and the report", func(t *testing.T) {
			d := newDrainEnv(t)
			rev := d.drain(api.UntilReboot)
			requested := d.now()
			d.beat(report(rev, api.ReportDraining, bootA), nil, true)
			// The stop: 20 s into the drain, on a clock 45 s slow.
			sig := requested.Add(20*time.Second - 45*time.Second).UTC().Truncate(time.Second)
			d.advance(60 * time.Second) // no connectivity, then a reboot; the clock is right again
			if order := send(d, rev, d.now(), sig, api.ReportDrained); order.Desired != api.DesiredServe {
				t.Fatal("setup: the report should return the machine")
			}
			stops, _ := d.st.DrainStops(context.Background(), d.id, rev)
			if len(stops) != 1 || !stops[0].TimeUncertain || !stops[0].Interrupted {
				t.Fatalf("the stop was discarded or lost its flags: %+v", stops)
			}
		})
		t.Run(name+": an older snapshot stamped by a fast clock", func(t *testing.T) {
			d := newDrainEnv(t)
			rev := d.drain(api.UntilUndrain)
			d.advance(10 * time.Second)
			d.beatAt(d.now().Add(60*time.Second), report(rev, api.ReportDraining, bootA), nil, true) // clock 60 s fast
			d.advance(10 * time.Second)
			sig := d.now().UTC().Truncate(time.Second) // the clock is corrected; the stop happens now
			d.mustStatus(http.StatusOK, "DELETE", "/api/ui/machines/"+d.id+"/drain", nil)
			d.advance(5 * time.Second)
			send(d, rev, d.now(), sig, api.ReportDraining) // older than the stored snapshot
			stops, _ := d.st.DrainStops(context.Background(), d.id, rev)
			if len(stops) != 1 || stops[0].TimeUncertain || !stops[0].Interrupted {
				t.Fatalf("the stop was suppressed by an older snapshot: %+v", stops)
			}
		})
	}
}

// Round 3: the reply acknowledges reported stops only once they are stored
// with their drain, and only for a drain of this machine.
func TestDrainReplyAcknowledgesRecordedStops(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	r := report(rev, api.ReportDraining, bootA)
	r.Stops = []api.StopReport{
		{Rev: rev, RootHash: "aaaaaaaaaaaa", SignalledAt: d.now()},
		{Rev: rev + 999, RootHash: "bbbbbbbbbbbb", SignalledAt: d.now()}, // no such drain
	}
	d.advance(10 * time.Second)
	code, body := d.heartbeat(d.tok, api.Heartbeat{SentAt: d.now(), Host: testHost("b"), RunnersOK: true, Runners: []api.RunnerState{}, Drain: r})
	var resp api.HeartbeatResponse
	if code != http.StatusOK || json.Unmarshal(body, &resp) != nil {
		t.Fatalf("%d %s", code, body)
	}
	if len(resp.StopsRecorded) != 1 || resp.StopsRecorded[0] != (api.StopAck{Rev: rev, RootHash: "aaaaaaaaaaaa"}) {
		t.Fatalf("acks %+v", resp.StopsRecorded)
	}
	r.Stops = []api.StopReport{{Rev: rev, RootHash: "\x1b[0m", SignalledAt: d.now()}}
	if code, _ := d.heartbeat(d.tok, api.Heartbeat{SentAt: d.now(), Host: testHost("b"), Drain: r}); code != http.StatusBadRequest {
		t.Fatalf("a bad stop root_hash: %d", code)
	}
}

// #122 review: drained while a runner the agent only watches is mid-job is
// never "safe to reboot", and `server drain --wait` does not exit 0.
func TestDrainObservedJobIsNotSafeToReboot(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	busy := api.RunnerState{RootHash: "cccccccccccc", Name: "other-1", Listener: true, Busy: true, Drain: api.RunnerJob}
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{busy}, true)
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{busy}, true)
	m := d.machine()
	if m.Drain.State != api.DrainDrained || m.Drain.ObservedJobs != 1 {
		t.Fatalf("drain: %+v", m.Drain)
	}
	if line := drainLine(m.Drain, false); strings.Contains(line, "safe to reboot") || !strings.Contains(line, "a reboot would interrupt it") {
		t.Fatalf("line %q", line)
	}
	out, err := d.cli("drain", d.id, "--until", api.UntilUndrain, "--wait", "--timeout", "0")
	if cliutil.Code(err) != drainExitIdle || strings.Contains(out, "safe to reboot") {
		t.Fatalf("--wait: exit %d, out %q, err %v", cliutil.Code(err), out, err)
	}
	var ov api.Overview
	if err := json.Unmarshal(d.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil), &ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Draining) != 1 || ov.Draining[0].ObservedJobs != 1 {
		t.Fatalf("overview: %+v", ov.Draining)
	}
	// The job ends: safe to reboot again.
	idle := busy
	idle.Busy, idle.Drain = false, api.RunnerListening
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{idle}, true)
	if _, err := d.cli("drain", d.id, "--until", api.UntilUndrain, "--wait", "--timeout", "0"); err != nil {
		t.Fatalf("after the job: %v", err)
	}
}

// #122 review: an observed runner sharing a name or GitHub id with a
// managed runner never hides the managed runner's job.
func TestDrainManagedJobHoldsDespiteObservedNameClash(t *testing.T) {
	for _, tc := range []struct {
		name, observedName string
		observedID         int64
	}{
		{"same name, other id", "build-1-abcd", 77},
		{"same id, other name", "other-1", 78},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDrainEnv(t)
			rev := d.drain(api.UntilUndrain)
			managed := api.RunnerState{RootHash: "dddddddddddd", Name: "build-1-abcd", GitHubRunnerID: 78, Managed: true, Drain: api.RunnerStopped}
			observed := api.RunnerState{RootHash: "cccccccccccc", Name: tc.observedName, GitHubRunnerID: tc.observedID, Listener: true, Drain: api.RunnerListening}
			if _, err := d.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, runner_id, runner_name) VALUES (1, 1, 'acme/web', 'build', 'in_progress', 1, 78, 'build-1-abcd')`); err != nil {
				t.Fatal(err)
			}
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{managed, observed}, true)
			d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{managed, observed}, true)
			for i, got := range d.consumers() {
				if got {
					t.Errorf("consumer %d says drained while a managed runner's job runs", i)
				}
			}
		})
	}
}

// Codex #125: GitHub shows a job on an observed runner while the agent's
// last scan shows only its listener. Not safe to reboot; a job a managed
// runner also matches is not counted as observed.
func TestDrainObservedJobFromGitHubIsNotSafeToReboot(t *testing.T) {
	d := newDrainEnv(t)
	rev := d.drain(api.UntilUndrain)
	observed := api.RunnerState{RootHash: "cccccccccccc", Name: "other-1", GitHubRunnerID: 77, Listener: true, Drain: api.RunnerListening}
	if _, err := d.st.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, machine_id, runner_id, runner_name) VALUES (1, 1, 'acme/web', 'build', 'in_progress', 1, ?, 77, 'other-1')`, d.id); err != nil {
		t.Fatal(err)
	}
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{observed}, true)
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{observed}, true)
	m := d.machine()
	if m.Drain.State != api.DrainDrained || m.Drain.ObservedJobs != 1 {
		t.Fatalf("drain: %+v", m.Drain)
	}
	out, err := d.cli("drain", d.id, "--until", api.UntilUndrain, "--wait", "--timeout", "0")
	if cliutil.Code(err) != drainExitIdle || strings.Contains(out, "safe to reboot") {
		t.Fatalf("--wait: exit %d, out %q", cliutil.Code(err), out)
	}
	// The same name on a managed runner: the job is the managed runner's.
	managed := api.RunnerState{RootHash: "dddddddddddd", Name: "other-1", Managed: true, Drain: api.RunnerStopped}
	d.beat(report(rev, api.ReportDrained, bootA), []api.RunnerState{observed, managed}, true)
	if m := d.machine(); m.Drain.ObservedJobs != 0 {
		t.Fatalf("counted a managed runner's job as observed: %+v", m.Drain)
	}
}
