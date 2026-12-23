package store

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
)

type usageFixture struct {
	t   *testing.T
	st  *Store
	now time.Time
	run int64
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	st, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &usageFixture{t: t, st: st, now: time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC), run: 500}
	if _, err := st.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, created_at, last_seen_at) VALUES ('m_1', 'build-1', 'hash-1', 1, 2)`); err != nil {
		t.Fatal(err)
	}
	f.beat(0) // the runner is known before its jobs
	return f
}

func (f *usageFixture) at(min float64) time.Time {
	return f.now.Add(time.Duration(min * float64(time.Minute)))
}

const usageRoot = "aaaaaaaaaaaa"

func usageRecord(seq int64, start, end time.Time) api.JobUsage {
	disk := uint64(4096)
	return api.JobUsage{Seq: seq, RootHash: usageRoot, Name: "build-1-a", StartedAt: start, EndedAt: end,
		UsageNumbers: api.UsageNumbers{CPUS: end.Sub(start).Seconds() * 2, PeakCores: 3, MemPeak: 100, MemAvg: 50, DiskWrittenBytes: &disk}}
}

// beat is a heartbeat of an agent whose clock is off by skew.
func (f *usageFixture) beat(skew time.Duration, recs ...api.JobUsage) int64 {
	f.t.Helper()
	for i := range recs {
		recs[i].StartedAt, recs[i].EndedAt = recs[i].StartedAt.Add(skew), recs[i].EndedAt.Add(skew)
	}
	res, err := f.st.ApplyHeartbeat(f.t.Context(), "m_1", f.now, api.Heartbeat{SentAt: f.now.Add(skew), RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: usageRoot, Name: "build-1-a", Scope: "acme/web", Listener: true}}, JobUsage: recs})
	if err != nil {
		f.t.Fatal(err)
	}
	return res.JobUsageRecorded
}

// job syncs one job on the runner from GitHub; a zero end is still running.
func (f *usageFixture) job(id int64, start, end time.Time) {
	f.t.Helper()
	f.run++
	job := github.Job{ID: id, Name: "test", Status: "in_progress", RunnerName: "build-1-a", Created: start, Started: &start}
	if !end.IsZero() {
		job.Status, job.Conclusion, job.Completed = "completed", "success", &end
	}
	run := github.Run{ID: f.run, Attempt: 1, Created: start, Updated: f.now, Status: job.Status}
	if err := f.st.UpsertPollRun(f.t.Context(), "acme/web", run); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.SavePollJobs(f.t.Context(), "acme/web", run, []github.Job{job}, f.now); err != nil {
		f.t.Fatal(err)
	}
}

// matched is job id by record start, in minutes from now; 0 for none.
func (f *usageFixture) matched(want map[float64]int64) {
	f.t.Helper()
	rows, err := f.st.DB.Query(`SELECT agent_started_ms, COALESCE(job_id, 0) FROM job_usage`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	got := map[float64]int64{}
	for rows.Next() {
		var ms, job int64
		if err := rows.Scan(&ms, &job); err != nil {
			f.t.Fatal(err)
		}
		got[time.UnixMilli(ms).Sub(f.now).Minutes()] = job
	}
	if len(got) != len(want) {
		f.t.Fatalf("records %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			f.t.Fatalf("records %v, want %v", got, want)
		}
	}
}

func TestJobUsageDedupe(t *testing.T) {
	f := newUsageFixture(t)
	f.job(1, f.at(-10), f.at(-5))
	rec := usageRecord(3, f.at(-10), f.at(-5))
	if got := f.beat(0, rec); got != 3 {
		t.Fatalf("recorded %d", got)
	}
	f.now = f.now.Add(7 * time.Second) // the reply was lost: sent again later
	rec.CPUS = 1
	if got := f.beat(0, rec, rec); got != 3 {
		t.Fatalf("a duplicate was not acknowledged: %d", got)
	}
	usage, err := f.st.JobUsage(t.Context(), []int64{1, 2})
	if err != nil || len(usage) != 1 || usage[1].CPUS != 600 || usage[1].AvgCores != 2 || *usage[1].DiskWrittenBytes != 4096 || usage[1].DiskReadBytes != nil || usage[1].SwapPeak != nil {
		t.Fatalf("%+v %v", usage, err)
	}
	if since, err := f.st.JobUsageSince(t.Context(), f.at(-11)); err != nil || len(since) != 1 {
		t.Fatalf("%+v %v", since, err)
	}
	if since, err := f.st.JobUsageSince(t.Context(), f.at(0)); err != nil || len(since) != 0 {
		t.Fatalf("%+v %v", since, err)
	}
}

func TestJobUsageLateMatch(t *testing.T) {
	f := newUsageFixture(t)
	f.beat(0, usageRecord(1, f.at(-10), f.at(-5)))
	f.matched(map[float64]int64{-10: 0})
	// Still running for GitHub: its end is not known yet.
	f.job(1, f.at(-10), time.Time{})
	f.matched(map[float64]int64{-10: 0})
	f.job(2, f.at(-9.9), f.at(-5.1))
	f.matched(map[float64]int64{-10: 2})
}

func TestJobUsageMostOverlap(t *testing.T) {
	f := newUsageFixture(t)
	// Its own job is not synced: its last seconds must not take the next one.
	f.job(2, f.at(-5.1), f.at(-2))
	f.beat(0, usageRecord(1, f.at(-10), f.at(-5)))
	f.matched(map[float64]int64{-10: 0})
	f.beat(0, usageRecord(2, f.at(-5), f.at(-1.9)))
	f.job(1, f.at(-10), f.at(-5.1))
	f.matched(map[float64]int64{-10: 1, -5: 2})
}

// A short job wholly inside the record's last tick is synced before the
// record's own: it must not take the record.
func TestJobUsageShortJobInTail(t *testing.T) {
	f := newUsageFixture(t)
	const s = 1.0 / 60
	f.beat(0, usageRecord(1, f.at(-10), f.at(-5+9*s)))
	f.job(2, f.at(-5+2*s), f.at(-5+7*s))
	f.matched(map[float64]int64{-10: 0})
	f.job(1, f.at(-10), f.at(-5))
	f.matched(map[float64]int64{-10: 1})
}

// Only the runner's own jobs, in its repo, count.
func TestJobUsageOtherRunner(t *testing.T) {
	f := newUsageFixture(t)
	f.job(1, f.at(-10), f.at(-5))
	other := usageRecord(1, f.at(-10), f.at(-5))
	other.Name = "build-1-b"
	f.beat(0, other)
	f.matched(map[float64]int64{-10: 0})
	if _, err := f.st.DB.Exec(`UPDATE job_usage SET runner_name = 'build-1-a'; UPDATE runners SET scope = 'acme/api'`); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RetryAttribution(t.Context(), "m_1", f.now); err != nil {
		t.Fatal(err)
	}
	f.matched(map[float64]int64{-10: 0})
	if _, err := f.st.DB.Exec(`UPDATE runners SET scope = 'acme/web'`); err != nil {
		t.Fatal(err)
	}
	if err := f.st.RetryAttribution(t.Context(), "m_1", f.now); err != nil {
		t.Fatal(err)
	}
	f.matched(map[float64]int64{-10: 1})
}

// An agent clock an hour ahead still matches; the key keeps its own time.
func TestJobUsageSkew(t *testing.T) {
	f := newUsageFixture(t)
	f.job(1, f.at(-10), f.at(-5))
	f.beat(time.Hour, usageRecord(1, f.at(-10), f.at(-5)))
	f.matched(map[float64]int64{50: 1})
	usage, _ := f.st.JobUsage(t.Context(), []int64{1})
	if !usage[1].StartedAt.Equal(f.at(-10)) {
		t.Fatalf("start %v", usage[1].StartedAt)
	}
}

func TestJobUsageUnmatchedPurge(t *testing.T) {
	f := newUsageFixture(t)
	f.job(1, f.at(-10), f.at(-5))
	f.beat(0, usageRecord(1, f.at(-10), f.at(-5)), usageRecord(2, f.at(-4), f.at(-2)))
	f.matched(map[float64]int64{-10: 1, -4: 0})
	for _, tc := range []struct {
		after   time.Duration
		deleted int64
	}{{JobUsageUnmatchedRetention - time.Hour, 0}, {JobUsageUnmatchedRetention + time.Minute, 1}, {90 * 24 * time.Hour, 0}} {
		res, err := f.st.Janitor(t.Context(), f.now.Add(tc.after))
		if err != nil || res.JobUsage != tc.deleted {
			t.Fatalf("after %v: %+v %v", tc.after, res, err)
		}
	}
	f.matched(map[float64]int64{-10: 1})
	// Too old, reversed or in the future: acknowledged, never stored.
	if got := f.beat(0, usageRecord(5, f.at(-60*24*8), f.at(-60*24*8+1)), usageRecord(6, f.at(-1), f.at(-2)), usageRecord(7, f.at(8), f.at(9))); got != 7 {
		t.Fatalf("recorded %d", got)
	}
	f.matched(map[float64]int64{-10: 1})
}
