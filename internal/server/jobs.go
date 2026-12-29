package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// jobsState is what the poll loop keeps between its cycles. replyQueueFixture (in
// the tests) copies it field by field: add a new field there too.
type jobsState struct {
	wake       chan struct{}
	retry      syncRetry
	githubBase string
	cycles     int
	// queueStart is when the last fast queue read began, or the poll loop. A
	// full sync does not move it. Zero: no poll loop. Only pollLoop's goroutine
	// uses it.
	queueStart time.Time
	// queueBy: the next fast read comes no later, whatever the interval: at the
	// end of GitHub's pause, or at once after the server's start. Zero: at the
	// interval. As queueStart.
	queueBy time.Time
	// queueNext is the repository whose list the next fast read asks for
	// first, and queueFailed the runs whose jobs GitHub failed to give in the
	// last one: they go last. Only pollLoop's goroutine uses them.
	queueNext    string
	queueFailed  map[int64]bool
	queueEarly   map[int64]int // the attempt of each run without jobs that was asked for again (readEarly; poll loop only)
	budgetMu     sync.Mutex
	wait         func(context.Context, time.Duration) // before a queue read asks again for jobs that are still to come
	groupsTried  map[string]time.Time                 // by owner: a read of its runner groups that brought no answer (poll loop only)
	requestLimit int                                  // tests only: overrides hourlyLimit when set
	// etags caches conditional GitHub reads across cycles (SPEC.md §3.1).
	etags *github.ETagCache
}

func (s *Server) initJobs() error {
	s.jobs = &jobsState{wake: make(chan struct{}, 1), etags: github.NewETagCache(etagCacheBytes), wait: func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}}
	s.mux.HandleFunc("GET /api/ui/jobs", s.requireSession(s.listJobs))
	s.mux.HandleFunc("GET /api/ui/jobs/{id}", s.requireSession(s.jobDetail))
	s.mux.HandleFunc("GET /api/ui/job-usage", s.requireSession(s.jobUsage))
	s.mux.HandleFunc("GET /api/ui/overview", s.requireSession(s.overview))
	s.mux.HandleFunc("GET /api/ui/repos", s.requireSession(s.repos))
	s.mux.HandleFunc("GET /api/ui/benchmarks", s.requireSession(s.benchmarks))
	s.mux.HandleFunc("GET /api/ui/capacity", s.requireSession(s.capacity))
	return s.Store.NormalizeJobRepos(context.Background())
}

func (s *Server) startJobs(ctx context.Context) {
	if s.Cfg.Demo {
		s.goBackground(func() { s.keepDemoAlive(ctx) })
		return
	}
	if s.Cfg.Dev {
		// A dev server never spends the shared GitHub request budget.
		s.Log.Info("GitHub polling is off in --dev")
		return
	}
	if s.tokens != nil {
		s.goBackground(func() { s.tokenLoop(ctx) })
	}
	s.goBackground(func() { s.pollLoop(ctx) })
}

// mintRegistrationToken mints with the provision PAT. Without an app
// connection it falls back to the poll PAT (the PAT-only setup); once an app
// connection exists, only the provision PAT may mint. The app token is never
// used, and a denial is never retried with another credential.
func (s *Server) mintRegistrationToken(ctx context.Context, repo string) (string, time.Time, error) {
	token, found, err := s.Store.GetSecret(ctx, store.SecretGitHubProvisionToken)
	if err != nil {
		return "", time.Time{}, err
	}
	if !found || token == "" {
		_, appFound, err := s.loadAppCredential(ctx)
		if err != nil {
			return "", time.Time{}, err
		}
		if appFound {
			return "", time.Time{}, errors.New("runner registration needs the provision token when GitHub is connected as an app")
		}
		token, _, err = s.Store.GetSecret(ctx, store.SecretGitHubToken)
		if err != nil {
			return "", time.Time{}, err
		}
	}
	if token == "" {
		return "", time.Time{}, errors.New("no GitHub token is configured for runner registration")
	}
	return s.mintWith(ctx, token, repo)
}

// mintWith mints a registration token for a watched repo with token.
func (s *Server) mintWith(ctx context.Context, token, repo string) (string, time.Time, error) {
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	if !store.JobWatched(settings.WatchedRepos, repo) {
		return "", time.Time{}, errors.New("runner repository must be on the watch list")
	}
	client, err := github.New(s.jobs.githubBase, token, api.Version)
	if err != nil {
		return "", time.Time{}, err
	}
	// Minting is not paused by the poller's budget, only by GitHub's limits.
	s.configureGitHubBudget(client, budgetKey(token), nil, 0, nil)
	reg, err := client.Registration(ctx, strings.ToLower(repo))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("mint runner registration token: %w", err)
	}
	return reg.Token, reg.Expires.UTC(), nil
}

func (s *Server) onRunnersChanged(ctx context.Context, machineID string) {
	if err := s.Store.RetryAttribution(ctx, machineID, s.Now()); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not retry job attribution")
	}
}

// credentialChanged drops the conditional-read cache when the poll token is
// replaced or removed (SPEC.md §3.1). The poller also clears it whenever its
// budget key changes, which covers a token saved through the CLI.
func (s *Server) credentialChanged(secretKey string) {
	if secretKey == store.SecretGitHubToken {
		s.jobs.etags.Clear()
	}
}

func (s *Server) onSettingsChanged(ctx context.Context) {
	select {
	case s.jobs.wake <- struct{}{}:
	default:
	}
}
