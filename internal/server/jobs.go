package server

// Jobs half of the server (issue #2). This file is a stub: the jobs builder
// replaces it. Signatures of the seam functions are fixed in server.go.

import (
	"context"
	"errors"
	"time"
)

type jobsState struct{}

func (s *Server) initJobs() error {
	s.jobs = &jobsState{}
	return nil
}

func (s *Server) startJobs(ctx context.Context) {}

func (s *Server) mintRegistrationToken(ctx context.Context, repo string) (string, time.Time, error) {
	return "", time.Time{}, errors.New("registration tokens are not available yet")
}

func (s *Server) onRunnersChanged(ctx context.Context, machineID string) {}

func (s *Server) onSettingsChanged(ctx context.Context) {}

func (s *Server) seedDemo(ctx context.Context) error { return nil }
