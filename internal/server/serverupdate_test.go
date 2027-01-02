package server

import (
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/serverupdate"
)

// The updater's check understands what this server really answers.
func TestUpdaterSeesThisServer(t *testing.T) {
	e := newTestEnv(t)
	look, err := serverupdate.HTTPServer(nil).Look(t.Context(), e.ts.URL)
	if err != nil || look != (serverupdate.Look{Healthy: true, Version: api.Version, Page: true}) {
		t.Errorf("%+v, %v", look, err)
	}
}
