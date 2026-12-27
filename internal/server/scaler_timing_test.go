//go:build !windows

package server

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

type startTimes struct {
	sent, running, ready, matching, job sql.NullInt64
}

func (l *liveFixture) times() startTimes {
	l.t.Helper()
	var x startTimes
	if err := l.e.st.DB.QueryRow(`SELECT called_at, running_at, ready_at, matching_at, json_extract(trigger_json, '$.id')
		FROM scaler_actions WHERE kind='auto' AND machine_id=? AND action='start' AND stage<>'' ORDER BY id DESC LIMIT 1`, l.id[0]).
		Scan(&x.sent, &x.running, &x.ready, &x.matching, &x.job); err != nil {
		l.t.Fatal(err)
	}
	return x
}

func TestScalerTimingRunnerEvidence(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.wantSent("start 1")
	first := l.times()
	if first.sent.Int64 != l.e.now().Unix() || first.running != first.sent || first.job.Int64 != 1 || first.ready.Valid || first.matching.Valid {
		t.Fatalf("at send: %+v", first)
	}
	l.on(0)
	l.hub(func() { l.labels[0] = []string{"self-hosted", "linux"} })
	l.minute()
	online := l.e.now().Unix()
	if got := l.times(); got.ready.Int64 != online || got.matching.Valid {
		t.Fatalf("online without the requested size: %+v", got)
	}
	srv, err := New(l.e.srv.Cfg, l.e.st, l.e.srv.Log)
	if err != nil {
		t.Fatal(err)
	}
	srv.Now, srv.jobs.githubBase = l.e.now, l.e.srv.jobs.githubBase
	srv.renewAppToken(t.Context())
	l.hub(func() { l.labels[0] = sizeS })
	l.e.advance(time.Minute)
	l.groups(l.e.now())
	matched := l.e.now().Unix()
	srv.observeStarts(t.Context())
	l.e.advance(time.Minute)
	l.groups(l.e.now())
	srv.observeStarts(t.Context())
	if got := l.times(); got.ready.Int64 != online || got.matching.Int64 != matched || got.sent != first.sent || got.running != first.running {
		t.Fatalf("later match after restart: %+v", got)
	}
}

func TestScalerTimingStop(t *testing.T) {
	l := idling(t)
	l.az.set(func() {
		v := l.az.vm[testVM(0)]
		v.Size = "Standard_X4_v2"
		l.az.vm[testVM(0)] = v
	})
	l.untilSent("deallocate 1")
	l.minute()
	var size string
	var due, decided, sent, off int64
	err := l.e.st.DB.QueryRow(`SELECT vm_size,due_at,at,called_at,confirmed_at FROM scaler_actions
		WHERE kind='auto' AND action='stop' AND ended='off'`).Scan(&size, &due, &decided, &sent, &off)
	if err != nil || size != "Standard_X4_v2" || due == 0 || due > decided || decided > sent || sent > off {
		t.Fatalf("stop: size %q, due %d, decision %d, send %d, off %d: %v", size, due, decided, sent, off, err)
	}
}

func TestScalerTimingAttempts(t *testing.T) {
	l := waiting(t)
	l.one()
	l.az.set(func() { l.az.quiet = true })
	l.minute()
	first := l.times()
	l.minute()
	l.wantSent("start 1", "start 1")
	l.on(0)
	l.minute()
	if got := l.times(); got.sent != first.sent || !got.ready.Valid || got.running.Valid {
		t.Fatalf("runner ended the start before Azure: %+v", got)
	}
}

func TestScalerTimingBoundaries(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	sent := l.times().sent.Int64
	l.on(0)
	observe := func() {
		t.Helper()
		l.e.srv.observeStarts(t.Context())
		if got := l.times(); got.ready.Valid || got.matching.Valid {
			t.Fatalf("unrelated runner supplied a time: %+v", got)
		}
	}
	l.groups(l.e.now()) // read in the same second as the send
	observe()
	l.e.advance(time.Minute)
	l.groups(l.e.now())
	l.exec(`INSERT INTO machine_power(machine_id,at,kind) VALUES(?,?,'off')`, l.id[0], sent+10)
	observe()
	l.exec(`DELETE FROM machine_power WHERE kind='off'`)
	l.exec(`INSERT INTO scaler_actions(at,machine_id,action,kind,stage,tries,called_at) VALUES(?,?,'stop','auto','sent',1,?)`, sent+5, l.id[0], sent+20)
	observe()
	l.exec(`DELETE FROM scaler_actions WHERE action='stop'`)
	l.e.advance(2 * time.Minute) // the last online list has aged out
	observe()
	l.groups(l.e.now())
	l.exec(`INSERT INTO machine_power(machine_id,at,kind) VALUES(?,?,'off')`, l.id[0], sent-1)
	observe() // no heartbeat yet to distinguish this runner from the previous boot
	l.e.advance(20 * time.Second)
	l.uptime = 10 * time.Second
	l.beat() // a later boot cannot vouch for this cached list
	observe()
}

func TestScalerTimingWriteFailure(t *testing.T) {
	l := waiting(t)
	l.one()
	l.exec(`CREATE TRIGGER no_timing BEFORE UPDATE OF called_at ON scaler_actions BEGIN SELECT RAISE(ABORT,'no timing'); END`)
	l.minute()
	l.on(0)
	l.minute()
	l.wantSent("start 1")
	if got := l.auto()[0]; got.Ended != "on" || got.Tries != 1 || got.Error != "" || l.times().sent.Valid {
		t.Fatalf("observation changed the action: %+v", got)
	}
}

func TestScalerTimingSlowWrite(t *testing.T) {
	l := waiting(t)
	l.one()
	l.e.srv.scaler.written = func() { l.e.advance(6 * time.Second) }
	l.minute()
	l.wantSent()
	if l.times().sent.Valid {
		t.Fatal("recorded a call before any was made")
	}
	l.e.srv.scaler.written = nil
	l.minute()
	l.wantSent("start 1")
	if got := l.times(); got.sent.Int64 != l.e.now().Unix() || got.job.Int64 != 1 {
		t.Fatalf("missing first call after slow checks: %+v", got)
	}
}

func TestScalerTimingMissingFirstCall(t *testing.T) {
	l := waiting(t)
	l.one()
	l.az.set(func() { l.az.quiet = true })
	l.exec(`CREATE TRIGGER no_timing BEFORE UPDATE OF called_at ON scaler_actions BEGIN SELECT RAISE(ABORT,'no timing'); END`)
	l.minute()
	l.exec(`DROP TRIGGER no_timing`)
	l.minute()
	l.wantSent("start 1", "start 1")
	if l.times().sent.Valid {
		t.Fatal("used retry time for an unrecorded first call")
	}
}

func TestScalerTimingOff(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.set(func(s *api.ScalerSettings) { s.Mode = api.ScalerOff })
	l.on(0)
	l.e.advance(time.Minute)
	l.beat()
	l.groups(l.e.now())
	l.exec(`UPDATE github_runner_groups SET groups_json=json_set(groups_json,'$[0].Repos',NULL)`)
	l.look() // closeStarts in off mode, without verified repo access
	if x := l.times(); !x.ready.Valid || x.matching.Valid {
		t.Fatalf("without access: %+v", x)
	}
	l.e.advance(time.Minute)
	l.groups(l.e.now())
	if err := l.e.srv.recordQueueSample(t.Context(), l.e.now()); err != nil {
		t.Fatal(err)
	}
	if x := l.times(); x.matching.Int64 != l.e.now().Unix() {
		t.Fatalf("queue after start closed: %+v", x)
	}
}

func TestScalerTimingListEvidence(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.on(0)
	l.e.advance(time.Minute)
	l.labels[0] = nil
	l.groups(l.e.now())
	l.e.srv.observeStarts(t.Context())
	online := l.e.now().Unix()
	if x := l.times(); x.ready.Int64 != online || x.matching.Valid {
		t.Errorf("online without labels: %+v", x)
	}
	l.e.advance(10 * time.Second)
	l.labels[0] = sizeS
	l.groups(l.e.now())
	match := l.e.now().Unix()
	l.e.advance(10 * time.Second)
	l.freshTimingList("acme", 101, l.names[0])
	l.e.srv.observeStarts(t.Context())
	if x := l.times(); x.ready.Int64 != online || x.matching.Int64 != match {
		t.Fatalf("lost earlier list: %+v", x)
	}
}

func (l *liveFixture) freshTimingList(scope string, id int64, name string) {
	l.t.Helper()
	v := &sharedList{at: l.e.now(), done: make(chan struct{}), runners: []runnerNow{{id: id, name: name, online: true, labels: sizeS}}}
	close(v.done)
	s := &l.e.srv.scaler
	s.listsMu.Lock()
	s.lists[scope] = v
	s.listsMu.Unlock()
}

func TestScalerTimingIdentity(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.e.advance(time.Minute)
	check := func(reason string) {
		t.Helper()
		l.e.srv.observeStarts(t.Context())
		if x := l.times(); x.ready.Valid || x.matching.Valid {
			t.Fatalf("%s: %+v", reason, x)
		}
	}
	l.freshTimingList("acme", 101, "replacement")
	check("conflicting org name")
	l.exec(`UPDATE runners SET github_runner_id=NULL,name='shared'`)
	l.freshTimingList("acme", 105, "shared")
	check("two registrations claim a name")
	l.exec(`UPDATE runners SET github_runner_id=103 WHERE machine_id=?`, l.id[1])
	l.freshTimingList("acme", 103, "shared")
	check("registered id beats name")
	l.exec(`UPDATE runners SET scope='acme/web',github_runner_id=107 WHERE machine_id=?`, l.id[0])
	l.exec(`INSERT INTO gh_runners (repo,id,name,os,status,busy,labels_json,seen_at) VALUES('acme/web',108,'shared','Linux','online',0,'["self-hosted"]',?)`, l.e.now().Unix())
	l.freshTimingList("acme/web", 107, "replacement")
	check("conflicting repo name or id")
	l.exec(`UPDATE machines SET os='windows' WHERE id=?`, l.id[0])
	l.exec(`UPDATE runners SET scope='',name='service-a',identity_source='service',service_scope_hint='acme-web',github_runner_id=NULL,managed=0,last_seen_at=? WHERE machine_id=?`, l.e.now().Unix(), l.id[0])
	l.exec(`UPDATE gh_runners SET id=107,name='service-a'`)
	l.freshTimingList("acme/web", 107, "service-a")
	check("unresolved Windows service")
	l.exec(`UPDATE gh_runners SET os='Windows',status='offline'`)
	l.freshTimingList("acme/web", 108, "service-a")
	check("service replacement with same name")
	l.exec(`UPDATE gh_runners SET status='online'`)
	l.e.srv.observeStarts(t.Context())
	if x := l.times(); x.ready.Int64 != l.e.now().Unix() {
		t.Fatalf("repo row with its own observation time: %+v", x)
	}
}

func TestScalerTimingRefresh(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.set(func(s *api.ScalerSettings) { s.Mode = api.ScalerOff })
	l.exec(`UPDATE scaler_actions SET ended_at=confirmed_at,ended='on' WHERE action='start'`)
	srv := l.e.srv
	l.hub(func() {
		l.gh.groups = func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/runners") {
				testJSON(t, w, map[string]any{"total_count": 1, "runners": []any{map[string]any{"id": 101, "name": l.names[0], "os": "linux", "status": "online", "busy": false}}})
			} else {
				testJSON(t, w, map[string]any{"total_count": 1, "runner_groups": []any{map[string]any{"id": 7, "name": "ci", "inherited": false}}})
			}
		}
	})
	cred, _, err := srv.scalerCredential(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	client, err := srv.newGitHubClient(cred, func(int) {})
	if err != nil {
		t.Fatal(err)
	}
	l.e.advance(6 * time.Minute)
	srv.refreshRunnerGroups(t.Context(), client, cred, []string{"acme/web"}, 3*time.Minute)
	if got := l.times(); got.ready.Int64 != l.e.now().Unix() || got.matching.Valid {
		t.Fatalf("fresh groups with scaling off: %+v", got)
	}
}

func TestScalerTimingAzureReads(t *testing.T) {
	for _, path := range []string{"retry", "post-error", "lost-confirmation"} {
		t.Run(path, func(t *testing.T) {
			l := waiting(t)
			l.one()
			l.az.set(func() { l.az.quiet = true })
			l.minute()
			open, err := l.e.st.OpenScalerActions(t.Context(), l.e.now())
			if err != nil || len(open) != 1 {
				t.Fatalf("open: %d, %v", len(open), err)
			}
			row := open[0]
			l.az.power(0, vmRunning)
			l.e.advance(time.Minute)
			s := l.e.srv
			switch path {
			case "retry":
				s.sendAction(t.Context(), &row, l.e.now())
			case "post-error":
				s.actionFailed(t.Context(), row, &azureError{Code: azureForbidden, Definite: true})
			case "lost-confirmation":
				l.exec(`UPDATE scaler_actions SET stage='confirmed',confirmed_at=?,ended='on',ended_at=? WHERE id=?`, l.e.now().Unix()-1, l.e.now().Unix()-1, row.ID)
				s.followAction(t.Context(), row)
			}
			l.wantSent("start 1")
			if got := l.times(); got.running.Int64 != l.e.now().Unix() {
				t.Fatalf("lost running read: %+v", got)
			}
		})
	}
}

func TestScalerTimingExpiredAccess(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.e.advance(24 * time.Hour)
	l.freshTimingList("acme", 101, l.names[0])
	l.e.srv.observeStarts(t.Context())
	if x := l.times(); x.ready.Int64 != l.e.now().Unix() || x.matching.Valid {
		t.Fatalf("fresh list but expired group access: %+v", x)
	}
}

func TestScalerTimingAccessChange(t *testing.T) {
	for _, online := range []bool{false, true} {
		l := waiting(t)
		l.one()
		l.minute()
		l.e.advance(30 * time.Second)
		l.groups(l.e.now())
		l.exec(`UPDATE github_runner_groups SET groups_json=json_set(groups_json,'$[0].Repos',NULL)`)
		l.freshTimingList("acme", 101, l.names[0])
		l.e.srv.observeStarts(t.Context())
		first := l.e.now().Unix()
		if x := l.times(); x.ready.Int64 != first || x.matching.Valid {
			t.Fatalf("without access: %+v", x)
		}
		l.e.advance(500 * time.Millisecond)
		if online {
			l.e.advance(30 * time.Second)
			l.on(0)
		}
		l.groups(l.e.now())
		l.e.srv.observeStarts(t.Context())
		x := l.times()
		if x.ready.Int64 != first || x.matching.Valid != online || online && x.matching.Int64 != l.e.now().Unix() {
			t.Errorf("access granted with online=%t: %+v", online, x)
		}
	}
}

func TestScalerTimingServiceClaim(t *testing.T) {
	for _, list := range []string{"fast", "group"} {
		l := waiting(t)
		l.one()
		l.minute()
		l.e.advance(time.Minute)
		l.exec(`UPDATE runners SET github_runner_id=NULL`)
		l.exec(`UPDATE machines SET os='windows' WHERE id=?`, l.id[1])
		l.exec(`UPDATE runners SET scope='',name=?,identity_source='service',service_scope_hint='acme',managed=0,last_seen_at=? WHERE machine_id=?`, l.names[0], l.e.now().Unix(), l.id[1])
		if list == "fast" {
			l.freshTimingList("acme", 101, l.names[0])
		} else {
			l.on(0)
			l.groups(l.e.now())
		}
		l.e.srv.observeStarts(t.Context())
		if x := l.times(); x.ready.Valid || x.matching.Valid {
			t.Errorf("%s list assigned a shared name: %+v", list, x)
		}
	}
}

func TestScalerTimingDelayedPublication(t *testing.T) {
	l := waiting(t)
	l.one()
	l.minute()
	l.e.advance(30 * time.Second)
	earlier := l.e.now()
	l.e.advance(20 * time.Second)
	l.freshTimingList("acme", 101, l.names[0])
	l.e.srv.observeStarts(t.Context())
	if x := l.times(); x.matching.Int64 != l.e.now().Unix() {
		t.Fatalf("fast list did not match: %+v", x)
	}
	l.on(0)
	l.groups(earlier)
	l.e.srv.observeStarts(t.Context())
	if x := l.times(); x.ready.Int64 != earlier.Unix() || x.matching.Int64 != earlier.Unix() {
		t.Fatalf("missed earlier group observation: %+v", x)
	}
}
