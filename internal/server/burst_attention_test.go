package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// burstItems is what what_needs_attention says of on-demand VMs and the sync.
func (e *loopEnv) burstItems() (items []mcp.AttentionItem, ids string) {
	e.t.Helper()
	out, err := e.srv.attention(e.t.Context())
	e.ok(err)
	var got []string
	for _, it := range out.Items {
		if strings.HasPrefix(it.Kind, "burst_") || it.Kind == mcp.KindGitHubSyncStale {
			items, got = append(items, it), append(got, it.ID+" "+it.Severity)
		}
	}
	return items, strings.Join(got, ", ")
}

func (e *loopEnv) trouble(kinds ...string) {
	for i, k := range kinds {
		kind, org, _ := strings.Cut(k, " ")
		e.srv.burst.attention = append(e.srv.burst.attention, burst.Attention{Trouble: burst.Trouble{Kind: kind, Org: org, Name: "as-burst-secret-name"},
			Since: e.now().Add(-time.Duration(40+i) * time.Minute)})
	}
}

// later lets time pass with a sync that works, and the loops try their clients.
func (e *loopEnv) later(d time.Duration) {
	e.advance(d)
	e.synced(func(*api.GitHubStatus) {})
	_, _ = e.srv.burstReady(e.t.Context())
}

func TestBurstAttention(t *testing.T) {
	const wait = 16 * time.Minute
	acme := shortHash("acme")
	paused := func(reason string, vms int) func(*loopEnv) {
		return func(e *loopEnv) {
			for range vms {
				e.row(burst.Deleting, nil)
			}
			e.pauseFor(reason)
			e.later(3 * time.Minute)
		}
	}
	noSecret := func(e *loopEnv) { e.ok(e.st.PutSecret(e.t.Context(), store.SecretBurstAzure, "")) }
	// oneBadRead is a try of the loops while the credentials can't be read.
	oneBadRead := func(e *loopEnv) {
		_, err := e.st.DB.Exec(`ALTER TABLE secrets RENAME TO hidden`)
		e.ok(err)
		if ready, err := e.srv.burstReady(e.t.Context()); ready || err == nil {
			e.t.Fatal("the credentials can be read")
		}
		_, err = e.st.DB.Exec(`ALTER TABLE hidden RENAME TO secrets`)
		e.ok(err)
	}
	for name, tc := range map[string]struct {
		mode string
		set  func(*loopEnv)
		want string
		says string // in the first item's summary
	}{
		"nothing wrong": {api.BurstOn, func(e *loopEnv) { e.row(burst.Busy, nil); e.later(time.Minute) }, "", ""},
		"off, no VM":    {api.BurstOff, func(e *loopEnv) { noSecret(e); e.later(wait) }, "", ""},

		"paused: failures":            {api.BurstOn, paused(burst.PauseFailures, 0), "burst_paused:failures warning", "paused for 3 minutes: three VMs of one pool failed"},
		"paused: quota":               {api.BurstOn, paused(burst.PauseQuota, 0), "burst_paused:quota warning", "quota is used up"},
		"paused: credential":          {api.BurstOn, paused(burst.PauseCredential, 0), "burst_paused:credential critical", "Store a new one"},
		"paused: delete all":          {api.BurstOn, paused(burst.PauseDeleteAll, 0), "burst_paused:delete_all info", "an admin deleted them all"},
		"paused, off":                 {api.BurstOff, paused(burst.PauseQuota, 0), "", ""},
		"paused, off, with a VM":      {api.BurstOff, paused(burst.PauseQuota, 1), "burst_paused:quota warning", ""},
		"paused, off, a VM is listed": {api.BurstOff, func(e *loopEnv) { e.ok(e.st.BurstVMsListed(e.t.Context(), 1, e.now())); paused(burst.PauseQuota, 0)(e) }, "burst_paused:quota warning", ""},

		"no client, VMs": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); e.row(burst.Idle, nil); noSecret(e); e.later(time.Minute) },
			"burst_unreachable critical", "2 on-demand VMs may cost money, and AgentSmith can't delete any: the Azure client secret is missing."},
		"no client, listed only": {api.BurstDryRun, func(e *loopEnv) {
			e.ok(e.st.BurstVMsListed(e.t.Context(), 3, e.now()))
			noSecret(e)
			e.later(7 * time.Minute)
		}, "burst_unreachable critical", "3 on-demand VMs may cost money, by Azure's list of 7 minutes ago"},
		"no client, none listed": {api.BurstOff, func(e *loopEnv) {
			e.ok(e.st.BurstVMsListed(e.t.Context(), 0, e.now()))
			noSecret(e)
			e.later(time.Minute)
		}, "", ""},
		"this version": {api.BurstOff, func(e *loopEnv) {
			e.srv.burst.closed, e.srv.burst.open = true, openBurst
			e.row(burst.Busy, nil)
			e.later(time.Minute)
		}, "burst_unreachable critical", "1 on-demand VM may cost money, and this version of AgentSmith can't delete any."},
		"no client yet": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); noSecret(e) }, "", ""},
		"a bad read, no client": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); oneBadRead(e) },
			"burst_unreachable critical", "could not be set up, and the server's log says why"},
		"a bad read, the old client serves": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); e.later(0); oneBadRead(e) }, "", ""},
		"no client explains the clean-up":   {api.BurstOn, func(e *loopEnv) { e.row(burst.Busy, nil); noSecret(e); e.trouble(burst.KindVMDelete); e.later(wait) }, "burst_unreachable critical", ""},

		"clean-up, off": {api.BurstOff, func(e *loopEnv) {
			e.trouble(burst.KindVMDelete, burst.KindVMDelete, burst.KindRunnerDelete+" acme", burst.KindRunnerList+" other", burst.KindRunnerDelete+" other", burst.KindPartDelete)
		}, "burst_cleanup:vm_delete critical, burst_cleanup:part_delete warning, burst_cleanup:runner_list:" + shortHash("other") + " warning, burst_cleanup:runner_delete:" + acme + " warning",
			"2 on-demand VMs could not be deleted for 41 minutes"},
		"the lists fail": {api.BurstOff, func(e *loopEnv) {
			e.trouble(burst.KindVMDelete, burst.KindVMList, burst.KindSweep, burst.KindPartDelete)
		}, "burst_cleanup:vm_list critical, burst_cleanup:sweep warning", "could not be read for 41 minutes"},

		"no evaluation":           {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure = nil }); e.later(wait) }, "burst_blind warning", "for 16 minutes nothing checked whether waiting jobs need one, so none starts: the Azure settings are missing."},
		"no evaluation, not long": {api.BurstOn, func(e *loopEnv) { noSecret(e); e.later(14 * time.Minute) }, "", ""},
		"no evaluation, dry run":  {api.BurstDryRun, func(e *loopEnv) { noSecret(e); e.later(wait) }, "", ""},
		"no evaluation, paused":   {api.BurstOn, func(e *loopEnv) { e.pauseFor(burst.PauseQuota); e.later(wait) }, "burst_paused:quota warning", ""},
		"one is going on":         {api.BurstOn, func(e *loopEnv) { e.srv.burst.looking = true; e.later(wait) }, "", ""},
		"the sync is stale": {api.BurstOn, func(e *loopEnv) { e.advance(wait) },
			"github_sync_stale warning", "No on-demand VM starts meanwhile."},

		"the clock was set back": {api.BurstOn, func(e *loopEnv) { e.evaluate(); e.later(-time.Hour); e.evaluate(); e.later(wait) },
			"burst_clock warning", "clock was set back"},
		"the clock is right again": {api.BurstOn, func(e *loopEnv) {
			e.evaluate()
			e.later(-time.Hour)
			e.evaluate()
			e.later(2 * time.Hour)
			e.evaluate()
		}, "", ""},
		"the clock, then no client": {api.BurstOn, func(e *loopEnv) { e.srv.burst.clockBack = e.now(); noSecret(e); e.later(wait) }, "burst_blind warning", "client secret is missing"},
		"the clock, paused":         {api.BurstOn, func(e *loopEnv) { e.evaluate(); e.later(-time.Hour); e.evaluate(); e.pauseFor(burst.PauseQuota) }, "burst_paused:quota warning", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, tc.mode)
			e.srv.burst.looked = e.now() // as the loops do at the start
			tc.set(e)
			items, ids := e.burstItems()
			if ids != tc.want || len(items) > 0 && !strings.Contains(items[0].Summary, tc.says) {
				t.Errorf("got %s; want %s, saying %q: %+v", ids, tc.want, tc.says, items)
			}
			for _, it := range items {
				// Names and organizations are for the fields that say they are untrusted.
				if strings.Contains(it.Summary, "secret-name") || strings.Contains(it.Summary, "acme") || strings.HasPrefix(it.Kind, "burst_") && it.Next.Tool != "burst_status" {
					t.Errorf("%+v", it)
				}
			}
			for _, dev := range []*bool{&e.srv.Cfg.Demo, &e.srv.Cfg.Dev} {
				*dev = true
				if _, ids := e.burstItems(); strings.Contains(ids, "burst_") {
					t.Errorf("demo or dev: %s", ids)
				}
				*dev = false
			}
		})
	}
}

// The fields beside the sentence, and that the schema knows each.
func TestBurstAttentionFields(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	e.pauseFor(burst.PauseFailures)
	e.ok(e.st.BurstVMsListed(t.Context(), 2, e.now()))
	e.trouble(burst.KindRunnerList + " acme")
	e.ok(e.st.PutSecret(t.Context(), store.SecretBurstGitHub, ""))
	e.later(time.Minute)
	items, _ := e.burstItems()
	if len(items) != 2 {
		t.Fatalf("%+v", items)
	}
	if ev := items[0].Evidence; !slices.Equal(ev.BurstBlocked, []string{"github_token_missing"}) || ev.RunnersAffected != 2 || ev.ListAgeS == nil || *ev.ListAgeS != 60 {
		t.Errorf("unreachable: %+v", ev)
	}
	if it := items[1]; it.Evidence.BurstPause != "failures" || it.Subject.Org != "acme" || !slices.Equal(it.Subject.Labels, []string{"big"}) || it.Since == nil {
		t.Errorf("paused: %+v", it)
	}
	e.ok(e.st.SetBurstCredential(t.Context(), store.SecretBurstGitHub, "fake", store.ActorCLI, e.now()))
	e.later(time.Minute)
	more, _ := e.burstItems()
	if i := slices.IndexFunc(more, func(it mcp.AttentionItem) bool { return it.Kind == mcp.KindBurstCleanup }); i < 0 || more[i].Subject.Org != "acme" || more[i].Evidence.BurstTrouble != "runner_list" {
		t.Errorf("clean-up: %+v", more)
	}
	schema, err := json.Marshal(mcp.AttentionSchema)
	e.ok(err)
	for _, name := range []string{"org", "burst_pause", "burst_blocked", "burst_trouble", "list_age_s"} {
		if !strings.Contains(string(schema), `"`+name+`":{`) {
			t.Errorf("the schema lacks %s", name)
		}
	}
}

// The loops themselves: what they remember raises the items.
func TestBurstAttentionFromTheLoops(t *testing.T) {
	e := newLoopEnv(t, api.BurstOff)
	e.out.err = &burst.CloudError{Code: burst.CloudUnavailable}
	e.srv.reapBurst(t.Context())
	e.later(31 * time.Minute)
	e.srv.reapBurst(t.Context())
	if _, ids := e.burstItems(); ids != "burst_cleanup:vm_list critical" {
		t.Errorf("the list fails while off: %s", ids)
	}
	e.out.err = nil
	e.srv.reapBurst(t.Context())
	e.store(func(b *api.BurstSettings) { b.Mode = api.BurstOn })

	// Before the first evaluation the time counts from the start.
	ctx, stop := context.WithCancel(t.Context())
	stop()
	e.srv.startBurst(ctx)
	e.srv.Wait()
	if !e.srv.burst.looked.Equal(e.now()) {
		t.Error("the start is not noted")
	}
	e.evaluate()
	began := e.now()
	if !e.srv.burst.looked.Equal(began) || e.srv.burst.looking {
		t.Errorf("looked at %v, going on: %v", e.srv.burst.looked, e.srv.burst.looking)
	}
	e.synced(func(st *api.GitHubStatus) { st.LastSuccessAt = nil })
	e.evaluate() // it runs and knows nothing of what waits
	if !e.srv.burst.looked.Equal(began) {
		t.Error("an evaluation without a sync counts")
	}
}

// Rows that can't be read cost the other kinds nothing.
func TestBurstAttentionUnreadable(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	e.pauseFor(burst.PauseQuota)
	e.hideVMs()
	logs := e.captureLogs()
	out, err := e.srv.attention(t.Context())
	if e.ok(err); !strings.Contains(logs.String(), "attention") {
		t.Errorf("not logged: %s", logs)
	}
	for _, c := range out.Checked {
		if strings.HasPrefix(c.Kind, "burst_") && c.DataAt != nil {
			t.Errorf("%s claims data", c.Kind)
		}
	}
}
