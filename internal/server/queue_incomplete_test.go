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
		if e.burst().Kept > 0 {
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
	for e.burst().Reason == "" {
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
		if it := e.attn(mcp.KindQueueIncomplete)[0]; !strings.Contains(it.Summary, "half of a daily limit") {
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
}
