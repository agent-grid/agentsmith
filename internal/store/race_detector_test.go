//go:build race

package store

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The race lanes leave the SQLite packages out of race instrumentation
// (scripts/test-go-race.sh). TestRaceDetectorCoversOurCode proves with the
// lane's own build flags that a race in our code, around database calls
// included, is still reported: it runs the planted race below in a child
// process and requires it to fail.
const plantedRaceEnv = "AGENTSMITH_TEST_PLANTED_RACE"

func TestRaceDetectorCoversOurCode(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestPlantedRace$", "-test.count=1")
	cmd.Env = append(os.Environ(), plantedRaceEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "WARNING: DATA RACE") {
		t.Fatalf("the race detector missed a race in this package; is it built without race instrumentation? err=%v\n%s", err, out)
	}
}

func TestPlantedRace(t *testing.T) {
	if os.Getenv(plantedRaceEnv) == "" {
		t.Skip("run by TestRaceDetectorCoversOurCode")
	}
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
