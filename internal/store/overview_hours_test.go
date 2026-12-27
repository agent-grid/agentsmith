package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestOverviewHourMigration(t *testing.T) {
	all := migrations
	migrations = all[:37]
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	e := hoursEnv{t, old}
	e.exec(`INSERT INTO machines (id,display_name,token_hash,created_at) VALUES ('m_1','build-1','x',1)`)
	e.exec(`INSERT INTO machine_hours VALUES ('m_1',?,120,40)`, costH0)
	e.exec(`INSERT INTO queue_samples (t,repo,waiting,idle_cant_take) VALUES (?,'',3,0)`, costH0)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var on, waiting, archived int
		err = s.DB.QueryRow(`SELECT (SELECT on_s FROM machine_hours), (SELECT waiting FROM queue_samples),
			(SELECT count(*) FROM runner_hours) + (SELECT count(*) FROM runner_hour_cursors) + (SELECT count(*) FROM queue_hours)`).Scan(&on, &waiting, &archived)
		if err != nil || on != 120 || waiting != 3 || archived != 0 {
			t.Fatalf("upgrade: on %d waiting %d archive %d (%v)", on, waiting, archived, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOverviewHourJanitor(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	ctx, h := t.Context(), Time(costH0)
	on, busy := 4, 1
	// A late sample before the first, and a duplicate on the boundary.
	for _, offset := range []int{20, 13, 20} {
		now := h.Add(SampleRetention)
		sample := api.Sample{T: h.Add(time.Duration(offset) * time.Second), RunnersOnline: &on, RunnersBusy: &busy}
		if _, err := e.ApplyHeartbeat(ctx, "m_build-1", now, api.Heartbeat{SentAt: now, Host: api.Host{Hostname: "build-1"}, Samples: []api.Sample{sample}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, read := range []struct{ offset, waiting int }{{13, 9}, {13, 2}, {20, 3}} {
		if err := e.AddQueueSample(ctx, QueueSample{T: h.Add(time.Duration(read.offset) * time.Second), Waiting: read.waiting}, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		cutoff, deleted, seconds int64
		waiting                  int
	}{
		{20, 1, 10, 2}, {20, 0, 10, 2}, {21, 1, 17, 3}, {3600, 0, 17, 3},
	} {
		got, err := e.Janitor(ctx, Time(costH0+step.cutoff).Add(SampleRetention))
		if err != nil || got.Samples != step.deleted || got.QueueSamples != step.deleted {
			t.Fatalf("at %d: %+v (%v)", step.cutoff, got, err)
		}
		r, err := e.RunnerHours(ctx, h, h.Add(time.Hour))
		if err != nil || len(r) != 1 || r[0].Seconds != step.seconds || r[0].Online != on || r[0].Busy != busy {
			t.Fatalf("at %d: runners %+v (%v)", step.cutoff, r, err)
		}
		q, err := e.QueueHours(ctx, h, h.Add(time.Hour))
		if err != nil || len(q) != 1 || q[0].Waiting != step.waiting {
			t.Fatalf("at %d: queue %+v (%v)", step.cutoff, q, err)
		}
	}
}

func TestOverviewHourRetry(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	h := Time(costH0)
	now := h.Add(SampleRetention + time.Hour)
	e.exec(`INSERT INTO samples (machine_id,t,cpu_pct,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
		VALUES ('m_build-1',?,0,0,0,0,0,2,1)`, costH0)
	e.exec(`INSERT INTO queue_samples (t,repo,waiting,idle_cant_take) VALUES (?,'',2,0)`, costH0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.Janitor(ctx, now); err == nil {
		t.Fatal("cancelled cleanup succeeded")
	}
	// Interrupt the transaction after writes, then repeat with the first
	// batch committed. Neither interruption may lose or double a reading.
	for _, test := range []struct {
		table     string
		committed int64
	}{{"samples", 0}, {"queue_samples", 1}} {
		e.exec(`CREATE TRIGGER fail_cleanup BEFORE DELETE ON ` + test.table + ` BEGIN SELECT RAISE(ABORT,'stop'); END`)
		res, err := e.Janitor(t.Context(), now)
		if err == nil || res.Samples != test.committed || res.QueueSamples != 0 {
			t.Fatalf("failed delete on %s: %+v (%v)", test.table, res, err)
		}
		var raw, archived int64
		err = e.DB.QueryRow(`SELECT (SELECT count(*) FROM samples)+(SELECT count(*) FROM queue_samples),
			(SELECT count(*) FROM runner_hours)+(SELECT count(*) FROM queue_hours)`).Scan(&raw, &archived)
		if err != nil || raw != 2-test.committed || archived != test.committed {
			t.Fatalf("after failure on %s: raw %d archived %d (%v)", test.table, raw, archived, err)
		}
		e.exec(`DROP TRIGGER fail_cleanup`)
	}
	res, err := e.Janitor(t.Context(), now)
	if err != nil || res.Samples != 0 || res.QueueSamples != 1 {
		t.Fatalf("retry: %+v (%v)", res, err)
	}
	r, err := e.RunnerHours(t.Context(), h, h.Add(time.Hour))
	if err != nil || len(r) != 1 || r[0].Seconds != 10 {
		t.Fatalf("retry: runners %+v (%v)", r, err)
	}
}

func TestOverviewHourRetention(t *testing.T) {
	e := newHoursEnv(t, "build-1")
	h := Time(costH0)
	for _, offset := range []int64{-7200, 0, 23 * 3600} {
		e.exec(`INSERT INTO samples (machine_id,t,cpu_pct,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
			VALUES ('m_build-1',?,0,0,0,0,0,1,0)`, costH0+offset)
		e.exec(`INSERT INTO queue_samples (t,repo,waiting,idle_cant_take) VALUES (?,'',1,0)`, costH0+offset)
	}
	// The oldest raw readings are already too old even for the archive.
	for _, step := range []struct {
		after                   time.Duration
		deleted, hours, cursors int
	}{
		{time.Minute, 3, 2, 1}, {time.Hour, 0, 1, 1}, {24 * time.Hour, 0, 0, 0},
	} {
		res, err := e.Janitor(t.Context(), h.Add(OverviewRetention+step.after))
		if err != nil || int(res.Samples) != step.deleted || int(res.QueueSamples) != step.deleted {
			t.Fatalf("at %s: %+v (%v)", step.after, res, err)
		}
		var r, q, c int
		err = e.DB.QueryRow(`SELECT (SELECT count(*) FROM runner_hours), (SELECT count(*) FROM queue_hours),
			(SELECT count(*) FROM runner_hour_cursors)`).Scan(&r, &q, &c)
		if err != nil || r != step.hours || q != step.hours || c != step.cursors {
			t.Fatalf("after %s: runners %d queue %d cursors %d (%v)", step.after, r, q, c, err)
		}
	}
}
