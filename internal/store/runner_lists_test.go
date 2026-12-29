package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// listFixture is a machine, and a heartbeat with its one runner that arrives
// at a second and was sent at another.
func listFixture(t *testing.T) (s *Store, at func(int) time.Time, beat func(received, sent int, busy bool) error) {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	at = func(n int) time.Time { return time.Unix(1_800_000_000+int64(n), 0) }
	s.Clock = func() time.Time { return at(0) }
	if _, err := s.DB.Exec(`INSERT INTO machines (id, display_name, os, token_hash, created_at) VALUES ('m_a', 'build-1', 'linux', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	return s, at, func(received, sent int, busy bool) error {
		_, err := s.ApplyHeartbeat(t.Context(), "m_a", at(received), api.Heartbeat{SentAt: at(sent), Host: api.Host{OS: "linux"}, RunnersOK: true,
			Runners: []api.RunnerState{{RootHash: "000000000001", Name: "build-1-a", Listener: true, Busy: busy}}})
		return err
	}
}

// A heartbeat received before the last one but stored after it can bring the
// newer list. It isn't current, and has its own time.
func TestRunnerListReceivedEarlier(t *testing.T) {
	s, at, beat := listFixture(t)
	if err := beat(4, 1, false); err != nil {
		t.Fatal(err)
	}
	if err := beat(2, 2, true); err != nil {
		t.Fatal(err)
	}
	list, runners, err := s.RunnerList(t.Context(), "m_a", at(5))
	if err != nil {
		t.Fatal(err)
	}
	if list.Current || list.AsOf == nil || !list.AsOf.Equal(at(2)) || len(runners) != 1 || !runners[0].Busy {
		t.Errorf("%+v %+v", list, runners)
	}
}

// The time and the runners are of the same list, whatever comes in meanwhile.
func TestRunnerListIsOneRead(t *testing.T) {
	s, at, beat := listFixture(t)
	if err := beat(0, 0, false); err != nil {
		t.Fatal(err)
	}
	s.Clock = func() time.Time { return at(10_000) }
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for n := 1; ; n++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := beat(n, n, n%2 == 1); err != nil {
				done <- err
				return
			}
		}
	}()
	changed := 0
	var last time.Time
	for changed < 10 {
		if len(done) > 0 { // the writer failed
			break
		}
		list, runners, err := s.RunnerList(t.Context(), "m_a", at(10_000))
		if err != nil {
			t.Fatal(err)
		}
		if len(runners) != 1 || list.AsOf == nil || !list.AsOf.Equal(runners[0].LastSeenAt) || runners[0].Busy != (list.AsOf.Unix()%2 == 1) {
			t.Errorf("%+v with %+v", list.AsOf, runners)
			break
		}
		if !list.AsOf.Equal(last) {
			changed, last = changed+1, *list.AsOf
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Reports from before the server's clock was set back are forgotten, each time
// by itself: an idle one of a runner that was busy last finishes no job.
func TestForgottenRunnerReports(t *testing.T) {
	s, at, beat := listFixture(t)
	now := 0
	s.Clock = func() time.Time { return at(now) }
	step := func(n int, busy bool) {
		t.Helper()
		now = n
		if err := beat(n, 0, busy); err != nil {
			t.Fatal(err)
		}
	}
	forget := func(n int) {
		t.Helper()
		now = n
		if err := s.ForgetReadsAhead(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	step(3590, false)
	forget(0)
	if quiet, err := s.RunnerIdleSince(t.Context(), at(0)); err != nil || len(quiet) != 1 {
		t.Errorf("it was idle last: %v, %v", quiet, err)
	}
	runners, err := s.ListRunners(t.Context(), "m_a")
	if err != nil || len(runners) != 1 {
		t.Fatalf("%v, %v", runners, err)
	}
	if b, err := json.Marshal(runners[0]); err != nil || strings.Contains(string(b), "last_seen_at") {
		t.Errorf("a time that was forgotten: %s, %v", b, err)
	}

	if _, err := s.DB.Exec(`INSERT INTO jobs (id, run_id, repo, name, status, created_at, started_at, runner_name, ran_on, machine_id)
		VALUES (1, 1, 'acme/web', 'build', 'in_progress', ?1, ?1, 'build-1-a', 'fleet', 'm_a')`, at(5).Unix()); err != nil {
		t.Fatal(err)
	}
	finished := func() (at *int64) {
		t.Helper()
		if err := s.DB.QueryRow(`SELECT ` + probablyFinishedAt(s.Clock()) + ` FROM jobs j`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	step(3590, false)
	step(3600, true)
	if finished() == nil {
		t.Error("idle after the job began, and not finished")
	}
	step(10, true) // before the times are forgotten
	forget(12)
	step(20, true)
	if f := finished(); f != nil {
		t.Errorf("probably finished at %d", *f-at(0).Unix())
	}
}

// A time that isn't ahead stays when only the other one is.
func TestForgottenReportKeepsTheOther(t *testing.T) {
	s, at, beat := listFixture(t)
	s.Clock = func() time.Time { return at(100) }
	if err := beat(90, 0, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ seen, idle, wantSeen, wantIdle int }{
		{95, 3600, 95, 0},
		{3600, 80, 0, 80},
		{95, 80, 95, 80},
	} {
		unix := func(n int) int64 {
			if n == 0 {
				return 0
			}
			return at(n).Unix()
		}
		if _, err := s.DB.Exec(`UPDATE runners SET last_seen_at = ?, idle_at = ?`, unix(c.seen), unix(c.idle)); err != nil {
			t.Fatal(err)
		}
		if err := s.ForgetReadsAhead(t.Context()); err != nil {
			t.Fatal(err)
		}
		var seen, idle int64
		if err := s.DB.QueryRow(`SELECT last_seen_at, idle_at FROM runners`).Scan(&seen, &idle); err != nil || seen != unix(c.wantSeen) || idle != unix(c.wantIdle) {
			t.Errorf("seen %d, idle %d: %d and %d, %v", c.seen, c.idle, seen-at(0).Unix(), idle-at(0).Unix(), err)
		}
	}
}
