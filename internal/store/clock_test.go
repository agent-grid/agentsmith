package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A heartbeat stored while ForgetReadsAhead waits for the write lock is not
// from the future, however long that takes.
func TestForgetReadsAheadTakesItsTimeWithTheLock(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mu sync.Mutex
	now, asked := time.Unix(1_800_000_000, 0), make(chan struct{}, 10)
	s.Clock = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		asked <- struct{}{}
		return now
	}
	if _, err := s.DB.Exec(`INSERT INTO machines (id, display_name, hostname, os, arch, cpu_model, cores, mem_total, kernel, uptime_s, agent_version, created_at, last_seen_at)
		VALUES ('m_a', 'build-1', 'build-1', 'linux', 'amd64', '', 1, 1, '', 1, '', 1, ?)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.BeginTx(t.Context(), nil) // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { defer close(done); done <- s.ForgetReadsAhead(t.Context()) }()
	// Also when a check stops the test: it gets the lock and ends before the store closes.
	defer func() { _ = tx.Rollback(); <-done }()
	select {
	case <-asked: // too early
	case <-time.After(300 * time.Millisecond):
	}
	mu.Lock()
	now = now.Add(6 * time.Second)
	seen := now.Unix()
	mu.Unlock()
	if _, err := tx.Exec(`UPDATE machines SET last_seen_at = ?`, seen); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got int64
	if err := s.DB.QueryRow(`SELECT last_seen_at FROM machines`).Scan(&got); err != nil || got != seen {
		t.Fatalf("last seen %d s off, %v", got-seen, err)
	}
}
