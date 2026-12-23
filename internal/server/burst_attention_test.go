package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// look is one queue sample that wants no VM.
func (e *loopEnv) look() {
	e.srv.evaluateBurst(e.t.Context(), burst.Sample{At: e.now(), SyncedAt: e.now()})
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

		"paused: failures":             {api.BurstOn, paused(burst.PauseFailures, 0), "burst_paused:failures warning", "paused for 3 minutes: three VMs of one pool failed in a row. The server's log says why"},
		"paused: quota":                {api.BurstOn, paused(burst.PauseQuota, 0), "burst_paused:quota warning", "quota is used up"},
		"paused: credential":           {api.BurstOn, paused(burst.PauseCredential, 0), "burst_paused:credential critical", "Store a new one"},
		"paused: delete all":           {api.BurstOn, paused(burst.PauseDeleteAll, 0), "burst_paused:delete_all info", "an admin deleted them all"},
		"paused: delete all, one left": {api.BurstOff, paused(burst.PauseDeleteAll, 1), "burst_paused:delete_all info", "asked to delete them all, and 1 VM may still be there"},
		"paused, off":                  {api.BurstOff, paused(burst.PauseQuota, 0), "", ""},
		"paused, off, with a VM":       {api.BurstOff, paused(burst.PauseQuota, 1), "burst_paused:quota warning", ""},
		"paused, off, a VM is listed":  {api.BurstOff, func(e *loopEnv) { e.ok(e.st.BurstVMsListed(e.t.Context(), 1, e.now())); paused(burst.PauseQuota, 0)(e) }, "burst_paused:quota warning", ""},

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
		"this version, no client": {api.BurstOff, func(e *loopEnv) {
			e.srv.burst.closed, e.srv.burst.open = true, openBurst
			e.row(burst.Busy, nil)
			e.later(time.Minute)
		}, "burst_unreachable critical", "1 on-demand VM may cost money, and this version of AgentSmith can't delete any."},
		"no client yet":         {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); noSecret(e) }, "", ""},
		"a bad read, no client": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); oneBadRead(e); oneBadRead(e) }, "", ""}, // the pass and the reaper start together
		"bad reads, no client": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); oneBadRead(e); e.advance(time.Minute); oneBadRead(e) },
			"burst_unreachable critical", "could not be set up, and the server's log says why"},
		"a bad read, the old client serves": {api.BurstOff, func(e *loopEnv) { e.row(burst.Busy, nil); e.later(0); oneBadRead(e) }, "", ""},
		"no client explains the clean-up":   {api.BurstOn, func(e *loopEnv) { e.row(burst.Busy, nil); noSecret(e); e.trouble(burst.KindVMDelete); e.later(wait) }, "burst_unreachable critical", ""},

		"clean-up, off": {api.BurstOff, func(e *loopEnv) {
			e.trouble(burst.KindVMDelete, burst.KindVMDelete, burst.KindRunnerDelete+" acme", burst.KindRunnerList+" other", burst.KindRunnerDelete+" other", burst.KindPartDelete)
		}, "burst_cleanup:vm_delete critical, burst_cleanup:part_delete warning, burst_cleanup:runner_list:" + shortHash("other") + " warning, burst_cleanup:runner_delete:" + acme + " warning",
			"2 on-demand VMs should be gone for 41 minutes"},
		"the lists fail": {api.BurstOff, func(e *loopEnv) {
			e.trouble(burst.KindVMDelete, burst.KindVMList, burst.KindSweep, burst.KindPartDelete)
		}, "burst_cleanup:vm_list critical", "could not be read for 41 minutes"},
		"the sweep fails":                          {api.BurstOff, func(e *loopEnv) { e.trouble(burst.KindSweep, burst.KindPartDelete) }, "burst_cleanup:sweep warning", ""},
		"clean-up, then the credential is removed": {api.BurstOff, func(e *loopEnv) { e.trouble(burst.KindVMList, burst.KindPartDelete); noSecret(e); e.later(time.Minute) }, "", ""},
		"clean-up, then bad reads, no client": {api.BurstOff, func(e *loopEnv) {
			e.trouble(burst.KindPartDelete)
			oneBadRead(e)
			e.advance(time.Minute)
			oneBadRead(e)
		}, "burst_cleanup:part_delete warning", ""},

		"no evaluation":           {api.BurstOn, func(e *loopEnv) { e.store(func(b *api.BurstSettings) { b.Azure = nil }); e.later(wait) }, "burst_blind warning", "for 16 minutes nothing checked whether waiting jobs need one, so none starts: the Azure settings are missing."},
		"no evaluation, not long": {api.BurstOn, func(e *loopEnv) { noSecret(e); e.later(14 * time.Minute) }, "", ""},
		"no evaluation, dry run":  {api.BurstDryRun, func(e *loopEnv) { noSecret(e); e.later(wait) }, "", ""},
		"no evaluation, paused":   {api.BurstOn, func(e *loopEnv) { e.pauseFor(burst.PauseQuota); e.later(wait) }, "burst_paused:quota warning", ""},
		"the sync is stale": {api.BurstOn, func(e *loopEnv) { e.advance(wait) },
			"github_sync_stale warning", "No on-demand VM starts meanwhile."},
		"the sync is stale, no watched repository": {api.BurstOn, func(e *loopEnv) {
			e.ok(e.st.PutSetting(t.Context(), store.SettingWatchedRepos, []string{}))
			e.advance(wait)
		}, "burst_blind warning", "so none starts: GitHub was not read recently."},

		"set up and turned on after days": {api.BurstOff, func(e *loopEnv) {
			noSecret(e)
			e.later(72 * time.Hour)
			e.store(func(b *api.BurstSettings) { b.Mode = api.BurstOn })
			e.ok(e.st.SetBurstCredential(t.Context(), store.SecretBurstAzure, "fake", store.ActorCLI, e.now()))
			if _, ids := e.burstItems(); ids != "" {
				t.Errorf("before the loops see it: %s", ids)
			}
			e.later(time.Minute)
			e.later(14 * time.Minute)
		}, "", ""},
		"a missing credential comes back": {api.BurstOn, func(e *loopEnv) {
			noSecret(e)
			e.later(time.Hour)
			e.ok(e.st.SetBurstCredential(t.Context(), store.SecretBurstAzure, "fake", store.ActorCLI, e.now()))
			e.later(time.Minute)
		}, "", ""},
		"a long sync interval": {api.BurstOn, func(e *loopEnv) {
			e.ok(e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 3600))
			e.later(179 * time.Minute)
		}, "", ""},
		"a long sync interval, three missed": {api.BurstOn, func(e *loopEnv) {
			e.ok(e.st.PutSetting(t.Context(), store.SettingPollIntervalS, 3600))
			e.later(3 * time.Hour)
		},
			"burst_blind warning", "for 3 hours nothing checked"},

		"the clock was set back": {api.BurstOn, func(e *loopEnv) { e.look(); e.later(-24 * time.Hour); e.look(); e.later(wait) },
			"burst_clock warning", "clock was set back"},
		"the clock is right again": {api.BurstOn, func(e *loopEnv) { e.look(); e.later(-time.Hour); e.look(); e.later(2 * time.Hour); e.look() }, "", ""},
		"the clock, then a credential goes": {api.BurstOn, func(e *loopEnv) {
			e.look()
			e.later(-24 * time.Hour)
			e.look()
			noSecret(e)
			e.later(14 * time.Minute)
			if _, ids := e.burstItems(); ids != "burst_clock warning" {
				t.Errorf("before the 15 minutes: %s", ids)
			}
			e.later(time.Minute)
		}, "burst_blind warning", "for 15 minutes nothing checked whether waiting jobs need one, so none starts: the Azure client secret is missing"},
		"the clock, dry run": {api.BurstDryRun, func(e *loopEnv) { e.look(); e.later(-time.Hour); e.look() }, "", ""},
		"the clock, paused":  {api.BurstOn, func(e *loopEnv) { e.look(); e.later(-time.Hour); e.look(); e.pauseFor(burst.PauseQuota) }, "burst_paused:quota warning", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLoopEnv(t, tc.mode)
			e.srv.burst.seen.looked = e.now() // as the loops do at the start
			if !strings.HasSuffix(name, "no client") && name != "no client yet" {
				_, _ = e.srv.burstReady(t.Context())
			}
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
	if ev := items[0].Evidence; !slices.Equal(ev.BurstBlocked, []string{"github_token_missing"}) || ev.RunnersAffected != 2 || ev.ListAgeS == nil || *ev.ListAgeS != 60 || items[0].Since == nil {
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
	for _, name := range []string{"org", "burst_unread", "burst_pause", "burst_blocked", "burst_trouble", "list_age_s"} {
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
	if !e.srv.burst.seen.looked.Equal(e.now()) {
		t.Error("the start is not noted")
	}
	e.evaluate()
	began := e.now()
	if !e.srv.burst.seen.looked.Equal(began) {
		t.Errorf("looked at %v", e.srv.burst.seen.looked)
	}
	e.synced(func(st *api.GitHubStatus) { st.LastSuccessAt = nil })
	e.evaluate() // it runs and knows nothing of what waits
	if !e.srv.burst.seen.looked.Equal(began) {
		t.Error("an evaluation without a sync counts")
	}
}

// Evaluations with working clients: one that fails is no look at the jobs, also
// when the next begins at once, and one that takes long after one that worked is.
func TestBurstAttentionFailingEvaluations(t *testing.T) {
	e := newLoopEnv(t, api.BurstOn)
	want := func(what, want string) {
		t.Helper()
		if items, ids := e.burstItems(); ids != want {
			t.Errorf("%s: got %q, want %q: %+v", what, ids, want, items)
		}
	}
	e.look()
	e.later(10 * time.Minute)
	e.out.onCheck = func() { e.later(14 * time.Minute); want("a long one after one that worked", "") }
	e.out.fail = func(call string) error {
		if call == "check" {
			return errors.New("no answer")
		}
		return nil
	}
	e.evaluate() // 14 minutes, and it fails
	want("just failed", "")
	e.out.onCheck = func() { e.later(2 * time.Minute); want("the next failing one goes on", "burst_blind warning") }
	e.evaluate()
	want("failed again", "burst_blind warning")
	e.out.onCheck, e.out.fail = nil, nil
	e.evaluate()
	want("one worked", "")
}

// An evaluation that ends with an error did its work all the same when it
// started something, or knows why it did not.
func TestBurstAttentionErrorBesideWork(t *testing.T) {
	for name, tc := range map[string]struct {
		call string
		err  error
		want string // after 14 more minutes
	}{
		"started something":       {"create", &burst.CloudError{Code: burst.CloudUnavailable}, ""},
		"held for a known reason": {"check", fmt.Errorf("%w: public repositories", burst.ErrGroupOpen), ""},
		"held, and not known why": {"check", errors.New("no answer"), "burst_blind warning"},
	} {
		e := newLoopEnv(t, api.BurstOn)
		e.look()
		e.later(10 * time.Minute)
		e.out.fail = func(call string) error {
			if call == tc.call {
				return tc.err
			}
			return nil
		}
		logs := e.captureLogs()
		e.evaluate()
		e.later(10 * time.Minute)
		e.evaluate() // its beginning counts only if the one before did its work
		if !strings.Contains(logs.String(), "evaluation") {
			t.Errorf("%s: no error: %s", name, logs)
		}
		e.later(14 * time.Minute)
		if _, ids := e.burstItems(); ids != tc.want {
			t.Errorf("%s: %q, want %q", name, ids, tc.want)
		}
	}
}

// The time limit begins anew when what stopped the evaluations is over, also
// before the loops see that.
func TestBurstAttentionCountsFromTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		stop, end func(*loopEnv)
		during    string
	}{
		"a stale sync": {func(e *loopEnv) { e.advance(3 * time.Hour); _, _ = e.srv.burstReady(t.Context()) }, func(e *loopEnv) { e.synced(func(*api.GitHubStatus) {}) }, "github_sync_stale warning"},
		"a missing credential": {func(e *loopEnv) {
			e.ok(e.st.PutSecret(t.Context(), store.SecretBurstAzure, ""))
			e.later(3 * time.Hour)
		}, func(e *loopEnv) {
			e.ok(e.st.SetBurstCredential(t.Context(), store.SecretBurstAzure, "fake", store.ActorCLI, e.now()))
		}, "burst_blind warning"},
	} {
		e := newLoopEnv(t, api.BurstOn)
		_, _ = e.srv.burstReady(t.Context())
		e.look()
		want := func(when, want string) {
			t.Helper()
			if items, ids := e.burstItems(); ids != want {
				t.Errorf("%s, %s: %q, want %q: %+v", name, when, ids, want, items)
			}
		}
		tc.stop(e)
		want("during", tc.during)
		tc.end(e)
		want("just over", "")
		e.later(0)
		want("seen", "")
		e.later(14 * time.Minute)
		want("14 minutes", "")
		e.later(time.Minute)
		want("15 minutes", "burst_blind warning")
	}
}

// What a replaced credential was refused for is no item any more; what the
// other one was refused for stays.
func TestBurstAttentionReplacedCredential(t *testing.T) {
	e := newLoopEnv(t, api.BurstOff)
	e.out.err = &burst.CloudError{Code: burst.CloudCredential}
	e.out.fail = func(call string) error {
		if call == "runners" {
			return burst.ErrRunnerCredential
		}
		return nil
	}
	e.srv.reapBurst(t.Context())
	e.later(31 * time.Minute)
	e.srv.reapBurst(t.Context())
	list, runners := "burst_cleanup:vm_list critical", "burst_cleanup:runner_list:"+shortHash("acme")+" warning"
	want := func(when, want string) {
		t.Helper()
		if _, ids := e.burstItems(); ids != want {
			t.Errorf("%s: %q, want %q", when, ids, want)
		}
	}
	want("both refused", list+", "+runners)
	replace := func(key string) {
		e.ok(e.st.SetBurstCredential(t.Context(), key, "fake-new", store.ActorCLI, e.now()))
		e.later(time.Minute)
	}
	replace(store.SecretBurstAzure)
	want("Azure's replaced", runners)
	replace(store.SecretBurstGitHub)
	want("both replaced", "")
	e.srv.reapBurst(t.Context()) // the new ones are refused too
	want("refused again", list+", "+runners)
}

// Every VM that counts as a failure is in the log once, with its reason code:
// the item for the pause points there.
func TestBurstFailedVMIsLogged(t *testing.T) {
	for reason, state := range map[string]burst.VMState{burst.EndBootTimeout: burst.VMRunning, burst.EndProvisionFailed: burst.VMFailed} {
		e := newLoopEnv(t, api.BurstOn)
		r := e.row(burst.Booting, func(r *burst.Row) { r.FreeSince = time.Time{} })
		e.row(burst.Deleting, func(r *burst.Row) { r.EndReason = burst.EndIdle }) // no failure
		e.out.runners[r.Name] = burst.Runner{ID: 1, Name: r.Name}
		e.out.vms[r.Name] = burst.VM{Name: r.Name, State: state, Expires: r.ExpiresAt}
		logs := e.captureLogs()
		e.later(11 * time.Minute)
		for range 3 {
			e.srv.passBurst(t.Context())
			e.later(time.Minute)
			e.look()
		}
		got := logs.String()
		if strings.Count(got, "on-demand VM failed") != 1 || !strings.Contains(got, r.Name) || !strings.Contains(got, "reason="+reason) || !strings.Contains(got, "group=ci") {
			t.Errorf("%s: %s; log %s", reason, e.states(), got)
		}
	}
}

// A refused credential is one item, the pause; a VM that could not be deleted
// is one of its own.
func TestBurstAttentionRefusedCredential(t *testing.T) {
	for _, mode := range []string{api.BurstOn, api.BurstOff} {
		e := newLoopEnv(t, mode)
		e.out.err = &burst.CloudError{Code: burst.CloudCredential}
		e.srv.reapBurst(t.Context())
		e.later(31 * time.Minute)
		e.srv.reapBurst(t.Context())
		want := "burst_paused:credential critical"
		if mode == api.BurstOff {
			want = "burst_cleanup:vm_list critical" // no VM is known, so the pause is no item
		}
		if _, ids := e.burstItems(); ids != want {
			t.Errorf("%s: %s", mode, ids)
		}
		e.row(burst.Deleting, nil)
		e.later(31 * time.Minute)
		e.srv.reapBurst(t.Context())
		if _, ids := e.burstItems(); ids != "burst_paused:credential critical, burst_cleanup:vm_delete critical" && ids != "burst_cleanup:vm_delete critical, burst_paused:credential critical" {
			t.Errorf("%s, a stuck VM: %s", mode, ids)
		}
	}
}

// What can't be read is an item of its own, in every mode, and hides nothing
// that can be.
func TestBurstAttentionUnreadable(t *testing.T) {
	for part, hide := range map[string]string{
		"vms":       `ALTER TABLE burst_vms RENAME TO hidden`,
		"last_list": `UPDATE state SET value_json = 'broken' WHERE key = '` + store.StateBurstVMs + `'`,
		"pause":     `ALTER TABLE burst_pause RENAME TO hidden`,
	} {
		for _, mode := range []string{api.BurstOff, api.BurstDryRun, api.BurstOn} {
			e := newLoopEnv(t, mode)
			e.srv.burst.seen.looked = e.now()
			e.ok(e.st.BurstVMsListed(t.Context(), 0, e.now()))
			if part == "last_list" { // or the pause would explain that nothing starts
				e.pauseFor(burst.PauseQuota)
			}
			e.trouble(burst.KindVMDelete)
			_, err := e.st.DB.Exec(hide)
			e.ok(err)
			e.later(0)
			e.later(16 * time.Minute)
			logs := e.captureLogs()
			items, ids := e.burstItems()
			want := []string{"burst_unknown critical", "burst_cleanup:vm_delete critical"}
			if part == "pause" {
				want[0] = "burst_unknown warning" // whether VMs cost money is known
			}
			if part == "last_list" && mode == api.BurstOn {
				want = append(want, "burst_paused:quota warning")
			}
			got := strings.Split(ids, ", ")
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) || !strings.Contains(logs.String(), "attention") {
				t.Errorf("%s, %s: got %v, want %v; log %s", part, mode, got, want, logs)
			}
			for _, it := range items {
				if it.Kind != mcp.KindBurstUnknown {
					continue
				}
				if !slices.Equal(it.Evidence.BurstUnread, []string{part}) {
					t.Errorf("%s: %+v", part, it)
				}
				for says, when := range map[string]bool{"The records of on-demand VMs can't be read": part == "vms", "deletes none": part == "vms", "one without a record": part == "last_list",
					"are paused can't be read, so none starts": part == "pause", "cost": part != "pause", "Azure resource group": part != "pause"} {
					if strings.Contains(it.Summary, says) != when {
						t.Errorf("%s: %q is %v in %q", part, says, !when, it.Summary)
					}
				}
			}
		}
	}
	// A VM with a row and no client is said beside a list that can't be read.
	e := newLoopEnv(t, api.BurstOff)
	e.row(burst.Busy, nil)
	e.ok(e.st.PutState(t.Context(), store.StateBurstVMs, "broken"))
	e.ok(e.st.PutSecret(t.Context(), store.SecretBurstAzure, ""))
	e.later(0)
	if _, ids := e.burstItems(); !strings.Contains(ids, "burst_unknown critical") || !strings.Contains(ids, "burst_unreachable critical") {
		t.Errorf("no client: %s", ids)
	}
	// Nor is what the reaper left given up while the rows can't say that no VM is there.
	e.trouble(burst.KindPartDelete)
	e.ok(e.st.BurstVMsListed(t.Context(), 0, e.now()))
	e.hideVMs()
	if _, ids := e.burstItems(); ids != "burst_unknown critical, burst_cleanup:part_delete warning" {
		t.Errorf("no client, no rows: %s", ids)
	}
}
