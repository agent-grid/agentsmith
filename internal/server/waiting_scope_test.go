package server

import (
	"net/http"
	"slices"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

// #503: under a runner filter, waiting and capability are about the runners
// it selects: every waiting job, matched against those only.
func TestOverviewWaitingScopedToRunners(t *testing.T) {
	f := newWaitingFixture(t)
	linux := `["self-hosted","linux"]`
	f.addJob(t, 301, "acme/web", linux, 40, f.build1.MachineID)
	overview := func(q string) api.Overview {
		t.Helper()
		return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil))
	}
	now := f.e.now()

	// The Linux runners: idle, and none can take the mac-ci jobs, which
	// mac-1's two runners outside the selection can.
	ov := overview("&runner_labels=linux")
	w := ov.Waiting
	if !w.Scoped || w.Jobs != 3 || len(w.Groups) != 1 {
		t.Fatalf("linux: %+v", w)
	}
	if g := w.Groups[0]; g.Cause != api.WaitingNoMatch || g.Eligible != 0 || g.EligibleOutside != 2 || len(g.Matching) != 0 {
		t.Fatalf("linux group: %+v", g)
	}
	if w.IdleRunners != ov.Runners.Online-ov.Runners.Busy || w.IdleRunners != 3 || w.IdleCanTake != 0 || w.IdleCantTake != 3 ||
		w.IdleCantTakeReserved != 0 || w.IdleCantTakeLabels != 2 || w.IdleCantTakeScope != 1 || len(w.ReservedLabels) != 0 {
		t.Fatalf("linux idle: %+v, runners %+v", w, ov.Runners)
	}
	checkCapability(t, ov, now,
		"[self-hosted macos mac-ci] 0/0/0 waiting 3 (0/0/3 for them) oldest 12 can take 0 since null jobs 0",
		"[self-hosted linux] 2/0/0 waiting 0 (0/0/0 for them) oldest null can take 0 since null jobs 1")
	if ov.CapabilityUnmatched != 0 {
		t.Errorf("linux unmatched: %d", ov.CapabilityUnmatched)
	}

	// The runners that can: both busy, as fleet-wide. The Linux label set no
	// job waits for is counted, not listed.
	ov = overview("&runner_labels=mac-ci")
	w = ov.Waiting
	if g := w.Groups[0]; !w.Scoped || g.Cause != api.WaitingBusy || g.Eligible != 2 || g.EligibleBusy != 2 || g.EligibleOutside != 0 || len(g.Idle) != 0 || w.IdleRunners != 0 {
		t.Fatalf("mac-ci: %+v", w)
	}
	checkCapability(t, ov, now, "[self-hosted macos mac-ci] 2/2/0 waiting 3 (2/0/0 for them) oldest 12 can take 0 since null jobs 0")
	if ov.CapabilityUnmatched != 1 {
		t.Errorf("mac-ci unmatched: %d", ov.CapabilityUnmatched)
	}

	// An idle selected runner that can take a waiting job.
	f.addJob(t, 302, "acme/web", linux, 7, "")
	if w = overview("&runner_labels=linux").Waiting; w.Jobs != 4 || w.IdleCanTake != 2 || w.Groups[1].Cause != api.WaitingIdleMatch {
		t.Fatalf("linux job: %+v", w)
	}

	// Reserved counts and names follow the selection.
	if ov = overview("&runner_labels=acme-release"); ov.Runners.Reserved != 1 || !slices.Equal(ov.Waiting.ReservedLabels, []string{"acme-release"}) || ov.Waiting.IdleCantTakeReserved != 1 {
		t.Fatalf("release: %+v %+v", ov.Runners, ov.Waiting)
	}

	// No runner in scope: the jobs still wait.
	if ov = overview("&runner_labels=gpu"); !ov.Waiting.Scoped || ov.Waiting.Jobs != 4 || ov.Waiting.IdleRunners != 0 || ov.Waiting.Groups[0].EligibleOutside != 2 {
		t.Fatalf("empty scope: %+v", ov.Waiting)
	}

	// With a project filter the waiting runners leave fleet_wide too.
	ov = overview("&repos=acme/web&runner_labels=linux")
	if slices.Contains(ov.FleetWide, "waiting.idle_runners") || slices.Contains(ov.FleetWide, "waiting.reserved_labels") || ov.Waiting.IdleRunners != 2 {
		t.Fatalf("project + labels: %v %+v", ov.FleetWide, ov.Waiting)
	}

	// Unscoped, and a filter whose membership is unknown: the whole fleet.
	for _, q := range []string{"", "&runner_groups=acme:1"} {
		if w = overview(q).Waiting; w.Scoped || w.IdleRunners != 4 || w.Groups[0].Eligible != 2 || w.Groups[0].EligibleOutside != 0 {
			t.Fatalf("%q: %+v", q, w)
		}
	}
}

// The machine to allow orders on is the fleet's, whatever the filter selects.
func TestOverviewWaitingScopedKeepsConsent(t *testing.T) {
	f := newWaitingFixtureWithRole(t, "size-m")
	f.e.consentBeat(f.e.mustEnroll(), "mini-off", "darwin", "arm64", calmSample, nil, nil)
	group := func(q string) api.WaitingGroup {
		t.Helper()
		return decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h"+q, nil)).Waiting.Groups[0]
	}
	all := group("")
	if len(all.Consent) != 1 {
		t.Fatalf("consent: %+v", all.Consent)
	}
	for _, q := range []string{"&runner_labels=linux", "&runner_labels=size-m"} {
		if got := group(q); !slices.Equal(got.Consent, all.Consent) {
			t.Errorf("%s: consent %+v, want %+v", q, got.Consent, all.Consent)
		}
	}
}
