package server

import (
	"context"
	"time"
)

func (s *Server) seedDemo(ctx context.Context) error {
	return s.Store.SeedJobDemo(ctx, s.Now())
}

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
		}
	}
}
