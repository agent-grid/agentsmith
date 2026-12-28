//go:build !windows

package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestSharedCapacityRoutes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		other    int
		online   int
		addOther bool
		second   bool
		want     []string
	}{
		{"free mismatched peer", 0, 0, false, false, []string{"start 2"}},
		{"only mismatched peer off", 0, 1, false, false, nil},
		{"cheaper mismatched peer off", 0, -1, false, false, []string{"start 2"}},
		{"matching wake in flight", -1, -1, false, true, []string{"start 1"}},
		{"other wake in flight", 0, -1, true, true, []string{"start 1", "start 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLiveFixture(t)
			l.live(false, false)
			if tc.other >= 0 {
				l.hub(func() { l.labels[tc.other] = []string{"self-hosted", "linux", "size-m"} })
			}
			for i := range 2 {
				if i != tc.online {
					l.off(i)
				}
			}
			if tc.online == 1 {
				l.hub(func() { l.agent[1], l.runner[1].Busy = true, true })
			}
			l.minute()
			l.set(func(s *api.ScalerSettings) {
				l.liveSet(s)
				for i := range s.Machines {
					s.Machines[i].OS = "linux"
					s.Machines[i].LinuxWakeLabels = []string{"size-s", "size-m"}
				}
			})
			id := l.job("queued", "", time.Hour)
			if tc.addOther {
				l.exec(`UPDATE jobs SET labels_json='["self-hosted","linux","size-m"]' WHERE id=?`, id)
			}
			l.minute()
			if tc.second {
				l.wantSent("start 1")
				if a := l.auto(); len(a) != 1 || a[0].EndedAt != nil {
					t.Fatal("expected open start")
				}
				l.job("queued", "", time.Hour)
				l.minute()
			}
			l.wantSent(tc.want...)

		})
	}
}

func TestSharedExpiredSend(t *testing.T) {
	l := restrictedStop(t)
	l.stopJobs(map[string]any{"id": 1, "status": "completed"})
	hit := false
	l.e.srv.scaler.written = func() { hit = true; l.e.advance(6 * time.Second) }
	l.minute()
	if !hit {
		t.Fatal("did not reach row")
	}
	if r := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why; r.Detail != "slow" {
		t.Fatalf("missing slow refusal: %+v", r)
	}
	// Nothing was sent: neither a skipped nor an unsent try, and no call in the
	// timing history, also after a restart. The request says why.
	for range 2 {
		l.wantSent()
		var skipped, unsent int
		if err := l.e.st.DB.QueryRow(`SELECT COALESCE(SUM(skipped_tries), 0), COALESCE(SUM(unsent_tries), 0) FROM scaler_actions`).Scan(&skipped, &unsent); err != nil {
			t.Fatal(err)
		}
		if h, err := l.e.srv.recentMachineTiming(t.Context(), l.id[0], l.e.now()); err != nil || len(h) != 0 || skipped != 0 || unsent != 0 {
			t.Fatalf("timing history %+v, %v, %d skipped and %d unsent tries", h, err, skipped, unsent)
		}
		if rows := l.auto(); len(rows) != 0 {
			t.Fatalf("a stop is open: %+v", rows)
		}
		if state, reason := l.request(); state != store.StopNeverSent || reason != refusedGitHub {
			t.Fatalf("request %s, %s", state, reason)
		}
		l.e.srv.scaler.written = nil
		l.az.power(0, vmUnknown) // no new stop
		l.restart()
	}
}

func TestSharedRules(t *testing.T) {
	s := api.DefaultScalerSettings()
	s.Machines = []api.ScalerMachine{{MachineID: "build-1", OS: "linux", LinuxWakeLabels: []string{"docs", "size-s"}}}
	old := lastOnRules(s)
	s.Machines[0].LinuxWakeLabels = []string{"size-s", "docs"}
	if lastOnRules(s) != old {
		t.Fatal("order changed the decision")
	}
	s.Machines[0].LinuxWakeLabels = []string{"docs"}
	if lastOnRules(s) == old {
		t.Fatal("stale budget decision survives permission change")
	}
}

func TestSharedPolicyChange(t *testing.T) {
	for _, change := range []string{"starts off", "fallback restricted"} {
		t.Run(change, func(t *testing.T) {
			l := restrictedStop(t)
			l.hub(func() { l.labels[1] = []string{"keep-off", "other"} })
			l.stopJobs(map[string]any{"id": 1, "status": "completed"})
			l.job("completed", l.names[0], time.Hour)
			l.exec("UPDATE jobs SET completed_at=created_at WHERE status='completed'")
			hit := false
			l.e.srv.scaler.checking = func(inside bool) {
				if inside && !hit {
					hit = true
					l.set(func(s *api.ScalerSettings) {
						l.liveSet(s)
						s.Machines[0].LinuxWakeLabels = []string{"size-s"}
						if change == "starts off" {
							s.StartEnabled = false
						} else {
							s.Machines[1].OS = "linux"
							s.Machines[1].LinuxWakeLabels = []string{"other"}
						}
					})
				}
			}
			l.minute()
			if !hit {
				t.Fatal("did not reach switch check")
			}
			l.wantSent()
		})
	}
}

func TestSharedListenerRepoSpacing(t *testing.T) {
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total_count":0,"runners":[]}`))
	}))
	defer fake.Close()
	c, err := github.New(fake.URL, "asa_TESTTOKEN", "test")
	if err != nil {
		t.Fatal(err)
	}
	l := newLiveFixture(t)
	s := l.e.srv
	for _, checked := range []bool{true, false} {
		read := s.sharedList(c, "acme/web", l.e.now(), checked)
		<-read.done
		if read.err != nil || read.checked != checked {
			t.Fatal(read.err, read.checked)
		}
		l.e.advance(20 * time.Second)
	}
	paused, successful := s.triedList("acme/web", l.e.now())
	later, _ := s.triedList("acme/web", l.e.now().Add(20*time.Second))
	if !paused || !successful || later {
		t.Fatal("an ordinary repo read changed the checked read's one-minute pause")
	}
}

func TestSharedIncomplete(t *testing.T) {
	for _, scope := range []string{"acme/web", "acme"} {
		for name, payload := range map[string]string{
			"missing busy":   `{"total_count":1,"runners":[{"id":1,"name":"build-1","status":"online","labels":[{"name":"docs"}]}]}`,
			"null busy":      `{"total_count":1,"runners":[{"id":1,"name":"build-1","status":"online","busy":null,"labels":[{"name":"docs"}]}]}`,
			"missing count":  `{"runners":[{"id":1,"name":"build-1","status":"online","busy":false,"labels":[{"name":"docs"}]}]}`,
			"unknown status": `{"total_count":2,"runners":[{"id":1,"name":"build-1","status":"online","busy":false,"labels":[{"name":"docs"}]},{"id":2,"name":"build-2","status":"unknown","busy":false,"labels":[{"name":"docs"}]}]}`,
			"complete":       `{"total_count":1,"runners":[{"id":1,"name":"build-1","status":"online","busy":false,"labels":[{"name":"docs"}]}]}`,
		} {
			t.Run(scope+"/"+name, func(t *testing.T) {
				fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(payload)) }))
				defer fake.Close()
				c, err := github.New(fake.URL, "asa_TESTTOKEN", "test")
				if err != nil {
					t.Fatal(err)
				}
				rs, err := listRunners(t.Context(), c, scope)
				if name == "complete" {
					if err != nil || len(rs) != 1 || !rs[0].online || rs[0].busy {
						t.Fatalf("invalid positive control %v", err)
					}
					return
				}
				if err == nil || len(rs) != 0 {
					t.Errorf("incomplete response must reject the entire list, got %v, %v", rs, err)
				}
			})
		}
	}
}

func TestSharedReentry(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
		s.Machines[1].LinuxWakeLabels = []string{"size-s"}
		s.Machines[1].OS = "linux"
	})
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	l.wantSent("start 1")
	set, err := l.e.st.ScalerSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	patch := func(ms []api.ScalerMachine, want int) {
		t.Helper()
		l.e.mustStatus(want, "PATCH", "/api/ui/settings", map[string]any{"password": testPassword, "scaler": map[string]any{"machines": ms}})
	}
	patch(set.Machines[1:], 200)
	set.Machines[0].LinuxWakeLabels = nil
	patch(set.Machines, 409)
}

func TestSharedDisabled(t *testing.T) {
	l := waiting(t)
	l.set(func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines = s.Machines[:1]
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	})
	l.exec("UPDATE runners SET service_state=?, listener=0, managed=0 WHERE machine_id=?", api.ServiceDisabled, l.id[0])
	l.minute()
	l.wantSent()
}

func TestSharedHoldAtSend(t *testing.T) {
	l := waiting(t)
	setup := func(s *api.ScalerSettings) {
		l.liveSet(s)
		s.Machines = s.Machines[:1]
		s.Machines[0].LinuxWakeLabels = []string{"size-s"}
	}
	l.set(setup)
	hit := false
	l.e.srv.scaler.checking = func(inside bool) {
		if inside && !hit {
			hit = true
			l.set(func(s *api.ScalerSettings) { setup(s); s.HoldLabels = []string{"size-s"} })
		}
	}
	l.minute()
	if !hit {
		t.Fatal("did not reach transaction")
	}
	l.wantSent()
}

func TestSharedDisabledProof(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		disabled, online, busy, assigned, allowed bool
	}{
		{"known disabled", true, false, false, false, true},
		{"missing listener", false, false, false, false, false},
		{"still online", true, true, false, false, false},
		{"busy", true, false, true, false, false},
		{"assigned by id", true, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := routeMachine{}
			m.row.ID = "m"
			m.runners = []routeRunner{
				{name: "build-a", githubID: 10, scope: "acme/web", listener: true},
				{name: "build-b", githubID: 11, scope: "acme/web", stopped: tc.disabled},
			}
			fresh := map[string][]runnerNow{"acme/web": {
				{id: 10, name: "build-a", online: true},
				{id: 11, name: "build-b", online: tc.online, busy: tc.busy},
			}}
			jobs := stopJobs{"acme/web": nil}
			if tc.assigned {
				id := int64(11)
				jobs["acme/web"] = []github.Job{{Status: "in_progress", RunnerID: &id}}
			}
			var check store.ScalerCheck
			why := jobs.check("m", waitPicture{machines: []routeMachine{m}}, fresh, &check, false)
			if (why == "") != tc.allowed || tc.allowed && (len(check.Listeners) != 2 || !check.Listeners[1].Disabled) {
				t.Fatalf("reason %q, roster %+v", why, check.Listeners)
			}
		})
	}
}
