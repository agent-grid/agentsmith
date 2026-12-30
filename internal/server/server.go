// Package server is the dashboard server (SPEC.md §3–§6).
//
// File ownership, so the two halves of the server can be built in parallel
// without colliding:
//
//	server.go, httpx.go   shared and frozen (ask the lead for changes)
//	fleet.go, auth*.go, agentapi*.go, static*.go, settings*.go, cli*.go,
//	middleware*.go        the fleet half (issue #1)
//	jobs.go, jobs_*.go, poller*.go, analytics handlers, demo*.go
//	                      the jobs half (issue #2)
//
// The two halves meet only at the seams declared in this file.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/store"
)

// Config is the server's runtime configuration (server.json plus flags).
type Config struct {
	DataDir   string `json:"-"`
	Listen    string `json:"listen"`     // host:port
	PublicURL string `json:"public_url"` // what browsers and agents use; no trailing slash
	// PlainHTTPOK records the admin's explicit statement that plain HTTP to
	// PublicURL is acceptable (set by `server init --tailscale` or
	// `--insecure-http`). Without it, and without TLS, a non-loopback server
	// refuses to create join tokens.
	PlainHTTPOK bool   `json:"plain_http_ok,omitempty"`
	TLSCert     string `json:"tls_cert,omitempty"`
	TLSKey      string `json:"tls_key,omitempty"`
	Demo        bool   `json:"-"` // in-memory database with seeded fake data, loopback only
	// GitHubAppClientID and GitHubAppSlug override the built-in shared app
	// (SPEC.md §4.1, "Bring your own app"). Set together or not at all.
	GitHubAppClientID string `json:"github_app_client_id,omitempty"`
	GitHubAppSlug     string `json:"github_app_slug,omitempty"`
	// GitHubTokenCommand (argv, no shell) or GitHubTokenURL gives the server
	// installation tokens of the operator's own GitHub App to poll with
	// (SPEC.md §4.1.1). Only here, never through the dashboard: the command runs
	// as the server. Neither holds a secret; the URL's credential is in the
	// secrets table.
	GitHubTokenCommand []string `json:"github_token_command,omitempty"`
	GitHubTokenURL     string   `json:"github_token_url,omitempty"`
	// ReleaseWorkflows are names of workflows whose jobs are release jobs,
	// beside those that releaseJob knows by their labels or name (SPEC.md §3.11).
	ReleaseWorkflows []string `json:"release_workflows,omitempty"`
	// Dev is `server run --dev` (SPEC.md §8, "Development"): loopback only,
	// one-time sign-in link, no GitHub polling, its own session cookie, live
	// reload. DevUI, with Dev only, serves the UI from that directory.
	// Neither is ever stored in server.json.
	Dev           bool   `json:"-"`
	DevUI         string `json:"-"`
	DevSignInFile string `json:"-"` // --dev-signin-file: where the sign-in link goes
}

// Server holds everything a request handler needs.
type Server struct {
	Cfg   Config
	Store *store.Store
	// proof caches the label sets of the jobs machines ran (runnerproof.go).
	proof labelProof
	Log   *slog.Logger
	Now   func() time.Time // injectable clock for tests
	// Zone is where days and months of costs begin and the daily limit starts
	// again: the time zone of the computer this runs on (SPEC.md §3.9).
	Zone *time.Location

	mux *routeMux

	fleet *fleetState // owned by the fleet half (fleet.go)
	dist  *distState  // what /dl offers (dist.go)
	jobs  *jobsState  // owned by the jobs half (jobs.go)
	gh    *ghState    // Connect GitHub (github_*.go)
	// tokens is the GitHub App token source (token_source.go); nil without one.
	tokens *tokenSource
	dev    *devUI      // development mode (devui.go); nil in production
	mcp    *mcpState   // the MCP endpoint (mcp.go)
	prov   *provState  // run a repo on the fleet (provision.go)
	burst  *burstState // on-demand VMs (burst_loop.go)
	scaler scalerState // start and stop of existing machines (scaler.go)
	alarms alarmState  // the channel for alarms (alarms.go)

	joinLimit *joinLimiter // /join/<code> and asc_ enrolls (join.go)
	premints  premintStore // registration tokens minted with a one-time runner token (premint.go)

	bg sync.WaitGroup // background loops launched by Start; see Wait

	// started is when this server process started: a heartbeat silence that
	// began before it was not seen by this server (SPEC.md §3.4).
	started time.Time

	// loginVerified, when set, runs after a login's password check and before
	// its session insert. Tests use it to interleave a password reset.
	loginVerified func()
}

// New wires routes. It starts nothing; call Start for background work.
func New(cfg Config, st *store.Store, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{Cfg: cfg, Store: st, Log: log, Now: time.Now, Zone: time.Local, mux: newRouteMux(), started: time.Now(), joinLimit: newJoinLimiter(), tokens: newTokenSource(cfg)}
	if st != nil {
		st.Clock = func() time.Time { return s.Now() }
		st.GitHubUsable = s.githubUsable
		st.ReleaseJob = s.releaseJob
	}
	if err := s.initFleet(); err != nil {
		return nil, err
	}
	if err := s.initJobs(); err != nil {
		return nil, err
	}
	s.initGitHubApp()
	s.initMCP()
	s.initProvision()
	s.initProvisionMatches()
	s.initRouting()
	s.initBurst()
	s.initScaler()
	s.initAlarms()
	return s, nil
}

// Handler returns the root handler with the common middleware applied.
func (s *Server) Handler() http.Handler {
	return s.wrap(s.mux)
}

// Start launches background loops (janitor, GitHub poller, demo refresh).
// They stop when ctx is cancelled; call Wait after cancelling and before
// closing the store, so no loop touches the database after it is closed.
func (s *Server) Start(ctx context.Context) {
	s.gh.setBase(ctx)
	s.healBuiltInCandidate(ctx)
	s.startFleet(ctx)
	s.startJobs(ctx)
	s.startProvision(ctx)
	s.startBurst(ctx)
	s.startScaler(ctx)
	s.startAlarms(ctx)
}

// Wait blocks until every loop launched by Start has returned. Cancel the
// context passed to Start first.
func (s *Server) Wait() { s.bg.Wait() }

// goBackground runs f in a goroutine that Wait waits for. Both halves launch
// their background loops through it.
func (s *Server) goBackground(f func()) { s.bg.Go(f) }

// ---------------------------------------------------------------------------
// Seams between the two halves. Each is implemented in the owning half's
// file; the other half only calls it.
//
// Implemented by the fleet half (fleet.go and friends):
//
//	func (s *Server) initFleet() error                 // registers its routes on s.mux
//	func (s *Server) startFleet(ctx context.Context)   // janitor etc., launched via s.goBackground
//	func (s *Server) wrap(h http.Handler) http.Handler // security headers, recover, body limits
//	func (s *Server) requireSession(next http.HandlerFunc) http.HandlerFunc
//	    // 401 {error:{code:"unauthorized"}} without a valid session; also
//	    // enforces the Origin and Content-Type rules on state-changing methods.
//
// Implemented by the jobs half (jobs.go and friends):
//
//	func (s *Server) initJobs() error                 // registers overview/jobs/repos/benchmarks/capacity
//	func (s *Server) startJobs(ctx context.Context)   // GitHub poller, launched via s.goBackground
//	func (s *Server) mintRegistrationToken(ctx context.Context, repo string) (token string, expiresAt time.Time, err error)
//	    // used by enrollment when a join token carries a runner spec
//	func (s *Server) onRunnersChanged(ctx context.Context, machineID string)
//	    // called after a heartbeat changed a machine's runner set: retry job attribution
//	func (s *Server) onSettingsChanged(ctx context.Context)
//	    // called after settings or the GitHub token changed: wake the poller
//	func (s *Server) seedDemo(ctx context.Context) error
//	    // fills an empty database with fake machines, samples, runs and jobs
//
// Both halves read settings through s.Store.Settings and the GitHub token
// through s.Store.GetSecret(ctx, store.SecretGitHubToken). The jobs half may
// read (never write) the machines, runners and samples tables with its own
// queries in store/jobs_*.go; "online" always means store.OnlineAfter.
