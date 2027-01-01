package store

import (
	"testing"
	"time"
)

func TestRecordedFrom(t *testing.T) {
	s := openTokens(t)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	day := func(n int) int64 { return now.Add(time.Duration(n) * -24 * time.Hour).Unix() }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	want := func(name string, runners, queue int64) {
		t.Helper()
		r, q, err := s.RecordedFrom(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		unix := func(v *time.Time) int64 {
			if v == nil {
				return 0
			}
			return v.Unix()
		}
		if unix(r) != runners || unix(q) != queue {
			t.Errorf("%s: %v, %v", name, r, q)
		}
	}
	sample := func(machine string, at int64, busy any) {
		t.Helper()
		exec(`INSERT INTO samples(machine_id,t,cpu_pct,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy) VALUES (?,?,0,0,0,0,0,?,?)`, machine, at, busy, busy)
	}
	want("fresh install", 0, 0)
	exec(`INSERT INTO machines(id,display_name,os,created_at) VALUES ('build-1','a','linux',0),('build-2','b','linux',0)`)
	exec(`UPDATE machines SET revoked_at = 1 WHERE id = 'build-2'`)
	sample("build-1", day(6), nil)
	want("a reading without counts", 0, 0)
	sample("build-1", day(5), 1)
	sample("build-2", day(7), 1)
	exec(`INSERT INTO queue_samples(t,waiting,idle_cant_take) VALUES (?,0,0)`, day(4))
	want("no archive", day(5), day(4))
	// The archive goes back further; revoked and aged-out rows don't count.
	exec(`INSERT INTO runner_hours(hour,machine_id,online,busy,seconds) VALUES (?1,'build-1',1,1,60),(?2,'build-1',1,1,60),(?3,'build-2',1,1,60)`, day(20), day(91), day(40))
	exec(`INSERT INTO queue_hours(hour,waiting,idle_cant_take,projects) VALUES (?1,0,0,'[]'),(?2,0,0,'[]')`, day(30), day(91))
	want("archive", day(20), day(30))
}
