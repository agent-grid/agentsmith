//go:build !windows

package server

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

func roomFixture(t *testing.T) *liveFixture {
	t.Helper()
	l := newLiveFixture(t)
	l.live(false, false)
	l.off(1)
	l.hub(func() { l.labels[0] = []string{"self-hosted", "linux", "docs"} })
	for range 9 {
		l.minute()
	}
	l.exec("DELETE FROM scaler_actions")
	l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
	l.job("queued", "", time.Hour)
	l.stopJobs(map[string]any{"id": 1, "status": "queued", "labels": []string{"self-hosted", "linux", "size-s"}})
	l.az.set(func() { l.az.quiet = true })
	return l
}

// roomTriggers are the two kinds of job that a machine makes room for: an ordinary
// one, and the queued job of a run that GitHub lists as held because of another job.
// Every rule for such a stop holds for both.
var roomTriggers = map[string]func(*testing.T) *liveFixture{
	"an ordinary job":            roomFixture,
	"a queued job of a held run": heldRoomFixture,
}

func heldRoomFixture(t *testing.T) *liveFixture {
	t.Helper()
	l := roomFixture(t)
	l.job("pending", "", time.Hour)
	l.hub(func() { l.gh.runs = "pending" })
	return l
}

// triedForHeldRun: GitHub lists the run of job 1 as held, and the job counted as
// ready all the same. Such a job keeps ordinary stops from being tried at all, so
// the one that was tried was to make room for it.
func (l *liveFixture) triedForHeldRun() {
	l.t.Helper()
	said := l.e.srv.jobsSaid()[1]
	if said.state != jobReady || said.held.why != siblingHeld || said.held.status != "pending" {
		l.t.Errorf("job 1 is not the ready job of a held run: %+v", said)
	}
}

func TestScalerRoomForWait(t *testing.T) {
	l := roomFixture(t)
	l.minute()
	l.wantSent("deallocate 1")
	rows := l.auto()
	if len(rows) != 1 {
		t.Fatalf("want one stop, got %+v", rows)
	}
	request, err := l.e.st.StopOfAction(t.Context(), rows[0].ID)
	if err != nil || request.State != store.StopPossiblySent || request.SentAt.IsZero() {
		t.Fatalf("missing open stop request: %+v, %v", request, err)
	}
	holds, err := l.e.st.ScalerHolds(t.Context())
	if err != nil || len(holds) != 1 || holds[0].ID != request.HoldID || holds[0].ActionID != rows[0].ID {
		t.Fatalf("stop and permit must share a hold: %+v, %v", holds, err)
	}
	l.minute()
	l.wantSent("deallocate 1")
	l.off(0)
	l.look()
	l.minute()
	l.wantSent("deallocate 1", "start 2")
}

func TestScalerRoomHeldRun(t *testing.T) {
	// The proposed trigger is read first, then the newest overdue job.
	// Either one can turn out to be waiting for approval.
	for _, age := range []time.Duration{30 * time.Minute, 2 * time.Hour} {
		t.Run(age.String(), func(t *testing.T) {
			l := roomFixture(t)
			id := l.job("queued", "", age)
			l.hub(func() { l.gh.heldJob = id })
			l.minute()
			if got := l.e.srv.jobsSaid()[id]; got.state != jobHeld {
				t.Fatalf("expected a direct held answer for job %d, got %+v", id, got)
			}
			l.wantSent("deallocate 1")
			if rows := l.auto(); len(rows) != 1 || !slices.Equal(rows[0].Demand, []string{"1"}) {
				t.Fatalf("expected only ready job 1 behind the stop, got %+v", rows)
			}
		})
	}
}

// The queued job of a held run is the only one that waits, and the machine that is
// on can't serve it. When another job of the run is held or had a runner, the
// machine makes room for it like for any other, and the one that fits starts. While
// the run waits as a whole its job is behind no stop and no start: the machine goes
// only because it is idle.
func TestScalerRoomForAHeldRun(t *testing.T) {
	for name, c := range map[string]struct {
		beside, runner string // the other job; "": none
		room           bool
	}{
		"held as a whole":   {},
		"another is queued": {beside: "queued"},
		"another is held":   {beside: "pending", room: true},
		"another had one":   {beside: "completed", runner: "build-9-a", room: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := roomFixture(t)
			if c.beside != "" {
				l.job(c.beside, c.runner, time.Hour)
			}
			l.hub(func() { l.gh.runs = "pending" })
			l.minute()
			l.wantSent("deallocate 1")
			rows := l.auto()
			if len(rows) != 1 {
				t.Fatalf("rows %+v", rows)
			}
			var demand []string
			detail, sent := "", []string{"deallocate 1"}
			if c.room {
				demand, detail, sent = []string{"1"}, scaler.MaxOn, append(sent, "start 2")
			}
			if !slices.Equal(rows[0].Demand, demand) || rows[0].Detail != detail {
				t.Errorf("the stop is for %q, %q; want %q, %q", rows[0].Demand, rows[0].Detail, demand, detail)
			}
			l.off(0)
			l.look()
			l.minute()
			l.wantSent(sent...)
		})
	}
}

func TestScalerRoomHeldEvidence(t *testing.T) {
	l := roomFixture(t)
	id := l.job("queued", "", 30*time.Minute)
	l.sync()
	ctx, now, s := t.Context(), l.e.now(), l.e.srv
	p, err := s.waitingPicture(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := l.e.st.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var last scalerLast
	if _, err = l.e.st.ScalerState(ctx, &last); err != nil {
		t.Fatal(err)
	}
	check := func(age time.Duration, earlier, want bool) {
		t.Helper()
		at := now.Add(-age)
		s.scaler.said[id] = jobSaid{at: at, state: jobHeld}
		for i := range p.queued {
			if p.queued[i].ID == id {
				p.queued[i].ReadAt, p.queued[i].EarlierRead = at, earlier
			}
		}
		in, err := s.scalerInput(ctx, now, p, settings, last)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(in.Demand, func(w scaler.Demand) bool { return w.ID == "2" && w.Held }) {
			t.Fatal("missing held job")
		}
		if got := slices.ContainsFunc(in.Machines, func(m scaler.Machine) bool { return m.ID == l.id[0] && !m.RoomUnknown }); got != want {
			t.Fatalf("age %v, earlier %t: expected conclusive routes %t, got %t", age, earlier, want, got)
		}
	}
	check(0, false, true)
	check(0, true, false)
	check(scalerListAge+time.Second, false, false)
	// An answer from the future proves nothing. The same one is good once the
	// clock got there, though the decision began before (#790).
	at := 6 * time.Second
	check(-at, false, false)
	l.e.advance(at)
	check(-at, false, true)
	check(-at, true, false)
	// A newer read of the queue has the job waiting again: the answer is over.
	s.scaler.said[id] = jobSaid{at: now, state: jobHeld}
	for i := range p.queued {
		p.queued[i].ReadAt, p.queued[i].EarlierRead = now.Add(time.Second), false
	}
	in, err := s.scalerInput(ctx, now, p, settings, last)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(in.Demand, func(w scaler.Demand) bool { return w.Held }) {
		t.Errorf("held by an answer from before the queue was read: %+v", in.Demand)
	}
}

// The first job is read slowly, so GitHub says that the other one is held
// seconds after the decision began. That is not from the future: the job that
// is ready still gets its room in the same decision (#790).
func TestScalerRoomHeldRunSlowRead(t *testing.T) {
	l := roomFixture(t)
	id := l.job("queued", "", 30*time.Minute)
	var read []int64
	l.hub(func() {
		l.gh.heldJob = id
		l.gh.jobRead = func(job int64) {
			if read = append(read, job); len(read) == 1 {
				l.e.advance(6 * time.Second)
			}
		}
	})
	l.minute()
	if len(read) < 2 || read[0] != 1 || !slices.Contains(read, id) || l.e.srv.jobsSaid()[id].state != jobHeld {
		t.Fatalf("want job 1 read before held job %d, got %v", id, read)
	}
	l.wantSent("deallocate 1")
}

func TestScalerRoomStatus(t *testing.T) {
	l := roomFixture(t)
	l.minute()
	l.wantSent("deallocate 1")
	for _, progress := range []string{"still counts", "confirmed it is off"} {
		if progress == "confirmed it is off" {
			l.off(0)
			l.look()
		}
		status := l.read()
		if !slices.ContainsFunc(status.Alerts, func(a api.ScalerAlert) bool {
			return a.Code == "making_room" && a.Severity == mcp.SeverityInfo && a.MachineID == l.id[0] &&
				strings.Contains(a.Text, "Job 1") && strings.Contains(a.Text, "machine limit") && strings.Contains(a.Text, progress)
		}) {
			t.Fatalf("missing explanation on settings: %+v", status.Alerts)
		}
		att, err := l.e.srv.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range att.Items {
			if item.Evidence.ScalerCode == "making_room" {
				t.Error("routine status reached MCP attention")
			}
		}
		ov := decode[api.Overview](t, l.e.mustStatus(200, "GET", "/api/ui/overview", nil))
		for _, a := range ov.ScalerAlerts {
			if a.Code == "making_room" {
				t.Error("routine status reached Overview warnings")
			}
		}
	}
}

func TestScalerRoomReserve(t *testing.T) {
	l := roomFixture(t)
	l.live(true, true)
	l.prices(1, 1)
	in, _, _, err := l.e.srv.inputNow(t.Context(), nil, l.e.now())
	if err != nil {
		t.Fatal(err)
	}
	// Enough for either machine, but not both. Include the conservative
	// charge from midnight for any unrecorded machines in the fixture.
	hours := in.Now.Sub(in.Now.UTC().Truncate(24 * time.Hour)).Hours()
	l.limit(in.Spend.USD + float64(len(in.Spend.NotRecorded))*hours + 1.5)
	l.minute()
	l.wantSent("deallocate 1")
	status := l.read()
	if !slices.ContainsFunc(status.Alerts, func(a api.ScalerAlert) bool {
		return a.Code == "making_room" && strings.Contains(a.Text, "one more hour")
	}) || slices.ContainsFunc(status.Alerts, func(a api.ScalerAlert) bool { return a.Code == "limit_reached" }) {
		t.Fatalf("wrong explanation: %+v", status.Alerts)
	}
	l.exec(`UPDATE state SET value_json=json_insert(value_json, '$.refusals[#]',
		json_object('action','start','reason','max_usd','requires','acme/web: other')) WHERE key='scaler'`)
	if !slices.ContainsFunc(l.read().Alerts, func(a api.ScalerAlert) bool { return a.Code == "limit_reached" }) {
		t.Fatal("room stop hid an unrelated limit warning")
	}
}

// Another machine whose stop is over, but whose labels are not back, is no
// competing stop. That can last.
func TestScalerRoomBesideARelease(t *testing.T) {
	l := roomFixture(t)
	l.exec(`INSERT INTO scaler_holds (machine_id, phase, roster, since, release_at) VALUES ('m_other', 'release', '[]', ?, ?)`, l.e.now().Unix()-600, l.e.now().Unix()-300)
	l.minute()
	l.wantSent("deallocate 1")
}

func TestScalerRoomRecheck(t *testing.T) {
	for name, change := range map[string]func(*liveFixture){
		"new compatible request at GitHub": func(l *liveFixture) {
			l.stopJobs(map[string]any{"id": 2, "status": "queued", "labels": []string{"docs"}})
		},
		"job assigned elsewhere on run list": func(l *liveFixture) {
			l.stopJobs(map[string]any{"id": 1, "status": "queued", "runner_id": 102, "labels": []string{"self-hosted", "linux", "size-s"}})
		},
		"another machine is held before the commit": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec(`INSERT INTO scaler_holds (machine_id, phase, roster, since) VALUES ('m_other', 'hold', '[]', ?)`, l.e.now().Unix())
				}
			}
		},
		"missing hold": func(l *liveFixture) { l.e.srv.scaler.holdOf = l.e.srv.openHold },
		"stops switched off": func(l *liveFixture) {
			l.az.set(func() {
				l.az.during = func(string) {
					l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn, s.StopEnabled = 1, false })
				}
			})
		},
		"starts switched off": func(l *liveFixture) {
			l.az.set(func() {
				l.az.during = func(string) {
					l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn, s.StartEnabled = 1, false })
				}
			})
		},
		"no tag on its VM": func(l *liveFixture) {
			l.az.set(func() { l.az.vm[testVM(0)] = azureVM{Power: vmRunning} })
		},
		"runner busy at GitHub": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.hub(func() { l.gh.busy[101] = true }) } })
		},
		"runner busy by its agent just before the write": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec(`UPDATE runners SET busy = 1 WHERE machine_id = ?`, l.id[0])
				}
			}
		},
		"held by its owner": func(l *liveFixture) {
			l.az.set(func() {
				l.az.during = func(string) {
					l.hub(func() { l.gh.labels[101] = []string{"self-hosted", "linux", "docs", "keep-off"} })
				}
			})
		},
		"the lists before a stop can't be read": func(l *liveFixture) {
			l.hub(func() {
				l.gh.stopRead = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
			})
		},
		"the queue was read too long ago": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.queueRead(l.e.now().Add(-2 * time.Minute)) } })
		},
		"a run whose jobs are not known": func(l *liveFixture) {
			l.az.set(func() {
				l.az.during = func(string) {
					l.exec(`INSERT OR IGNORE INTO runs (id, repo, workflow_name, status, run_attempt, created_at, updated_at) VALUES (901, 'acme/web', 'CI', 'queued', 1, ?1, ?1)`, l.e.now().Unix())
				}
			})
		},
		"job picked up": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.hub(func() { l.gh.job[1] = "in_progress" }) } })
		},
		"limit raised": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.live(true, true) } })
		},
		"now fits": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.hub(func() { l.gh.labels[101] = sizeS }) } })
		},
		"no group evidence": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.exec("DELETE FROM github_runner_groups") } })
		},
		"old group despite a fresh runner list": func(l *liveFixture) {
			l.az.set(func() { l.az.during = func(string) { l.groups(l.e.now().Add(-2 * time.Minute)) } })
		},
		"grant lost before commit": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec("DELETE FROM github_runner_groups")
				}
			}
		},
		"trigger taken before commit": func(l *liveFixture) {
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					l.exec("UPDATE jobs SET status='in_progress',runner_id=102 WHERE id=1")
				}
			}
		},
		"assignment just before write": func(l *liveFixture) {
			// No change to the queued jobs. Only recheckStop sees this.
			l.e.srv.scaler.checking = func(inside bool) {
				if inside {
					id := l.job("in_progress", "", time.Second)
					l.exec("UPDATE jobs SET runner_id=101 WHERE id=?", id)
				}
			}
		},
	} {
		for trigger, fixture := range roomTriggers {
			t.Run(trigger+"/"+name, func(t *testing.T) {
				l := fixture(t)
				change(l)
				l.minute()
				l.wantSent()
				if _, ok := l.e.srv.scaler.refused[refusedKey{l.id[0], true}]; !ok {
					t.Fatal("never tried the final check")
				}
				if l.gh.runs == "pending" {
					l.triedForHeldRun()
				}
				if len(l.auto()) != 0 {
					t.Fatal(l.auto())
				}
			})
		}
	}
	// What made the job count as ready is asked again right before the stop.
	t.Run("the other job is gone", func(t *testing.T) {
		l := heldRoomFixture(t)
		l.az.set(func() { l.az.during = func(string) { l.exec(`DELETE FROM jobs WHERE id = 2`) } })
		l.minute()
		l.wantSent()
		l.triedForHeldRun()
		if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != scaler.WorkWaits {
			t.Errorf("refused with %q", got)
		}
	})
	t.Run("compatible job just before write", func(t *testing.T) {
		l := roomFixture(t)
		l.e.srv.scaler.checking = func(inside bool) {
			if inside {
				id := l.job("queued", "", time.Second)
				l.exec(`UPDATE jobs SET labels_json='["docs"]' WHERE id=?`, id)
			}
		}
		l.minute()
		l.wantSent()
		if rows := l.auto(); len(rows) != 0 {
			t.Fatal(rows)
		}
		if got := l.e.srv.scaler.refused[refusedKey{l.id[0], true}].why.Reason; got != scaler.WorkWaits {
			t.Fatalf("want late work refusal, got %q", got)
		}
		var n int
		err := l.e.st.DB.QueryRow(`SELECT COUNT(*) FROM scaler_stops WHERE machine_id=? AND state=?
			AND reason=? AND ended_by=? AND action_id=0 AND sent_at=0`,
			l.id[0], store.StopNeverSent, scaler.WorkWaits, store.StopBySender).Scan(&n)
		if err != nil || n != 1 {
			t.Fatalf("want one unused permit retired by sender, got %d, %v", n, err)
		}
	})
}

// With the real hold: the machine makes room for the queued job of a held run only
// after its labels were off for the whole wait, and only if the last look finds
// nothing against it.
func TestScalerRoomForAHeldRunNeedsItsHold(t *testing.T) {
	docs := []string{"linux", "docs"}
	for name, against := range map[string]func(h *heldFixture){
		"nothing":         nil,
		"a label is back": func(h *heldFixture) { h.relabels(docs) },
		"a job that fits, in another held run": func(h *heldFixture) {
			hr := h.q.add("acme/web", 50, h.e.now(), "pending", []string{"release"}, "pending", "queued")
			h.q.edit(func() { hr.jobs[1].Labels = docs })
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldFixture(t)
			h.hub(func() { h.labels[0], h.labels[1], h.gh.runs = docs, sizeS, "pending" })
			h.off(1)
			h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.MaxHeld, s.MaxOn = 1, 1 })
			h.job("queued", "", time.Hour)
			h.job("pending", "", time.Hour)
			h.due() // nothing is sent before that
			if against != nil {
				h.atLook(func() { against(h) })
			}
			h.minute()
			h.triedForHeldRun()
			if against == nil {
				h.wantSent("deallocate 1")
				if rows := h.auto(); len(rows) != 1 || !slices.Equal(rows[0].Demand, []string{"1"}) {
					t.Errorf("rows %+v, want one stop for job 1", rows)
				}
				return
			}
			h.wantSent()
			if got := h.e.srv.scaler.refused[refusedKey{h.id[0], true}].why.Reason; got != refusedNoHold {
				t.Errorf("refused with %q, want %q", got, refusedNoHold)
			}
		})
	}
}

// Exercise the write boundary independently of the planner. The machine
// is ordinary, so the old shared-only guard would commit this stop. It is idle
// for long enough, so only the fit of the late job can refuse it.
func TestScalerRoomTransaction(t *testing.T) {
	for name, late := range map[string]bool{"no other job": false, "late compatible job": true} {
		t.Run(name, func(t *testing.T) {
			l := roomFixture(t)
			ctx := t.Context()
			l.live(false, false)
			for range 2 { // 590 seconds of idle time are not the 600 that the policy asks for
				l.minute()
			}
			l.exec("DELETE FROM scaler_actions")
			l.set(func(s *api.ScalerSettings) { l.liveSet(s); s.MaxOn = 1 })
			hold, err := l.heldID(ctx, l.id[0])
			if err != nil {
				t.Fatal(err)
			}
			now := l.e.now()
			a := api.ScalerAction{MachineID: l.id[0], AzureID: testVM(0), At: now, Action: "stop", Detail: scaler.MaxOn,
				Requires: newNeed("acme/web", []string{"self-hosted", "linux", "size-s"}).String(), Demand: []string{"1"}}
			permit, err := l.e.st.PermitStop(ctx, a.MachineID, a.AzureID, hold, now)
			if err != nil {
				t.Fatal(err)
			}
			a.RequestID = permit.ID
			policy, err := l.e.st.ScalerSettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			check := store.ScalerCheck{Hold: hold, Policy: &policy, Listeners: []store.StopListener{{ID: 101, Name: l.names[0], Root: strings.Repeat("a", 12), Repos: []string{"acme/web"}, Labels: l.labels[0]}}}
			if late {
				id := l.job("queued", "", time.Second)
				l.exec(`UPDATE jobs SET labels_json='["docs"]' WHERE id=?`, id)
			}
			// Even with matching versions, the in-transaction fit check must veto.
			if check.Room, err = l.e.st.RoomVersion(ctx); err != nil {
				t.Fatal(err)
			}
			err = l.e.st.SendScalerAction(ctx, now, &a, check)
			r, e := l.e.st.StopRequest(ctx, permit.ID)
			if e != nil {
				t.Fatal(e)
			}
			holds, e := l.e.st.ScalerHolds(ctx)
			if e != nil || len(holds) != 1 || holds[0].ID != hold {
				t.Fatalf("want the one hold: %+v, %v", holds, e)
			}
			if !late {
				if err != nil || a.ID == 0 || len(l.auto()) != 1 || holds[0].ActionID != a.ID || r.ActionID != a.ID || r.State != store.StopPossiblySent {
					t.Fatalf("want one stop with the hold and the used permit: row %d, hold %+v, permit %+v, %v", a.ID, holds, r, err)
				}
				return
			}
			if !errors.Is(err, store.ErrScalerWork) || a.ID != 0 {
				t.Fatalf("late compatible work must veto the stop, got row %d, error %v", a.ID, err)
			}
			if r.State != store.StopPermit || r.ActionID != 0 || !r.SentAt.IsZero() {
				t.Fatalf("veto consumed the permit: %+v", r)
			}
			if holds[0].ActionID != 0 || len(l.auto()) != 0 {
				t.Fatalf("veto linked the hold or saved a stop: %+v", holds)
			}
		})
	}
}
