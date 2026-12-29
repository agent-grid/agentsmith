package store

import (
	"slices"
	"testing"
	"time"
)

func TestRunnerHours(t *testing.T) {
	e := newHoursEnv(t, "build-1", "build-2")
	const a, b = "m_build-1", "m_build-2"
	h := Time(costH0)
	sample := func(machine string, at int64, online, busy any) {
		t.Helper()
		e.exec(`INSERT INTO samples (machine_id, t, cpu_pct, mem_used, swap_used, disk_total, disk_used, runners_online, runners_busy)
			VALUES (?, ?, 0, 0, 0, 0, 0, ?, ?)`, machine, costH0+at, online, busy)
	}
	archive := func(machine string, from, to int64) {
		t.Helper()
		tx, err := e.DB.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := archiveRunnerHours(t.Context(), tx, machine, costH0+from, costH0+to); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(from, to time.Time, want ...RunnerHour) {
		t.Helper()
		got, err := e.RunnerHours(t.Context(), from, to)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("[%v, %v): got %+v, want %+v", from, to, got, want)
		}
	}

	sample(a, -1, 9, 9) // outside the archive
	sample(a, 0, 2, 1)
	sample(a, 7, nil, 1)
	sample(a, 12, 2, nil)
	sample(a, 18, 2, 1)
	sample(a, 21, 2, 1)
	sample(a, 23, 2, 0)
	sample(a, 3598, 0, 0)
	sample(a, 3600, 1, 1)
	sample(a, 7200, 9, 9) // outside the archive
	sample(b, 10, 4, 3)
	sample(b, 26, 1, 0)
	sample(b, 35, 4, 4)
	e.exec(`INSERT INTO drains (machine_id, rev, requested_at, until, ended_at) VALUES
		(?, 1, ?, 'undrain', ?), (?, 2, ?, 'undrain', ?),
		(?, 1, ?, 'undrain', ?), (?, 2, ?, 'undrain', NULL)`,
		a, costH0+2, costH0+8, a, costH0+6, costH0+11,
		b, costH0, costH0+10, b, costH0+26)

	archive(a, 0, 18)
	archive(b, 0, 11) // fully drained, but sets b's cursor
	check(h, h.Add(time.Hour), RunnerHour{h, a, 2, 1, 10})
	archive(a, 18, 21) // 18 s less the union [2, 11), before this batch
	archive(a, 0, 1)   // an older sample must not rewind the cursor
	archive(a, 21, 7200)
	archive(b, 11, 7200)

	zero := RunnerHour{h, a, 0, 0, 30} // capped gap
	idle := RunnerHour{h, a, 2, 0, 2}
	busy := RunnerHour{h, a, 2, 1, 10 + 9 + 3}
	other := RunnerHour{h, b, 1, 0, 16}
	next := RunnerHour{h.Add(time.Hour), a, 1, 1, 2}
	check(h, h.Add(3*time.Hour), zero, idle, busy, other, next)
	check(h.Add(time.Nanosecond), h.Add(2*time.Hour), next)
	if err := e.RevokeMachine(t.Context(), b, h.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(h, h.Add(2*time.Hour-time.Nanosecond), zero, idle, busy)
}
