package store

import (
	"path/filepath"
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
	for changed < 50 {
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
