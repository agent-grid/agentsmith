package agent

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	testBoot  = "0123456789ab"
	testPause = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// testWatch is a watch of a command that is there and answers with ask.
func testWatch(t *testing.T, ask func() ([]byte, int, error)) *pauseWatch {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentsmith-pause")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	boot := time.Now().Add(-time.Hour)
	return &pauseWatch{path: path, boot: testBoot, limit: pauseLimit, ask: ask,
		uptime: func() (uint64, error) { return uint64(time.Since(boot).Seconds()), nil }}
}

func say(s string, exit int) func() ([]byte, int, error) {
	return func() ([]byte, int, error) { return []byte(s), exit, nil }
}

func wantLook(t *testing.T, step string, got *api.PauseLook, state, reason string) {
	t.Helper()
	if got == nil || got.State != state || got.Reason != reason {
		t.Fatalf("%s: %+v, want %s %s", step, got, state, reason)
	}
}

// The agent runs one command, without arguments, a key or anything else to ask.
func TestPauseCommandAsksOnlyForStatus(t *testing.T) {
	cmd := pauseCommand(io.Discard)
	in, err := io.ReadAll(cmd.Stdin)
	if err != nil || string(in) != `{"v":1,"do":"status"}` {
		t.Fatalf("request %q, %v", in, err)
	}
	if got := strings.Join(cmd.Args, " "); got != "/usr/bin/sudo -n /usr/local/libexec/agentsmith-pause" || cmd.Path != "/usr/bin/sudo" {
		t.Fatalf("command %q", got)
	}
	if len(cmd.Env) != 1 || cmd.Stderr != nil {
		t.Fatalf("environment %d, stderr %v", len(cmd.Env), cmd.Stderr)
	}
}

func TestPauseAnswers(t *testing.T) {
	const about = `"id":"` + testPause + `","boot":"` + testBoot + `","at":"2026-01-02T03:04:05Z"`
	for name, tc := range map[string]struct {
		out                 string
		exit                int
		err                 error
		state, reason, code string
		frozen              int64
	}{
		"idle":              {out: `{"v":1,"state":"idle",` + about + `}`, state: api.PauseIdle},
		"paused":            {out: `{"v":1,"state":"paused","frozen_for":61,"thaw_in":179,"runners":[{"id":11,"state":"frozen"}],` + about + `}`, state: api.PausePaused, frozen: 61},
		"sealed":            {out: `{"v":1,"state":"sealed","runners":[{"id":11,"state":"held"}],` + about + `}`, state: api.PauseSealed},
		"undoing, exit 1":   {out: `{"v":1,"state":"undoing","code":"thaw_failed","runner":11,"frozen_for":301,` + about + `}`, exit: 1, state: api.PauseUndoing, code: "thaw_failed", frozen: 301},
		"it can't tell":     {out: `{"v":1,"code":"busy"}`, exit: 1, state: api.PauseUnknown, reason: api.PauseNoState, code: "busy"},
		"sudo refuses":      {exit: 1, state: api.PauseUnknown, reason: api.PauseFailed},
		"no sudo":           {err: errors.New("no such file"), state: api.PauseUnknown, reason: api.PauseFailed},
		"not JSON":          {out: "idle", state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"cut off":           {out: `{"v":1,"state":"idle"`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"two answers":       {out: `{"v":1,"state":"idle",` + about + `}{}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"too long":          {out: `{"v":1,"state":"idle",` + about + `}` + strings.Repeat(" ", maxPauseAnswer), state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"another version":   {out: `{"v":2,"state":"idle",` + about + `}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"a new state":       {out: `{"v":1,"state":"melting",` + about + `}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"the agent's state": {out: `{"v":1,"state":"no_command",` + about + `}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"nothing in it":     {out: `{"v":1}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"no boot":           {out: `{"v":1,"state":"idle"}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"another boot":      {out: `{"v":1,"state":"idle","boot":"ffffffffffff"}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"idle, exit 1":      {out: `{"v":1,"state":"idle",` + about + `}`, exit: 1, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"a code, exit 0":    {out: `{"v":1,"state":"sealed","code":"kill_failed",` + about + `}`, state: api.PauseUnknown, reason: api.PauseBadAnswer},
		"killed":            {out: `{"v":1,"state":"idle",` + about + `}`, exit: -1, state: api.PauseUnknown, reason: api.PauseBadAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := testWatch(t, func() ([]byte, int, error) { return []byte(tc.out), tc.exit, tc.err })
				w.start()
				synctest.Wait()
				got := w.report(time.Now())
				wantLook(t, "answer", got, tc.state, tc.reason)
				if got.Code != tc.code || got.FrozenFor != tc.frozen || got.Boot != testBoot || got.UptimeS != 3600 || !got.At.Equal(time.Now()) {
					t.Fatalf("%+v", got)
				}
				if known := tc.state != api.PauseUnknown; known != (got.ID == testPause) {
					t.Fatalf("id: %+v", got)
				}
			})
		})
	}
}

func TestPauseMissingCommandIsNotAsked(t *testing.T) {
	w := testWatch(t, func() ([]byte, int, error) { t.Error("asked"); return nil, 0, nil })
	path := w.path
	w.path += "-gone"
	w.start()
	got := w.report(time.Now())
	wantLook(t, "missing", got, api.PauseNoCommand, "")
	// What can't be looked at isn't known to be missing.
	w.path = filepath.Join(path, "agentsmith-pause") // below a file
	if _, err := os.Lstat(w.path); errors.Is(err, os.ErrNotExist) {
		t.Skip("this system calls that missing")
	}
	w.start()
	wantLook(t, "in doubt", w.report(time.Now()), api.PauseUnknown, api.PauseFailed)
}

// A command that hangs delays no report and gets no second call beside it, and
// an answer that comes too late doesn't count.
func TestPauseHangingCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		answer := make(chan struct{})
		const idle = `{"v":1,"state":"idle","boot":"` + testBoot + `"}`
		w := testWatch(t, func() ([]byte, int, error) {
			if calls.Add(1) == 2 {
				<-answer
			}
			return []byte(idle), 0, nil
		})
		tick := func(step, state, reason string) *api.PauseLook {
			t.Helper()
			before := time.Now()
			w.start()
			got := w.report(time.Now())
			if time.Since(before) != 0 {
				t.Fatalf("%s: the report waited %v", step, time.Since(before))
			}
			wantLook(t, step, got, state, reason)
			synctest.Wait()
			time.Sleep(10 * time.Second)
			return got
		}
		wantLook(t, "before the first look", w.report(time.Now()), api.PauseUnknown, api.PausePending)
		w.start()
		synctest.Wait()
		time.Sleep(pauseEvery)
		if got := tick("hangs since now", api.PauseIdle, ""); time.Since(got.At) != pauseEvery+10*time.Second {
			t.Fatalf("the answer before it is from %v ago", time.Since(got.At))
		}
		for range 5 {
			if got := tick("hangs", api.PauseUnknown, api.PauseTimeout); time.Since(got.At) != 10*time.Second || got.Boot != testBoot || got.UptimeS == 0 {
				t.Fatalf("%+v", got)
			}
		}
		if calls.Load() != 2 {
			t.Fatalf("%d calls while one hangs", calls.Load()-1)
		}
		close(answer)
		synctest.Wait()
		wantLook(t, "a late answer", w.report(time.Now()), api.PauseUnknown, api.PauseTimeout)
		w.start()
		synctest.Wait()
		wantLook(t, "the next call", w.report(time.Now()), api.PauseIdle, "")
		time.Sleep(pauseKeep + time.Second)
		wantLook(t, "an old answer", w.report(time.Now()), api.PauseUnknown, api.PausePending)
	})
}

// The fields that say more are passed on when the command sends them.
func TestPauseAnswerSaysMore(t *testing.T) {
	w := testWatch(t, say(`{"v":1,"state":"undoing","code":"working","id":"`+testPause+`","boot":"`+testBoot+`","undoing_for":7,"killed":"yes","killed_ago":95,
		"killed_at_unreliable":"2026-01-02T03:02:42Z","last":{"how":"timer","id":"`+strings.Repeat("b", 32)+`","boot":"`+testBoot+`","runners":[101,102],"ended_ago":12,
		"ended_at_unreliable":"2026-01-02T03:04:05Z","killed":"no","new_field":1},"new_field":1}`, 1))
	w.start()
	for end := time.Now().Add(10 * time.Second); w.report(time.Now()).Reason == api.PausePending && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	got := w.report(time.Now())
	wantLook(t, "undoing", got, api.PauseUndoing, "")
	if got.Code != api.PauseWorking || got.UndoingFor != 7 || got.Killed != api.PauseKilledYes || got.KilledAgo != 95 ||
		!got.KilledAtUnreliable.Equal(time.Date(2026, 1, 2, 3, 2, 42, 0, time.UTC)) {
		t.Fatalf("%+v", got)
	}
	if l := got.Last; l == nil || l.How != "timer" || l.ID != strings.Repeat("b", 32) || len(l.Runners) != 2 || l.EndedAgo != 12 || l.Killed != api.PauseKilledNo ||
		!l.EndedAtUnreliable.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("%+v", l)
	}
}

// While no pause is open, one call a minute is enough. With an open one, or
// without a clear answer, every heartbeat asks.
func TestPauseHowOftenItAsks(t *testing.T) {
	const about = `"id":"` + testPause + `","boot":"` + testBoot + `"}`
	for name, tc := range map[string]struct {
		out  string
		exit int
		want int32 // calls in two minutes of heartbeats
	}{
		"idle":     {`{"v":1,"state":"idle",` + about, 0, 2},
		"paused":   {`{"v":1,"state":"paused",` + about, 0, 12},
		"sealed":   {`{"v":1,"state":"sealed",` + about, 0, 12},
		"undoing":  {`{"v":1,"state":"undoing",` + about, 0, 12},
		"unknown":  {`{"v":1,"code":"state_failed"}`, 1, 12},
		"no sudo":  {"", 1, 12},
		"nonsense": {"idle", 0, 12},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				w := testWatch(t, func() ([]byte, int, error) { calls.Add(1); return []byte(tc.out), tc.exit, nil })
				for range 12 {
					w.start()
					synctest.Wait()
					if got := w.report(time.Now()); got.Reason == api.PausePending {
						t.Fatalf("the answer was forgotten: %+v", got)
					}
					time.Sleep(10 * time.Second)
				}
				if calls.Load() != tc.want {
					t.Fatalf("%d calls, want %d", calls.Load(), tc.want)
				}
			})
		})
	}
}

// A new agent with an old server, which knows nothing of the pause: the
// heartbeat is taken. While the server refuses this agent, nothing is asked.
func TestPauseInTheHeartbeat(t *testing.T) {
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONReply(w, 200, map[string]any{"server_time": time.Now()})
	})
	ticks := 0
	a := testLoop(t, enrolledHandshakeHome(t, srv.URL), &ticks)
	var calls atomic.Int32
	a.pause = testWatch(t, func() ([]byte, int, error) {
		calls.Add(1)
		return []byte(`{"v":1,"state":"sealed","code":"kill_failed","boot":"` + testBoot + `","id":"` + testPause + `"}`), 1, nil
	})
	settled := func() {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			a.pause.mu.Lock()
			done := a.pause.since.IsZero()
			a.pause.mu.Unlock()
			if done {
				return
			}
			if time.Now().After(end) {
				t.Fatal("the look does not end")
			}
		}
	}
	a.tick(t.Context(), time.Now())
	settled()
	a.tick(t.Context(), time.Now())
	settled()
	srv.mu.Lock()
	bodies := srv.bodies["/api/agent/v1/heartbeat"]
	srv.mu.Unlock()
	var beat api.Heartbeat
	if len(bodies) != 2 || json.Unmarshal([]byte(bodies[1]), &beat) != nil || beat.Pause == nil {
		t.Fatalf("heartbeats: %v", bodies)
	}
	if p := beat.Pause; p.State != api.PauseSealed || p.Code != "kill_failed" || p.ID != testPause || p.Boot != testBoot || p.At.After(beat.SentAt) && p.At.Sub(beat.SentAt) > time.Second {
		t.Fatalf("report %+v", p)
	}
	if len(a.queued) != 0 {
		t.Fatal("the old server did not take the heartbeat")
	}

	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		writeJSONReply(w, http.StatusUpgradeRequired, refusal(api.ReasonAgentTooOld, "v9.0.0"))
	})
	now := time.Now()
	a.tick(t.Context(), now)
	settled()
	asked := calls.Load()
	a.tick(t.Context(), now.Add(10*time.Second))
	settled()
	if calls.Load() != asked {
		t.Fatal("asked for a heartbeat that is not sent")
	}
}
