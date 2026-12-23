//go:build race

package store

import (
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// The race lanes leave the SQLite packages out of race instrumentation
// (scripts/test-go-race.sh). A race in our code, around database calls
// included, must still be reported with the lane's own build flags.
func TestRaceDetectorCoversOurCode(t *testing.T) { testutil.RequireRaceReported(t) }

// A sync.Map hands a value from one goroutine to another safely. This fails with
// a false race report when the lanes leave out a package that uses sync.Map:
// the linker can then keep that package's uninstrumented copy of the map's code
// for the whole binary, which hides its synchronization from the detector.
func TestRaceDetectorSeesSyncMap(t *testing.T) {
	var shared sync.Map
	go func() {
		n := new(int)
		*n = 1
		shared.Store("n", n)
	}()
	for {
		if n, ok := shared.Load("n"); ok {
			if *n.(*int) != 1 {
				t.Fatal("wrong value")
			}
			return
		}
		runtime.Gosched()
	}
}

func TestPlantedRace(t *testing.T) {
	testutil.SkipUnlessPlanted(t)
	s, err := Open(filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Both writes come before any lock the database calls take, so nothing
	// orders them and every run is a race.
	n := 0
	done := make(chan error)
	go func() {
		n++
		_, err := s.DB.Exec("CREATE TABLE planted_a (x)")
		done <- err
	}()
	n++
	_, err = s.DB.Exec("CREATE TABLE planted_b (x)")
	if childErr := <-done; err != nil || childErr != nil {
		t.Fatal(err, childErr)
	}
	t.Log(n)
}
