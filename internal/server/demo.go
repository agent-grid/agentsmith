package server

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

func (s *Server) seedDemo(ctx context.Context) error {
	if err := s.Store.SeedJobDemo(ctx, s.Now()); err != nil {
		return err
	}
	if err := s.Store.SeedDemoAgents(ctx, s.Now(), demoAgentVersions(s.buildVersion())); err != nil {
		return err
	}
	return s.Store.SeedDemoDrain(ctx, s.Now())
}

// demoAgentVersions derives, from the server's build version, the agent
// versions the demo fleet shows: current, behind, an unordered dev build,
// and ahead (that one is also refused as agent_too_new).
func demoAgentVersions(server string) store.DemoAgents {
	out := store.DemoAgents{Current: server, Unknown: "a1b2c3d", Ahead: "v99.0.0"}
	m := demoVersionRE.FindStringSubmatch(server)
	if m == nil {
		return out
	}
	n := [3]int{}
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}
	out.Ahead = fmt.Sprintf("v%d.%d.0", n[0], n[1]+1)
	switch {
	case n[2] > 0:
		out.Behind = fmt.Sprintf("v%d.%d.%d", n[0], n[1], n[2]-1)
	case n[1] > 0:
		out.Behind = fmt.Sprintf("v%d.%d.0", n[0], n[1]-1)
	case n[0] > 0:
		out.Behind = fmt.Sprintf("v%d.0.0", n[0]-1)
	}
	return out
}

var demoVersionRE = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)`)

func (s *Server) keepDemoAlive(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Store.RefreshJobDemo(ctx, s.Now()); err != nil && ctx.Err() == nil {
				s.Log.Warn("could not refresh demo samples")
			}
			if err := s.Store.RefreshDemoDrain(ctx); err != nil && ctx.Err() == nil {
				s.Log.Warn("could not refresh the demo drain")
			}
		}
	}
}
