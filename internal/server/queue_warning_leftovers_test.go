package server

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// attn is the items of kind in what_needs_attention.
func (e *queueEnv) attn(kind string) (found []mcp.AttentionItem) {
	e.Helper()
	out, err := e.s.attention(e.Context())
	if err != nil {
		e.Fatal(err)
	}
	for _, it := range out.Items {
		if it.Kind == kind {
			found = append(found, it)
		}
	}
	return found
}

// queueFixture is the scaler's fixture on a queueHub, with a fast read and a
// full sync that the test makes itself.
func queueFixture(t *testing.T, l *liveFixture) (hub *queueHub, fast func(fails bool), full func()) {
	hub = &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}
	l.hub(func() { l.runs = hub })
	fast = func(fails bool) {
		t.Helper()
		hub.edit(func() {
			hub.fail = func(path string) bool { return fails && strings.HasSuffix(path, "/actions/runs") }
		})
		if _, err := l.e.srv.queueCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		hub.edit(func() { hub.fail = nil })
	}
	full = func() {
		t.Helper()
		if _, err := l.e.srv.pollCycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		l.groups(l.e.now())
	}
	return hub, fast, full
}

// The fast read is paused for over 15 minutes, with a full sync every 6
// (#673): the scaler gives one reason throughout and warns after 10 minutes.
// A full sync does not start the 10 minutes again, and the warning stays
// while the last sync is too old to act on.
func TestScalerWarnsSteadilyWhileTheQueueReadIsPaused(t *testing.T) {
	l := idling(t)
	l.live(false, false)
	hub, fast, full := queueFixture(t, l)
	full()
	fast(false)
	hub.edit(func() { hub.remaining = syncNowFloor - 100 })
	for range 2 { // the first learns the count from its answer; the second pauses
		l.pass(false)
		fast(false)
	}
	if q, err := l.e.st.QueueRead(t.Context()); err != nil || q.PauseReason == "" {
		t.Fatalf("the fast read is not paused: %+v, %v", q, err)
	}
	l.exec(`DELETE FROM scaler_actions`)
	l.live(true, true)
	began := l.e.now()
	seen := map[bool]int{}
	for i := range 18 {
		if i%6 == 5 {
			full()
			l.e.advance(time.Second)
		}
		l.pass(false)
		seen[l.read().Stale]++
		if got := l.refusal(0, "stop"); got != "queue_not_read the queue read is paused" {
			t.Errorf("minute %d: refusal %q", i+1, got)
		}
		want := []string{}
		if i >= 10 {
			want = append(want, "queue_not_read")
		}
		l.wantAlerts(want...)
		if len(want) > 0 && len(l.read().Alerts) == 1 {
			if a := l.read().Alerts[0]; !strings.Contains(a.Text, "the queue read is paused. It holds back 1 machine.") || strings.Contains(a.Text, "could not be read for") || a.Since == nil || a.Since.Sub(began) > 2*time.Minute {
				t.Errorf("minute %d: alert %+v", i+1, a)
			}
		}
		fast(false)
		l.wantAlerts(want...)
	}
	if seen[true] < 6 || seen[false] < 2 {
		t.Errorf("decisions on a stale and on a new queue: %v", seen)
	}
	l.wantSent()
}

// MCP's item for a paused fast read stays when a full sync has just read the
// queue: stops are still held (#673).
func TestPausedQueueReadIsSaidAfterAFullSync(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.read(10 * time.Second)
	e.hub.edit(func() { e.hub.remaining = syncNowFloor - 100 })
	e.read(130 * time.Second)
	e.read(250 * time.Second)
	if it := e.attn(mcp.KindQueueReadStale); len(it) != 1 || !strings.Contains(it[0].Summary, "paused") {
		t.Fatalf("paused, the last read too old: %+v", it)
	}
	e.now = e.t0.Add(400 * time.Second)
	e.full()
	if q := e.status().Queue; q.Stale || q.PauseReason == "" {
		t.Fatalf("after the full sync: %+v", q)
	}
	it := e.attn(mcp.KindQueueReadStale)
	if len(it) != 1 || it[0].Severity != mcp.SeverityWarning || !strings.Contains(it[0].Summary, "paused") || !strings.Contains(it[0].Summary, "no machine is stopped") || strings.Contains(it[0].Summary, "more than the") {
		t.Fatalf("paused, right after a full sync: %+v; want one warning that says the read is paused and stops are held, and not that the read is too old", it)
	}
}

// A failure of the fast read is not said once no fast read is tried with the
// credential it failed with (#673): the text would name the wrong cause.
// Stops stay held.
func TestAnOldFailureIsNotNamedForANewCredential(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.read(10 * time.Second)
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/actions/runs") } })
	e.read(130 * time.Second)
	e.hub.edit(func() { e.hub.fail = nil })
	if q := e.status().Queue; !q.Failed || !strings.HasPrefix(q.LastError, "acme/web: ") {
		t.Fatalf("the read failed: %+v", q)
	}
	if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "asa_OTHERTESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	_, _, before := e.hub.counts()
	e.read(250 * time.Second)
	if _, _, after := e.hub.counts(); after != before {
		t.Fatalf("%d requests with a credential no full sync has taken up", after-before)
	}
	if q := e.status().Queue; q.Failed || q.LastError != "" || q.FailedSince != nil || e.holds() == "" {
		t.Fatalf("another credential, no read tried: %+v, stops held: %q; want no failure named, and a hold", q, e.holds())
	}
}

// While the fast read fails because GitHub does not give the jobs of open
// runs, those runs are named (#673).
func TestUnreadRunsAreNamedWhileTheReadFails(t *testing.T) {
	e := queueTest(t, "acme/web")
	for id := int64(1); id <= 3; id++ {
		e.hub.add("acme/web", id, e.t0.Add(5*time.Second), "queued", selfHosted, "queued")
	}
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/jobs") } })
	for at := 2 * time.Minute; at <= 20*time.Minute; at += 2 * time.Minute {
		e.read(at)
	}
	if q := e.status().Queue; !q.Failed || q.RunsUnread != 3 {
		t.Fatalf("three runs answer 500: %+v", q)
	}
	named := map[string]bool{}
	for _, it := range e.attn(mcp.KindRunUnread) {
		named[it.ID] = true
	}
	for _, id := range []string{"1", "2", "3"} {
		if !named[mcp.KindRunUnread+":"+id] {
			t.Errorf("run %s is not named: %v", id, named)
		}
	}
}

// Reads fail while a job waits over the limit (#673): the start that is held
// back is said at once, not after 10 minutes, and the alert names the
// repository GitHub could not be read for.
func TestAHeldStartIsSaidAtOnceWhileReadsFail(t *testing.T) {
	l := waiting(t)
	_, fast, full := queueFixture(t, l)
	full()
	fast(false)
	l.e.advance(100 * time.Second) // the last read gets over 90 s old
	fast(true)
	l.pass(false)
	st := l.read()
	if !st.Stale {
		t.Fatalf("the queue is not stale: %+v", st)
	}
	l.wantAlerts("jobs_stale")
	if len(st.Alerts) == 1 {
		if a := st.Alerts[0]; !strings.Contains(a.Text, "It holds back 2 machines.") || !strings.Contains(a.Text, "GitHub could not be read for acme/web.") {
			t.Errorf("alert %+v; want the held machines and the repository", a)
		}
	}
	l.wantSent()
}
