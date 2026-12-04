package store

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// JobSamples reads machine by machine (issue #189): exactly the rows and
// order of the one join it replaced, null runner counts and revoked
// machines included.
func TestJobSamplesSameAsJoin(t *testing.T) {
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	for _, m := range []struct {
		id, os  string
		revoked any
	}{{"m_b", "linux", nil}, {"m_a", "darwin", nil}, {"m_c", "linux", 5}} {
		if _, err := st.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, os, created_at, revoked_at) VALUES (?, ?, ?, ?, 1, ?)`,
			m.id, m.id, "hash-"+m.id, m.os, m.revoked); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"m_a", "m_b", "m_c"} {
		for i := range 50 {
			var online, busy any = i % 4, i % 3
			if i%7 == 0 {
				online = nil
			}
			if i%11 == 0 {
				busy = nil
			}
			if _, err := st.DB.Exec(`INSERT INTO samples(machine_id,t,cpu_pct,load1,load5,load15,mem_used,swap_used,disk_total,disk_used,runners_online,runners_busy)
				VALUES (?,?,?,0,0,0,0,0,0,0,?,?)`, id, 1000+i*10, float64(i), online, busy); err != nil {
				t.Fatal(err)
			}
		}
	}
	old := func(from, to time.Time) []JobSample {
		rows, err := st.DB.Query(`SELECT m.id,m.os,s.t,s.cpu_pct,s.runners_online,s.runners_busy
			FROM machines m JOIN samples s ON m.id=s.machine_id
			WHERE m.revoked_at IS NULL AND s.t BETWEEN ? AND ? ORDER BY m.id,s.t`, from.Unix(), to.Unix())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []JobSample
		for rows.Next() {
			var sm JobSample
			var tt int64
			if err := rows.Scan(&sm.MachineID, &sm.OS, &tt, &sm.CPU, &sm.Online, &sm.Busy); err != nil {
				t.Fatal(err)
			}
			sm.T = Time(tt)
			out = append(out, sm)
		}
		return out
	}
	for _, w := range [][2]int64{{0, 5000}, {1100, 1300}, {1305, 1309}, {1495, 1490}} {
		from, to := Time(w[0]), Time(w[1])
		got, err := st.JobSamples(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		if want := old(from, to); !reflect.DeepEqual(got, want) {
			t.Fatalf("window %v: %d samples, want %d (or they differ)", w, len(got), len(want))
		}
	}
}
