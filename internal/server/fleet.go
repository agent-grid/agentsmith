package server

// Fleet half of the server (issue #1). This file is a stub: the fleet
// builder replaces it. Signatures of the seam functions are fixed in
// server.go.

import (
	"context"
	"net/http"
)

type fleetState struct{}

func (s *Server) initFleet() error {
	s.fleet = &fleetState{}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	return nil
}

func (s *Server) startFleet(ctx context.Context) {}

func (s *Server) wrap(h http.Handler) http.Handler { return h }

// requireSession is a pass-through until the fleet half lands. Do not ship
// this stub.
func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc { return next }
