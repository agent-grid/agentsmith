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

// MCP's item for a paused fast read stays when a full sync has just read the
// queue: stops are still held (#673).
func TestPausedQueueReadIsSaidAfterAFullSync(t *testing.T) {
	e := ownQueueTest(t, "acme/web")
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
