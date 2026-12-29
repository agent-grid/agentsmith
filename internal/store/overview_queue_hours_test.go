package store

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestQueueHours(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	const hour = 1_800_000_000
	const web, api, docs = "acme/web", "acme/api", "acme/docs"
	wait := func(n int, age int64) QueueSample {
		return QueueSample{Waiting: n, OldestWaitS: &age}
	}
	put := func(sec int64, fleet QueueSample, idle int, parts map[string]QueueSample) {
		t.Helper()
		fleet.T, fleet.IdleCantTake = Time(hour+sec), idle
		fleet.BurstWanted, fleet.BurstUnserved = new(2), 1
		if err := s.AddQueueSample(ctx, fleet, parts); err != nil {
			t.Fatal(err)
		}
	}
	put(0, wait(50, 500), 50, nil)                                      // outside the archived interval
	put(60, wait(12, 100), 1, map[string]QueueSample{web: wait(6, 20)}) // also unwatched jobs
	put(300, wait(2, 90), 9, map[string]QueueSample{web: wait(2, 90)})
	put(600, wait(7, 15), 3, map[string]QueueSample{api: wait(7, 15)})
	put(900, wait(2, 99), 4, map[string]QueueSample{web: wait(1, 40), api: wait(1, 99)})
	put(1800, wait(8, 20), 5, map[string]QueueSample{web: wait(4, 20), api: wait(4, 1)})
	put(2100, wait(8, 25), 6, map[string]QueueSample{web: wait(4, 25), api: wait(4, 5)})
	put(3599, wait(9, 0), 7, map[string]QueueSample{docs: wait(9, 0)})
	put(7200, QueueSample{}, 0, nil) // measured zero after a gap

	archive := func(from, to int64) {
		t.Helper()
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := archiveQueueHour(ctx, tx, hour+from, hour+to); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	check := func(from, to time.Time, want []QueueSample, repos ...string) {
		t.Helper()
		got, err := s.QueueHours(ctx, from, to, repos...)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("repos %v: got %+v (%v), want %+v", repos, got, err, want)
		}
	}
	start, end := Time(hour), Time(hour+10800)
	archive(60, 1800)
	check(start, end, []QueueSample{{T: start, Waiting: 7, OldestWaitS: new(int64(99)), IdleCantTake: 9}}, web, api)
	archive(1800, 3600)
	archive(3600, 7200)
	archive(7200, 10800)

	// Compare every selection with the raw simultaneous sums. Web and API
	// together peak at 8, even though their separate peaks are 6 and 7.
	zero := QueueSample{T: Time(hour + 7200)}
	for _, repos := range [][]string{nil, {web}, {api}, {docs}, {web, api}, {web, docs}, {api, docs},
		{web, api, docs}, {"ACME/Web", "ACME/WEB", api}, {"acme/other"}} {
		raw, err := s.QueueSamples(ctx, Time(hour+60), Time(hour+3599), repos...)
		if err != nil || len(raw) != 7 {
			t.Fatalf("raw samples: %d (%v)", len(raw), err)
		}
		peak := QueueSample{T: start}
		for _, q := range raw {
			peak.Waiting = max(peak.Waiting, q.Waiting)
			peak.IdleCantTake = max(peak.IdleCantTake, q.IdleCantTake)
			if q.OldestWaitS != nil && (peak.OldestWaitS == nil || *q.OldestWaitS > *peak.OldestWaitS) {
				peak.OldestWaitS = q.OldestWaitS
			}
		}
		check(start, end, []QueueSample{peak, zero}, repos...)
	}
	check(start.Add(time.Nanosecond), end, []QueueSample{zero})
	check(start.Add(time.Nanosecond), end.Add(-time.Nanosecond), nil)

	var data []byte
	if err := s.DB.QueryRowContext(ctx, `SELECT projects FROM queue_hours WHERE hour = ?`, hour).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var p queueProjects
	if err := json.Unmarshal(data, &p); err != nil || len(p.Counts) != 4 {
		t.Fatalf("want four distinct nondominated counts, got %s (%v)", data, err)
	}
}
