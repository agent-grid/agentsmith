//go:build race

package server

import (
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// The server race lanes must keep this package under race instrumentation.
func TestRaceDetectorCoversOurCode(t *testing.T) { testutil.RequireRaceReported(t) }

func TestPlantedRace(t *testing.T) {
	testutil.SkipUnlessPlanted(t)
	n := 0
	done := make(chan struct{})
	go func() { n++; close(done) }()
	n++
	<-done
	t.Log(n)
}
