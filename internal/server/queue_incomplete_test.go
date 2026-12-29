package server

import (
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// cutLists makes every read find a list that is cut at the page limit. A list
// that GitHub answers as unchanged is not read again, so a run is added.
func (e *queueEnv) cutLists(run int64) {
	e.hub.add("acme/web", run, e.now, "queued", []string{"self-hosted", "other"}, "queued") // no pool serves it
	e.hub.edit(func() { e.hub.morePages = true })
}

// VMs kept for incomplete reads use at most half of the day's limit (#801): a
// job that is seen after hours of them still gets its VM, and all VMs together
// stay within the limit.
func TestKeptVMsLeaveHalfOfTheLimitForJobsThatAreSeen(t *testing.T) {
	e := newQueueEnv(t, "acme/web")
	e.appPace()
	b := burstDryRun()
	b.MaxVMHoursPerDay = 2
	b.Pools = []api.BurstPool{{Repos: []string{"acme/web"}, Group: "ci", Labels: []string{"self-hosted", "linux", "big"}}}
	if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
		t.Fatal(err)
	}
	var runs []*hubRun
	for i := range 3 {
		runs = append(runs, e.hub.add("acme/web", int64(i+1), e.t0.Add(-20*time.Minute), "queued", b.Pools[0].Labels, "queued"))
	}
	e.full()
	e.read(time.Minute)
	e.wants(3, 0, "")
	for _, r := range runs {
		e.hub.start(r, 0, e.now.Add(time.Second))
	}
	e.cutLists(100)
	const hours = 2 * time.Hour
	kept := 0
	for at := 2 * time.Minute; at <= hours; at += time.Minute {
		if int(at.Minutes())%3 == 0 { // the full sync at its own pace
			e.now = e.t0.Add(at - 30*time.Second)
			e.full()
		}
		e.read(at)
		if e.holds() == "" {
			t.Fatalf("at %s the read is complete", at)
		}
		b := e.keptVMDecision()
		if at%(20*time.Minute) == 0 && e.burst().Kept != b.Kept {
			t.Fatalf("at %s the Overview and planner disagree on kept VMs", at)
		}
		if b.Kept > 0 {
			kept++
		}
	}
	// 3 VMs use half of 2 hours in 20 minutes, the first with jobs that were
	// seen; the hours are rounded to tenths.
	if kept < 16 || kept > 20 {
		t.Errorf("kept after %d reads, want 16 to 20", kept)
	}
	if d := e.burst().Day; d.VMHours < 0.9 || d.VMHours > 1.1 {
		t.Errorf("kept VMs used %.1f of 2 VM-hours, want half", d.VMHours)
	}
	// A job is seen, still by reads that are not complete.
	e.hub.add("acme/web", 200, e.now.Add(-20*time.Minute), "queued", b.Pools[0].Labels, "queued")
	at := hours + time.Minute
	e.read(at)
	e.wants(1, 0, "")
	for e.keptVMDecision().Reason == "" {
		if at += time.Minute; at > hours+2*time.Hour {
			t.Fatal("the limit never held")
		}
		if int(at.Minutes())%3 == 0 {
			e.now = e.t0.Add(at - 30*time.Second)
			e.full()
		}
		e.read(at)
	}
	if b := e.burst(); b.Reason != api.BurstReasonHoursCap || b.Wanted != 0 || b.Day.VMHours > 2.1 {
		t.Errorf("at the limit: %+v", b)
	}
}

// keptVMDecision reads the same planner as the Overview without building its
// charts and unrelated summaries. The test also checks the full Overview.
func (e *queueEnv) keptVMDecision() *api.BurstState {
	e.Helper()
	ctx := e.Context()
	settings, err := e.s.Store.Settings(ctx)
	if err != nil {
		e.Fatal(err)
	}
	status, err := e.s.githubStatus(ctx)
	if err != nil {
		e.Fatal(err)
	}
	wait, err := e.s.waitingPicture(ctx, e.now)
	if err != nil {
		e.Fatal(err)
	}
	b, err := e.s.burstNow(ctx, wait.serving, wait.listing, wait.queued, settings, status, e.now)
	if err != nil || b == nil {
		e.Fatalf("no decision: %v", err)
	}
	return b
}

// Reads that succeed and leave something out each time are said after 15
// minutes, once, and not where another item says why.
func TestIncompleteReadsAreSaid(t *testing.T) {
	said := func(e *queueEnv, want bool, what string) {
		t.Helper()
		its := e.attn(mcp.KindQueueIncomplete)
		if (len(its) == 1) != want {
			t.Fatalf("%s: %+v, said: want %v; queue %+v", what, its, want, e.status().Queue)
		}
	}
	reads := func(e *queueEnv, from, to int) {
		t.Helper()
		for m := from; m <= to; m++ {
			if m%3 == 0 {
				e.now = e.t0.Add(time.Duration(m)*time.Minute - 30*time.Second)
				e.full()
			}
			e.read(time.Duration(m) * time.Minute)
		}
	}
	t.Run("a list that is cut each time", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		reads(e, 1, 1)
		e.cutLists(1)
		reads(e, 2, 16)
		said(e, false, "14 minutes")
		reads(e, 17, 17)
		said(e, true, "15 minutes")
		it := e.attn(mcp.KindQueueIncomplete)[0]
		if !strings.Contains(it.Summary, "list of open runs is not read in full") || strings.Contains(it.Summary, "On-demand") || it.Since == nil || !time.Time(*it.Since).Equal(e.t0.Add(2*time.Minute)) {
			t.Errorf("said %+v", it)
		}
		// On-demand VMs are not off.
		if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, burstDryRun()); err != nil {
			t.Fatal(err)
		}
		if it := e.attn(mcp.KindQueueIncomplete)[0]; !strings.Contains(it.Summary, "would be kept for them only until half of a daily limit") {
			t.Errorf("said %q", it.Summary)
		}
		b := burstDryRun()
		b.Pools = nil // nothing is kept
		if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
			t.Fatal(err)
		}
		if it := e.attn(mcp.KindQueueIncomplete)[0]; strings.Contains(it.Summary, "On-demand") {
			t.Errorf("said %q", it.Summary)
		}
		// The read is too old: the item for that says it.
		e.now = e.now.Add(store.QueueStaleAfter + time.Second)
		said(e, false, "a stale read")
		// A read that fails does not end the row.
		e.hub.edit(func() { e.hub.fail = func(string) bool { return true } })
		e.read(19 * time.Minute)
		said(e, false, "a failed read")
		e.hub.edit(func() { e.hub.fail = nil })
		e.read(20 * time.Minute)
		said(e, true, "incomplete again")
		// One complete read does.
		e.hub.add("acme/web", 2, e.now, "queued", selfHosted, "queued")
		e.hub.edit(func() { e.hub.morePages = false })
		e.read(21 * time.Minute)
		if q := e.status().Queue; e.holds() != "" || q.IncompleteSince != nil {
			t.Fatalf("a complete read: %+v, held: %s", q, e.holds())
		}
		said(e, false, "a complete read")
		e.cutLists(3)
		e.read(22 * time.Minute)
		said(e, false, "the time starts again")
	})
	t.Run("one run that can't be read", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		e.hub.add("acme/web", 1, e.t0.Add(time.Second), "queued", selfHosted, "queued")
		for i := range 5 {
			e.hub.add("acme/web", int64(i+2), e.t0.Add(time.Second), "queued", selfHosted, "queued")
		}
		e.hub.edit(func() { e.hub.fail = func(p string) bool { return strings.HasSuffix(p, "/runs/1/jobs") } })
		reads(e, 1, 18)
		if e.status().Queue.IncompleteSince == nil || len(e.attn(mcp.KindRunUnread)) != 1 {
			t.Fatalf("the run is not named: %+v", e.status().Queue)
		}
		said(e, false, "the run is named")
	})
	// On a login the read runs every 120 s, so queue_read_stale is listed as
	// info at the end of every cycle. An item that went away with it would come
	// back as a new one each time.
	t.Run("a login", func(t *testing.T) {
		for kind, setUp := range map[string]func(*queueEnv){
			mcp.KindQueueIncomplete: func(e *queueEnv) { e.cutLists(1) },
			mcp.KindRunUnread: func(e *queueEnv) {
				for i := range 6 {
					e.hub.add("acme/web", int64(i+1), e.t0.Add(time.Second), "queued", selfHosted, "queued")
				}
				e.hub.edit(func() { e.hub.fail = func(p string) bool { return strings.HasSuffix(p, "/runs/1/jobs") } })
			},
		} {
			e := queueTest(t, "acme/web")
			setUp(e)
			stale := 0
			for m := 2; m <= 40; m += 2 {
				if m%6 == 0 {
					e.now = e.t0.Add(time.Duration(m)*time.Minute - time.Second)
					e.full()
				}
				e.read(time.Duration(m) * time.Minute)
				if got := e.status().Queue.IntervalS; got != 120 {
					t.Fatalf("interval %d", got)
				}
				for _, after := range []time.Duration{5 * time.Second, 50 * time.Second, 85 * time.Second, 119 * time.Second} {
					e.now = e.t0.Add(time.Duration(m)*time.Minute + after)
					attention, err := e.s.attention(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					var incomplete, unread []mcp.AttentionItem
					for _, it := range attention.Items {
						switch it.Kind {
						case mcp.KindQueueReadStale:
							stale++
						case mcp.KindQueueIncomplete:
							incomplete = append(incomplete, it)
						case mcp.KindRunUnread:
							unread = append(unread, it)
						}
					}
					for _, k := range []string{mcp.KindQueueIncomplete, mcp.KindRunUnread} {
						want := 0
						if k == kind && m >= 18 {
							want = 1
						}
						if m == 14 || m == 16 { // 15 minutes are over within one of these cycles
							continue
						}
						its := incomplete
						if k == mcp.KindRunUnread {
							its = unread
						}
						if len(its) != want {
							t.Fatalf("%d min and %s: %s %+v, want %d", m, after, k, its, want)
						}
						if want == 1 && k == mcp.KindQueueIncomplete && !strings.Contains(its[0].Summary, "list of open runs is not read in full") {
							t.Fatalf("%d min and %s: %q", m, after, its[0].Summary)
						}
					}
				}
			}
			if stale < 15 { // else this proves nothing
				t.Errorf("%s: queue_read_stale listed at the end of %d of 20 cycles", kind, stale)
			}
		}
	})
	// open is an environment with a row of 20 minutes.
	open := func(t *testing.T) *queueEnv {
		e := queueTest(t, "acme/web")
		e.appPace()
		e.cutLists(1)
		reads(e, 1, 21)
		said(e, true, "20 minutes")
		return e
	}
	t.Run("a full sync gets what was missing", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		e.hub.add("acme/web", 1, e.t0.Add(time.Second), "queued", selfHosted, "queued")
		e.hub.edit(func() { e.hub.fail = func(p string) bool { return strings.HasSuffix(p, "/runs/1/jobs") } })
		for m := 1; m <= 3; m++ {
			e.read(time.Duration(m) * time.Minute)
		}
		if e.status().Queue.IncompleteSince == nil {
			t.Fatal("no row")
		}
		e.hub.edit(func() { e.hub.fail = nil })
		e.now = e.now.Add(20 * time.Second)
		e.full()
		if q := e.status().Queue; e.holds() != "" || q.IncompleteSince != nil {
			t.Errorf("held %q, queue %+v", e.holds(), q)
		}
	})
	t.Run("a full sync that begins no row", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		e.read(time.Minute)
		e.now = e.now.Add(2 * time.Minute) // the lists are too old by now
		e.full()
		if q := e.status().Queue; e.holds() == "" || q.IncompleteSince != nil {
			t.Errorf("held %q, queue %+v", e.holds(), q)
		}
	})
	// The full sync fails, so there is none with this credential yet:
	// queue_read_stale says that.
	t.Run("before the first full sync", func(t *testing.T) {
		e := newQueueEnv(t, "acme/web")
		e.hub.edit(func() { e.hub.fail = func(p string) bool { return p == "/repos/acme/web" } })
		_, _ = e.s.pollCycle(t.Context())
		e.appPace()
		e.read(time.Minute)
		if q := e.status().Queue; !q.NeverSynced || q.ReadAt == nil || e.holds() == "" || q.IncompleteSince != nil {
			t.Fatalf("held %q, queue %+v", e.holds(), q)
		}
	})
	t.Run("no repository is watched any more", func(t *testing.T) {
		e := open(t)
		if err := e.s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, []string{}); err != nil {
			t.Fatal(err)
		}
		if e.status().Queue.IncompleteSince == nil {
			t.Fatal("no row")
		}
		said(e, false, "nothing is read")
	})
	t.Run("another credential", func(t *testing.T) {
		e := open(t)
		if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTTOKEN2"); err != nil {
			t.Fatal(err)
		}
		e.now = e.now.Add(10 * time.Second)
		e.full()
		if q := e.status().Queue; q.NeverSynced || e.holds() == "" || q.IncompleteSince != nil {
			t.Fatalf("held %q, queue %+v", e.holds(), q)
		}
		said(e, false, "the other credential's row")
	})
	t.Run("the server was off", func(t *testing.T) {
		e := open(t)
		e.now = e.now.Add(3 * time.Hour)
		e.full()
		if q := e.status().Queue; e.holds() == "" || q.IncompleteSince != nil {
			t.Fatalf("held %q, queue %+v", e.holds(), q)
		}
		said(e, false, "after 3 hours without a read")
	})
	t.Run("the clock was set back", func(t *testing.T) {
		e := open(t)
		e.t0 = e.t0.Add(-time.Hour)
		reads(e, 21, 22)
		if q := e.status().Queue; q.IncompleteSince == nil || q.IncompleteSince.After(e.now) {
			t.Fatalf("queue %+v", q)
		}
		said(e, false, "the time starts again")
	})
	t.Run("the sync has a problem of its own", func(t *testing.T) {
		e := open(t)
		var st api.GitHubStatus
		if _, err := e.s.Store.GetState(t.Context(), "github_status", &st); err != nil {
			t.Fatal(err)
		}
		st.LastError = "GitHub HTTP 403"
		if err := e.s.Store.PutState(t.Context(), "github_status", st); err != nil {
			t.Fatal(err)
		}
		if len(e.attn(mcp.KindGitHubSyncStale)) != 1 {
			t.Fatal("not listed")
		}
		said(e, false, "github_sync_stale says it")
	})
	t.Run("an interval over 15 minutes", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.appPace()
		if err := e.s.Store.PutSetting(t.Context(), store.SettingQueueIntervalS, 1800); err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			e.cutLists(int64(i + 1))
			e.read(time.Duration(i+1) * 30 * time.Minute)
		}
		if q := e.status().Queue; q.IntervalS != 1800 || q.IncompleteSince == nil || !q.IncompleteSince.Equal(e.t0.Add(30*time.Minute)) {
			t.Errorf("queue %+v", q)
		}
	})
	t.Run("a row and no read", func(t *testing.T) {
		since := jobTestNow.Add(-time.Hour)
		if it := queueIncomplete(&api.QueueRead{IncompleteSince: &since}, burstDryRun(), jobTestNow); it != nil {
			t.Errorf("said %+v", it)
		}
	})
}
