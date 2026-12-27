//go:build !windows

package server

import (
	"database/sql"
	"testing"
	"time"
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
	l.restart()
	l.hub(func() { l.labels[0] = sizeS })
	l.minute()
	matched := l.e.now().Unix()
	l.minute()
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
		p, err := l.e.srv.waitingPicture(t.Context(), l.e.now())
		if err != nil {
			t.Fatal(err)
		}
		l.e.srv.observeStarts(t.Context(), p)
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
	l.exec(`INSERT INTO machine_power(machine_id,at,kind) VALUES(?,?,'boot'),(?,?,'boot')`, l.id[0], sent+1, l.id[0], sent+20)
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
