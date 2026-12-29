package server

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// pauseLines is the log's lines on the fast read's pause, without their times.
func pauseLines(t *testing.T, logs *syncBuffer) (out []string) {
	t.Helper()
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "asa_") || strings.Contains(line, "http://") || strings.Contains(line, "the fast queue read is ") && strings.Contains(line, "acme") {
			t.Errorf("a token, a URL or a repository in the log: %s", line)
		}
		if _, text, ok := strings.Cut(line, "the fast queue read is "); ok {
			out = append(out, strings.TrimSpace(text))
		}
	}
	return out
}

// A pause of the fast read has one line in the log when it begins and one when
// it is over, also over a restart, and MCP says why and until when (#839).
func TestQueuePauseIsSaid(t *testing.T) {
	for _, tc := range []struct {
		reason string
		begin  func(e *queueEnv, b *githubBudget)
	}{
		{api.GitHubPauseReserve, func(e *queueEnv, _ *githubBudget) {
			e.hub.edit(func() { e.hub.remaining = githubRateReserve - 100 }) // the read learns it from its first answer
		}},
		{api.GitHubPauseBudget, func(e *queueEnv, b *githubBudget) { b.FastMinutes = map[int64]int{e.t0.Unix(): 400} }},
		{api.GitHubPauseRetry, func(e *queueEnv, b *githubBudget) { b.RetryAt = e.t0.Add(9 * time.Minute) }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			e := queueTest(t, "acme/web")
			logs := &syncBuffer{}
			e.s.Log = newLogger(logs, true)
			said := func(when string, paused bool) {
				t.Helper()
				gh := e.status()
				gh.Configured = true
				q := gh.Queue
				reason, until := "", (*mcp.Time)(nil)
				if paused {
					reason, until = tc.reason, mcp.TimePtr(q.PausedUntil)
					if until == nil || !q.PausedUntil.After(e.now) || q.PausedSince == nil || !q.PausedSince.Equal(e.t0.Add(2*time.Minute)) {
						t.Fatalf("%s: %+v", when, q)
					}
				} else if q.PausedUntil != nil || q.PausedSince != nil {
					t.Fatalf("%s: %+v", when, q)
				}
				same := func(got *mcp.Time) bool { return (got == nil) == (until == nil) && (got == nil || *got == *until) }
				if m := mcpSync(gh, e.now); m.QueuePauseReason != reason || !same(m.QueuePausedUntil) {
					t.Errorf("%s: github %+v", when, m)
				}
				open := mcpOpenJobs(gh, e.now, e.now)
				if open.QueuePauseReason != reason || !same(open.QueuePausedUntil) {
					t.Errorf("%s: open_jobs %+v", when, open)
				}
				if b, err := json.Marshal(open); err != nil || strings.Contains(string(b), "queue_pause") != paused {
					t.Errorf("%s: open_jobs %s, %v", when, b, err)
				}
				it := queueReadStale(gh, e.now)
				if !paused {
					if it != nil && (it.Evidence.PauseReason != "" || it.Evidence.PausedUntil != nil || strings.Contains(it.Summary, "paused")) {
						t.Errorf("%s: %+v", when, it)
					}
					return
				}
				if it == nil || it.Evidence.PauseReason != reason || !same(it.Evidence.PausedUntil) ||
					!strings.Contains(it.Summary, " is paused until "+q.PausedUntil.UTC().Format("15:04")+" UTC ("+reason+")") {
					t.Errorf("%s: %+v", when, it)
				}
			}
			e.read(time.Minute)
			said("before", false)

			e.hub.add("acme/web", 1, e.t0.Add(61*time.Second), "queued", selfHosted, "queued")
			e.budget(func(b *githubBudget) { tc.begin(e, b) })
			e.read(2 * time.Minute)
			said("at the start", true)
			until := *e.status().Queue.PausedUntil
			e.read(2*time.Minute + 20*time.Second)
			said("at the next read", true)

			old := e.s // a restart
			var err error
			if e.s, err = New(old.Cfg, old.Store, newLogger(logs, true)); err != nil {
				t.Fatal(err)
			}
			e.s.Now, e.s.jobs.githubBase = old.Now, old.jobs.githubBase
			e.read(2*time.Minute + 40*time.Second)
			said("after a restart", true)

			e.hub.edit(func() { e.hub.remaining = 4200 })
			over := until.Sub(e.t0) + time.Second
			e.read(over)
			said("when it is over", false)
			e.read(over + time.Minute)

			lines := pauseLines(t, logs)
			if len(lines) != 2 {
				t.Fatalf("%d lines: %q", len(lines), lines)
			}
			if !strings.HasPrefix(lines[0], `paused" reason=`+tc.reason+" until="+until.Format("2006-01-02T15:04")) || !strings.Contains(lines[0], " remaining=") {
				t.Errorf("first line %q", lines[0])
			}
			if want := `no longer paused" reason=` + tc.reason + " paused_s=" + strconv.Itoa(int(over.Seconds())-120); lines[1] != want {
				t.Errorf("last line %q, want %q", lines[1], want)
			}
		})
	}
}

// pausedEnv is a queueEnv whose fast read is paused since t0+2m, until t0+9m,
// with the line of the beginning in logs.
func pausedEnv(t *testing.T) (*queueEnv, *syncBuffer) {
	t.Helper()
	e := queueTest(t, "acme/web")
	logs := &syncBuffer{}
	e.s.Log = newLogger(logs, true)
	e.budget(func(b *githubBudget) { b.RetryAt = e.t0.Add(9 * time.Minute) })
	e.read(2 * time.Minute)
	if q := e.status().Queue; q.PauseReason != api.GitHubPauseRetry || len(pauseLines(t, logs)) != 1 {
		t.Fatalf("%+v, %q", q, pauseLines(t, logs))
	}
	return e, logs
}

func (e *queueEnv) budget(edit func(b *githubBudget)) {
	e.Helper()
	var key string
	if _, err := e.s.Store.GetState(e.Context(), "github_poll_budget_key", &key); err != nil {
		e.Fatal(err)
	}
	if err := e.s.editGitHubBudget(e.Context(), key, func(b *githubBudget) error { edit(b); return nil }); err != nil {
		e.Fatal(err)
	}
}

// The end of a pause is said once it is stored: a read that the server's stop or
// a failed write ends before that says nothing, and the next one says it once.
func TestQueuePauseEndIsSaidOnce(t *testing.T) {
	end := `no longer paused" reason=github_retry paused_s=`
	t.Run("server stops", func(t *testing.T) {
		e, logs := pausedEnv(t)
		for i := range 3 {
			ctx, cancel := context.WithCancel(t.Context())
			e.hub.edit(func() { e.hub.tick = func(string) { cancel() } })
			e.now = e.t0.Add(time.Duration(10+i) * time.Minute)
			_, _ = e.s.queueCycle(ctx)
			if ctx.Err() == nil {
				t.Fatal("no request was sent")
			}
			cancel()
		}
		if lines := pauseLines(t, logs); len(lines) != 1 {
			t.Fatalf("before it is stored: %q", lines)
		}
		e.hub.edit(func() { e.hub.tick = nil })
		e.read(13 * time.Minute)
		e.read(14 * time.Minute)
		if lines := pauseLines(t, logs); len(lines) != 2 || lines[1] != end+"660" {
			t.Errorf("%q", lines)
		}
	})
	t.Run("write fails", func(t *testing.T) {
		e, logs := pausedEnv(t)
		exec := func(q string) {
			t.Helper()
			if _, err := e.s.Store.DB.ExecContext(t.Context(), q); err != nil {
				t.Fatal(err)
			}
		}
		exec(`CREATE TRIGGER no_lists BEFORE UPDATE ON state WHEN NEW.key = 'github_queue_lists' BEGIN SELECT RAISE(ABORT, 'full'); END`)
		for i := range 3 {
			e.now = e.t0.Add(time.Duration(10+i) * time.Minute)
			if _, err := e.s.queueCycle(t.Context()); err == nil {
				t.Fatal("the write did not fail")
			}
		}
		if lines := pauseLines(t, logs); len(lines) != 1 {
			t.Fatalf("before it is stored: %q", lines)
		}
		exec(`DROP TRIGGER no_lists`)
		e.read(13 * time.Minute)
		if lines := pauseLines(t, logs); len(lines) != 2 || lines[1] != end+"660" {
			t.Errorf("%q", lines)
		}
	})
	t.Run("clock set back a little", func(t *testing.T) {
		e, logs := pausedEnv(t)
		e.budget(func(b *githubBudget) { b.RetryAt = time.Time{} })
		e.read(2*time.Minute - 3*time.Second)
		if lines := pauseLines(t, logs); len(lines) != 2 || lines[1] != end+"0" {
			t.Errorf("%q", lines)
		}
	})
}

// A pause ends with its credential. When the next one is paused too, for the
// same reason, that is a new pause.
func TestQueuePauseEndsWithItsCredential(t *testing.T) {
	e, logs := pausedEnv(t)
	if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTOTHER"); err != nil {
		t.Fatal(err)
	}
	e.now = e.t0.Add(3 * time.Minute)
	exec := func(q string) {
		t.Helper()
		if _, err := e.s.Store.DB.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"github_queue_lists", "github_queue"} { // a write that fails loses no line
		exec(`CREATE TRIGGER no_write BEFORE UPDATE ON state WHEN NEW.key = '` + key + `' BEGIN SELECT RAISE(ABORT, 'full'); END`)
		if _, err := e.s.pollCycle(t.Context()); err == nil {
			t.Fatalf("the write of %s did not fail", key)
		}
		exec(`DROP TRIGGER no_write`)
		if lines := pauseLines(t, logs); len(lines) != 1 {
			t.Fatalf("%s: before it is stored: %q", key, lines)
		}
	}
	e.full() // takes it up
	if q := e.status().Queue; q.PauseReason != "" || q.PausedUntil != nil || q.PausedSince != nil {
		t.Fatalf("with another credential: %+v", q)
	}
	e.budget(func(b *githubBudget) { b.RetryAt = e.t0.Add(9 * time.Minute) })
	e.read(4 * time.Minute)
	if q := e.status().Queue; q.PausedSince == nil || !q.PausedSince.Equal(e.now) {
		t.Fatalf("its own pause: %+v", q)
	}
	lines := pauseLines(t, logs)
	if len(lines) != 3 || lines[1] != `no longer paused" reason=github_retry paused_s=60` || !strings.HasPrefix(lines[2], `paused" reason=github_retry`) {
		t.Errorf("%q", lines)
	}
}

// Before the first full sync with a credential the summary says so, and also
// that the fast read is paused.
func TestQueuePauseBeforeFirstSync(t *testing.T) {
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	until := now.Add(9 * time.Minute)
	q := &api.QueueRead{IntervalS: 60, ReadAt: &now, NeverSynced: true, PauseReason: api.GitHubPauseRetry, PausedUntil: &until}
	it := queueReadStale(api.GitHubStatus{Queue: q}, now)
	if it == nil || !strings.HasPrefix(it.Summary, "No full GitHub sync has succeeded yet") ||
		!strings.HasSuffix(it.Summary, " is paused until 16:09 UTC (github_retry).") || it.Evidence.PauseReason != api.GitHubPauseRetry {
		t.Errorf("paused: %+v", it)
	}
	q.PauseReason, q.PausedUntil, q.Failed = "", nil, true
	if it = queueReadStale(api.GitHubStatus{Queue: q}, now); it == nil || strings.Contains(it.Summary, "paused") || !strings.HasSuffix(it.Summary, "until one does.") {
		t.Errorf("not paused: %+v", it)
	}
}

// The remaining count is left out once GitHub has reset it.
func TestQueuePauseOldCount(t *testing.T) {
	e := queueTest(t, "acme/web")
	logs := &syncBuffer{}
	e.s.Log = newLogger(logs, true)
	e.budget(func(b *githubBudget) { b.Reset, b.RetryAt = e.t0.Add(time.Minute), e.t0.Add(9*time.Minute) })
	e.read(2 * time.Minute)
	if lines := pauseLines(t, logs); len(lines) != 1 || strings.Contains(lines[0], "remaining") {
		t.Errorf("%q", lines)
	}
}
