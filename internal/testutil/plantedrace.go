package testutil

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const plantedRaceEnv = "AGENTSMITH_TEST_PLANTED_RACE"

// RequireRaceReported runs TestPlantedRace of the calling package in a child
// process and fails t unless the race detector reports it. It catches build
// flags that leave the package out of race instrumentation.
func RequireRaceReported(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPlantedRace$", "-test.count=1")
	cmd.Env = append(os.Environ(), plantedRaceEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "WARNING: DATA RACE") {
		t.Fatalf("the race detector missed a race in this package; is it built without race instrumentation? err=%v\n%s", err, out)
	}
}

// SkipUnlessPlanted skips TestPlantedRace outside RequireRaceReported's child.
func SkipUnlessPlanted(t *testing.T) {
	t.Helper()
	if os.Getenv(plantedRaceEnv) == "" {
		t.Skip("run by RequireRaceReported")
	}
}

// HandOverThroughSyncMap hands a value from one goroutine to another through a
// sync.Map, which is safe. The race detector reports it when the test binary
// holds an uninstrumented copy of the map's code.
func HandOverThroughSyncMap(t *testing.T) {
	t.Helper()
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
