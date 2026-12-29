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
	idle := func(what string, want bool) {
		t.Helper()
		var stops bool // what the last check before a stop asks (recheckStop)
		if err := s.DB.QueryRow(`SELECT COALESCE(idle_at = last_seen_at, 0) FROM runners`).Scan(&stops); err != nil || stops != want {
			t.Errorf("%s: idle for a stop %v, %v", what, stops, err)
		}
		if quiet, err := s.RunnerIdleSince(t.Context(), s.Clock()); err != nil || len(quiet) == 1 != want {
			t.Errorf("%s: idle since %v, %v", what, quiet, err)
		}
		reports, _, err := s.RunnerReports(t.Context())
		if err != nil || len(reports) != 1 || reports[0].Idle != want {
			t.Errorf("%s: reports %+v, %v", what, reports, err)
		}
	}
	step(3590, false)
	idle("idle", true)
	forget(0)
	idle("idle last, forgotten", true)
	step(3590, false)
	step(3600, true)
	forget(0)
	idle("busy last, both forgotten", false)
	// Not busy, and not proven idle either: a job may run that nobody sees.
	step(20, false)
	step(3590, false)
	now = 3600
	if _, err := s.ApplyHeartbeat(t.Context(), "m_a", at(now), api.Heartbeat{SentAt: at(0), Host: api.Host{OS: "linux"}, RunnersOK: true,
		Runners: []api.RunnerState{{RootHash: "000000000001", Name: "build-1-a", Listener: true, Exposed: []string{api.ExposedUnknown}}}}); err != nil {
		t.Fatal(err)
	}
	idle("not proven idle", false)
	forget(30)
	idle("not proven idle, both forgotten", false)
	step(40, false)
	idle("idle again", true)
	if quiet, err := s.RunnerIdleSince(t.Context(), at(40)); err != nil || !quiet[[2]string{"m_a", "000000000001"}].Equal(at(40)) {
		t.Errorf("idle since %v, want 40, %v", quiet, err)
	}
	step(1000, false)
	step(2000, true)
	forget(1500) // set back twice: first only the last report is ahead
	forget(500)
	idle("busy last, forgotten one after the other", false)
	step(3590, false)
	forget(0)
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
	const unknown = -1
	for _, c := range []struct{ seen, idle, wantSeen, wantIdle int }{
		{95, 3600, 95, unknown},
		{3600, 80, 0, 80},
		{95, 80, 95, 80},
		{3600, 3590, 0, unknown},
		{3600, 3600, 0, 0},
	} {
		unix := func(n int) int64 {
			if n == unknown {
				return unknown
			}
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
		if err := s.DB.QueryRow(`SELECT last_seen_at, COALESCE(idle_at, -1) FROM runners`).Scan(&seen, &idle); err != nil || seen != unix(c.wantSeen) || idle != unix(c.wantIdle) {
			t.Errorf("seen %d, idle %d: %d and %d, %v", c.seen, c.idle, seen-at(0).Unix(), idle-at(0).Unix(), err)
		}
	}
}

// The server rewrites every sent_at of an agent whose clock is far ahead. Its lists
// must still place runners: only a usable list after a rewritten one waits.
func TestFarAheadListsStillPlace(t *testing.T) {
	s, at, _ := listFixture(t)
	for _, c := range []struct {
		now     int
		clamped bool
		current bool
	}{
		{10, true, true},
		{20, true, true},
		{30, false, false}, // the clock was put right
		{40, false, true},
	} {
		s.Clock = func() time.Time { return at(c.now) }
		sent := at(c.now)
		hc := HeartbeatContext{AgentSentAt: sent, SentClamped: c.clamped}
		if c.clamped {
			hc.AgentSentAt, sent = sent.Add(time.Hour), sent.Add(SampleMaxFuture)
		} else {
			sent = sent.Add(SampleMaxFuture - time.Second) // just usable
			hc.AgentSentAt = sent
		}
		if _, err := s.ApplyHeartbeatWith(t.Context(), "m_a", at(c.now), hc, api.Heartbeat{SentAt: sent, Host: api.Host{OS: "linux"}, RunnersOK: true,
			Runners: []api.RunnerState{{RootHash: "000000000001", Name: "build-1-a", Listener: true}}}); err != nil {
			t.Fatal(err)
		}
		want := int64(0)
		if c.current {
			want = at(c.now).Unix()
		}
		runners, err := s.AllRunners(t.Context())
		if err != nil || len(runners) != 1 || runners[0].SnapshotAt != want {
			t.Errorf("at %d: %+v, want a list of %d, %v", c.now, runners, want, err)
		}
	}
}

// The clock is set back twice, and between them no report proves the runner idle: a
// job may have run that nobody saw. Its old idle time is over then.
func TestIdleForgottenTwice(t *testing.T) {
	for name, unproven := range map[string]api.RunnerState{
		"can't be seen for sure": {Listener: true, Exposed: []string{api.ExposedUnknown}},
		"no listener":            {},
	} {
		t.Run(name, func(t *testing.T) {
			s, at, _ := listFixture(t)
			now := 0
			s.Clock = func() time.Time { return at(now) }
			beat := func(n int, r api.RunnerState) {
				t.Helper()
				now, r.RootHash, r.Name = n, "000000000001", "build-1-a"
				if _, err := s.ApplyHeartbeat(t.Context(), "m_a", at(n), api.Heartbeat{SentAt: at(0), Host: api.Host{OS: "linux", UptimeS: uint64(n + 10_000)},
					RunnersOK: true, Runners: []api.RunnerState{r}}); err != nil {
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
			since := func(what string, want int, idle bool) {
				t.Helper()
				quiet, err := s.RunnerIdleSince(t.Context(), at(now))
				if got, ok := quiet[[2]string{"m_a", "000000000001"}]; err != nil || ok != idle || ok && !got.Equal(at(want)) {
					t.Errorf("%s: idle since %v, want %d (%v), %v", what, quiet, want, idle, err)
				}
			}
			proven := api.RunnerState{Listener: true}
			beat(-1000, proven)
			beat(3600, proven)
			forget(1800)
			since("set back once", -1000, true)
			beat(1810, unproven)
			since("not proven idle", 0, false)
			forget(0)
			since("set back twice", 0, false)
			beat(10, proven)
			since("idle again", 10, true)
		})
	}
}
