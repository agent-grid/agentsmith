package server

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
)

// pauseLines is the log's lines on the fast read's pause, without their times.
func pauseLines(t *testing.T, logs *syncBuffer) (out []string) {
	t.Helper()
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "asa_") || strings.Contains(line, "http://") {
			t.Errorf("a token or a URL in the log: %s", line)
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
			e.hub.edit(func() { e.hub.remaining = syncNowFloor - 100 }) // the read learns it from its first answer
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
			var key string
			if _, err := e.s.Store.GetState(t.Context(), "github_poll_budget_key", &key); err != nil {
				t.Fatal(err)
			}
			if err := e.s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error { tc.begin(e, b); return nil }); err != nil {
				t.Fatal(err)
			}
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
