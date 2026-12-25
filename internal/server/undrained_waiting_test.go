package server

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// #682: the runners of a machine undrained on the machine itself are in the
// waiting picture (groups, idle reasons, capability, the machine's row, MCP),
// with a runner filter and without. Those of a machine that drains are not.
func TestLocallyUndrainedMachineInWaitingPicture(t *testing.T) {
	f := newWaitingFixture(t)
	if _, err := f.e.st.DB.Exec(`UPDATE jobs SET labels_json = '["self-hosted","linux"]' WHERE id = 203`); err != nil {
		t.Fatal(err)
	}
	beat := func(rep *api.DrainReport) {
		t.Helper()
		f.e.advance(10 * time.Second)
		h := testHost("build-1")
		h.OS, h.Arch = "linux", "amd64"
		if code, out := f.e.heartbeat(f.build1.AgentToken, api.Heartbeat{SentAt: f.e.now(), Host: h, RunnersOK: true, Drain: rep, Runners: []api.RunnerState{
			{RootHash: "ccccccccccc1", Name: "build-1-a", Scope: "acme/web", Managed: true, Listener: true, Busy: true, Labels: []string{"undrained"}},
			{RootHash: "ccccccccccc2", Name: "build-1-b", Scope: "acme/web", Managed: true, Listener: true, Labels: []string{"undrained"}}}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
	}
	// n is 1 while build-1's runners count, else 0.
	check := func(when string, n int) {
		t.Helper()
		for _, path := range []string{"/api/ui/overview?window=1h", "/api/ui/overview?window=1h&runner_labels=undrained"} {
			ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", path, nil))
			i := slices.IndexFunc(ov.Waiting.Groups, func(g api.WaitingGroup) bool { return len(g.Labels) == 2 })
			if i < 0 {
				t.Fatalf("%s: %s: no group: %+v", when, path, ov.Waiting)
			}
			if g := ov.Waiting.Groups[i]; g.Eligible != 2*n || g.EligibleBusy != n || len(g.Matching) != n || (g.Cause == api.WaitingNoMatch) != (n == 0) {
				t.Errorf("%s: %s: group %+v", when, path, g)
			}
			if ov.Waiting.IdleCanTake != n {
				t.Errorf("%s: %s: %d idle can take a job, want %d", when, path, ov.Waiting.IdleCanTake, n)
			}
			// The other group's idle reasons name build-1's idle runner too, beside
			// release-1's and build-2's.
			idle, want := 0, n
			if !strings.Contains(path, "runner_labels") {
				want += 2
			}
			for _, g := range ov.Waiting.Groups[1-i].Idle {
				idle += g.Runners
			}
			if idle != want {
				t.Errorf("%s: %s: %d idle runners in the reasons, want %d", when, path, idle, want)
			}
			c := slices.IndexFunc(ov.Capability, func(c api.LabelCapability) bool { return len(c.Labels) == 2 })
			if c < 0 || ov.Capability[c].Runners != 2*n || ov.Capability[c].Busy != n || ov.Capability[c].WaitingRunners != 2*n {
				t.Errorf("%s: %s: capability %+v", when, path, ov.Capability)
			}
		}
		for _, m := range decode[api.List[api.Machine]](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines", nil)).Items {
			if m.ID == f.build1.MachineID && (m.Waiting != nil) != (n == 1) {
				t.Errorf("%s: machine waiting %+v", when, m.Waiting)
			}
		}
		p, err := f.e.srv.waitingPicture(t.Context(), f.e.now())
		if err != nil || len(p.runners)-len(p.serving) != n*2 && when == "undrained locally" {
			t.Errorf("%s: %d runners shown, %d decided on, %v", when, len(p.runners), len(p.serving), err)
		}
	}
	beat(nil)
	check("serving", 1)
	m := decode[api.Machine](t, f.e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+f.build1.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain}))
	rev := m.Drain.Rev
	beat(&api.DrainReport{Rev: &rev, State: api.ReportDraining})
	check("draining", 0)
	undone := &api.DrainReport{Rev: &rev, State: api.ReportServing, Override: true}
	beat(undone)
	check("undrained locally", 1)
	// A new drain holds again.
	f.e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+f.build1.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
	check("drained again", 0)
}

// A machine undrained locally is never suggested for runner orders itself, but
// its free runner ends the suggestions for a group that it fits, as the free
// runner of a machine that serves does.
func TestLocallyUndrainedMachineAndConsent(t *testing.T) {
	f := newWaitingFixtureWithRole(t, "size-m") // acme/web waits for [self-hosted, macos, size-m]
	e := f.e
	spare, undrained := e.mustEnroll(), e.mustEnroll()
	// check beats both machines, undrained with one runner, and compares the
	// machines that are suggested.
	check := func(when string, rep *api.DrainReport, label string, busy bool, cause string, want ...string) {
		t.Helper()
		e.advance(5 * time.Second)
		e.consentBeat(spare, "mini-spare", "darwin", "arm64", calmSample, nil, nil)
		h := testHost("mini-undrained")
		h.OS, h.Arch = "darwin", "arm64"
		sample := calmSample
		sample.T = e.now().Add(-time.Second)
		if code, out := e.heartbeat(undrained.AgentToken, api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true, Drain: rep, Samples: []api.Sample{sample},
			Runners: []api.RunnerState{{RootHash: "e00000000001", Name: "u1", Scope: "acme/web", Managed: true, Listener: true, Busy: busy, Labels: []string{label}}}}); code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, out)
		}
		slices.Sort(want)
		for _, path := range []string{"/api/ui/overview?window=1h", "/api/ui/overview?window=1h&runner_labels=" + label} {
			ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", path, nil))
			if len(ov.Waiting.Groups) != 1 {
				t.Fatalf("%s: %s: groups %+v", when, path, ov.Waiting.Groups)
			}
			g, got := ov.Waiting.Groups[0], []string(nil)
			for _, c := range g.Consent {
				got = append(got, c.MachineID)
			}
			slices.Sort(got)
			if g.Cause != cause && !strings.Contains(path, "runner_labels") || !slices.Equal(got, want) {
				t.Errorf("%s: %s: cause %q, suggested %v, want %q, %v", when, path, g.Cause, got, cause, want)
			}
		}
		m := decode[api.MachineDetail](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+spare.MachineID, nil)).Machine
		if o := m.RunnerOrders; o == nil || (o.Role == "size-m") != slices.Contains(want, spare.MachineID) {
			t.Errorf("%s: the spare machine's runner orders %+v", when, o)
		}
	}
	check("serving, does not fit", nil, "other", false, api.WaitingBusy, spare.MachineID, undrained.MachineID)
	check("serving, free", nil, "size-m", false, api.WaitingIdleMatch)
	m := decode[api.Machine](t, e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+undrained.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain}))
	rev := m.Drain.Rev
	check("draining", &api.DrainReport{Rev: &rev, State: api.ReportDraining}, "size-m", false, api.WaitingBusy, spare.MachineID)
	undone := &api.DrainReport{Rev: &rev, State: api.ReportServing, Override: true}
	check("undrained locally, does not fit", undone, "other", false, api.WaitingBusy, spare.MachineID)
	check("undrained locally, busy", undone, "size-m", true, api.WaitingBusy, spare.MachineID)
	check("undrained locally, free", undone, "size-m", false, api.WaitingIdleMatch)
}

// undrainedFleet: build-1 was undrained on the machine itself, build-2 is off,
// and a job has waited long enough for the scaler and burst to act, on a fleet
// that has decided every minute for 14 minutes.
func undrainedFleet(t *testing.T, busy bool) *scalerFixture {
	t.Helper()
	f := newScalerFixture(t)
	f.agent[0], f.runner[0].Busy = busy, busy
	f.off(1)
	b := burstDryRun()
	b.WaitS, b.Pools[0].Labels = 60, []string{"self-hosted", "linux", "size-s"}
	if err := f.e.st.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
		t.Fatal(err)
	}
	m := decode[api.Machine](t, f.e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+f.id[0]+"/drain", api.DrainRequest{Until: api.UntilUndrain}))
	f.drain = map[int]*api.DrainReport{0: {Rev: &m.Drain.Rev, State: api.ReportServing, Override: true}}
	f.minute()
	f.job("queued", "", 5*time.Minute)
	for range 14 {
		f.minute()
	}
	if m := decode[api.Machine](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/machines/"+f.id[0], nil)); m.Drain == nil || m.Drain.State != api.DrainOverridden {
		t.Fatalf("build-1 is not undrained locally: %+v", m.Drain)
	}
	return f
}

// #682 changes what is shown, never what is decided, idle or busy: these are the
// decisions made before it for the same fleet. This test passes on the code
// before the change too, and must stay as it is.
func TestLocallyUndrainedDecisions(t *testing.T) {
	for _, busy := range []bool{false, true} {
		f := undrainedFleet(t, busy)
		// build-1 is refused a stop, as one that drains.
		if rows := f.rows(); !slices.Equal(rows, []string{"stop 1 draining", "start 2"}) {
			t.Errorf("busy %v: scaler rows %q", busy, rows)
		}
		ov := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h", nil))
		filtered := decode[api.Overview](t, f.e.mustStatus(http.StatusOK, "GET", "/api/ui/overview?window=1h&runner_labels=size-s", nil))
		for _, b := range []*api.BurstState{ov.Burst, filtered.Burst} {
			if b == nil || b.Wanted != 1 || b.Reason != "" {
				t.Errorf("busy %v: burst on the Overview %+v", busy, b)
			}
		}
		samples, err := f.e.st.BurstSamples(t.Context(), f.e.now().Add(-time.Minute), f.e.now())
		if err != nil || len(samples) == 0 || samples[len(samples)-1].BurstWanted == nil || *samples[len(samples)-1].BurstWanted != 1 {
			t.Errorf("busy %v: burst in the queue samples %+v, %v", busy, samples, err)
		}
	}
}

// And their input, on the same fleet, is what the rule before #682 gives (the
// intent alone), so any decision on it is the same.
func TestLocallyUndrainedDecisionInput(t *testing.T) {
	for _, busy := range []bool{false, true} {
		f := undrainedFleet(t, busy)
		srv := f.e.srv
		now := f.e.now()
		p, err := srv.waitingPicture(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		if g := p.now.Groups; len(g) != 1 || g[0].Eligible != 1 || !p.machines[slices.IndexFunc(p.machines, func(m routeMachine) bool { return m.row.ID == f.id[0] })].undrained {
			t.Fatalf("busy %v: build-1 is not in the page's picture: %+v", busy, g)
		}
		settings, err := f.e.st.Settings(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		gh, err := f.e.st.JobGitHubStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// The picture by the old rule: only the intent is known.
		before := p
		before.machines, before.runners = slices.Clone(p.machines), nil
		for i := range before.machines {
			m := &before.machines[i]
			m.undrained = false
			for _, r := range m.runners {
				if m.current && !m.draining && r.listener {
					before.runners = append(before.runners, r.routing(m.row.ID))
				}
			}
		}
		if !reflect.DeepEqual(p.serving, before.runners) {
			t.Errorf("busy %v: burst's runners %+v, before %+v", busy, p.serving, before.runners)
		}
		burst := func(runners []routing.Runner) *api.BurstState {
			t.Helper()
			st, err := srv.burstNow(t.Context(), runners, p.listing, p.queued, settings, gh, now)
			if err != nil {
				t.Fatal(err)
			}
			return st
		}
		if got, want := burst(p.serving), burst(before.runners); !reflect.DeepEqual(got, want) {
			t.Errorf("busy %v: burst decides %+v, before %+v", busy, got, want)
		}
		decide := func(p waitPicture) (scaler.Input, scaler.Decision) {
			t.Helper()
			srv.newestLists(now, &p, true)
			var last scalerLast
			if _, err := f.e.st.ScalerState(t.Context(), &last); err != nil {
				t.Fatal(err)
			}
			in, err := srv.scalerInput(t.Context(), now, p, settings, last)
			if err != nil {
				t.Fatal(err)
			}
			return in, scaler.Decide(in)
		}
		in, d := decide(p)
		inBefore, dBefore := decide(before)
		if !reflect.DeepEqual(in, inBefore) || !reflect.DeepEqual(d, dBefore) {
			t.Errorf("busy %v: scaler decides %+v on %+v, before %+v on %+v", busy, d, in, dBefore, inBefore)
		}
		// This fleet tells the two rules apart: with the page's one, burst has an
		// idle runner for the job, and the scaler a machine that it may stop.
		if !busy {
			if got := burst(p.runners); got.Wanted != 0 {
				t.Errorf("burst on the page's runners wants %d, so this test proves nothing", got.Wanted)
			}
		}
		if i := slices.IndexFunc(in.Machines, func(m scaler.Machine) bool { return m.ID == f.id[0] }); i < 0 || !in.Machines[i].Draining {
			t.Errorf("busy %v: the scaler's build-1 does not drain: %+v", busy, in.Machines)
		}
	}
}
