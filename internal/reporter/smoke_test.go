package reporter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

// Exercise the reporter command dispatcher, wire format and on-disk state.
// Only the peer, operator, clock and machine observations are synthetic.
const (
	smokeOrigin    = "https://example.com"
	smokeCode      = "TESTCODEABCD"
	smokeMatch     = "123456"
	smokeWorkspace = "Example team"
	smokeMarker    = "TEST_PRIVATE_RESPONSE"
)

var (
	smokeWorkspaceID = strings.Repeat("a", 32)
	smokeDeviceID    = strings.Repeat("b", 32)
	smokeTicket      = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("T"), 32))
	smokeToken       = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte("D"), 32))
)

type smokeState struct {
	now, lastSeen                 time.Time
	starts, polls, confirms       int
	attempts, accepted, conflicts int
	proofHash, proof              string
	cpu                           float64
	revoked                       bool
}

func (s smokeState) online() bool {
	return !s.lastSeen.IsZero() && s.now.Sub(s.lastSeen) <= 120*time.Second
}

type smokeCloud struct {
	t             *testing.T
	mode, outcome string
	workspaceID   string
	mu            sync.Mutex
	state         smokeState
}

func (s *smokeCloud) snapshot() smokeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *smokeCloud) advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.now = s.state.now.Add(d)
}

func smokeDecode(r *http.Request, dst any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

func (s *smokeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	status, reply := s.respond(r)
	if status == http.StatusBadRequest {
		s.t.Error("unexpected request, payload, credentials or command order")
	}
	if status != http.StatusOK {
		// An untrusted peer's error body must never reach the operator.
		reply = map[string]string{"error": smokeMarker}
	}
	w.WriteHeader(status)
	if json.NewEncoder(w).Encode(reply) != nil {
		s.t.Error("could not send synthetic response")
	}
}

// respond runs under mu. Accept only the report protocol, including the
// proof binding. Keep credentials out of diagnostics even on a mismatch.
func (s *smokeCloud) respond(r *http.Request) (int, any) {
	st := &s.state
	if r.Method != http.MethodPost || r.TLS == nil || r.Host != "example.com" ||
		r.RequestURI != r.URL.Path || r.Header.Get("Content-Type") != "application/json" ||
		len(r.Header.Values("Authorization")) > 1 || r.Header.Get("Cookie") != "" {
		return http.StatusBadRequest, nil
	}
	auth := r.Header.Get("Authorization")
	switch r.URL.Path {
	case "/report/v1/start":
		var req api.ReportStart
		st.starts++
		if st.starts != 1 || auth != "" || !smokeDecode(r, &req) ||
			req.Alias != "build-1" || req.Mode != s.mode ||
			req.OS != runtime.GOOS || req.Arch != runtime.GOARCH {
			return http.StatusBadRequest, nil
		}
		st.proofHash = req.ProofHash
		return http.StatusOK, api.ReportStartResponse{
			Code: smokeCode, Match: smokeMatch, ExpiresAt: st.now.Add(10 * time.Minute).Unix(),
		}

	case "/report/v1/poll":
		var req api.ReportPoll
		proof, ok := strings.CutPrefix(auth, "Bearer ")
		digest := sha256.Sum256([]byte(proof))
		raw, err := base64.RawURLEncoding.Strict().DecodeString(proof)
		st.polls++
		if !ok || err != nil || len(raw) != 32 || hex.EncodeToString(digest[:]) != st.proofHash ||
			!smokeDecode(r, &req) || req.Code != smokeCode || st.polls > 2 {
			return http.StatusBadRequest, nil
		}
		st.proof = proof
		if st.polls == 1 {
			return http.StatusOK, api.ReportPollResponse{State: "pending"}
		}
		switch s.outcome {
		case "denied":
			return http.StatusOK, api.ReportPollResponse{State: "denied"}
		case "expired":
			return http.StatusGone, nil
		}
		return http.StatusOK, api.ReportPollResponse{
			State: "approved", Workspace: smokeWorkspace, WorkspaceID: s.workspaceID, Ticket: smokeTicket,
		}

	case "/report/v1/confirm":
		var req api.ReportConfirm
		st.confirms++
		if st.confirms != 1 || st.polls != 2 || auth != "Bearer "+st.proof ||
			!smokeDecode(r, &req) || req.Ticket != smokeTicket {
			return http.StatusBadRequest, nil
		}
		if s.outcome == "replayed" {
			return http.StatusUnauthorized, nil // ticket already consumed
		}
		if s.outcome != "approved" {
			return http.StatusBadRequest, nil
		}
		return http.StatusOK, api.ReportConfirmResponse{DeviceID: smokeDeviceID, Token: smokeToken}

	case "/report/v1/heartbeat":
		var h api.ReportHeartbeat
		st.attempts++
		if st.confirms != 1 || s.outcome != "approved" || auth != "Bearer "+smokeToken ||
			!smokeDecode(r, &h) || !s.validObservation(h) {
			return http.StatusBadRequest, nil
		}
		if st.revoked {
			return http.StatusUnauthorized, nil
		}
		if h.SentAt <= st.lastSeen.Unix() {
			st.conflicts++
			return http.StatusConflict, nil
		}
		st.accepted++
		st.lastSeen = st.now
		return http.StatusOK, struct{}{}
	}
	return http.StatusBadRequest, nil
}

func (s *smokeCloud) validObservation(h api.ReportHeartbeat) bool {
	if h.SentAt != s.state.now.Unix() || h.CPUPct == nil || *h.CPUPct != s.state.cpu ||
		h.MemPct == nil || *h.MemPct != 50 || h.DiskPct != nil {
		return false
	}
	if s.mode == "personal" {
		return h.Discovery == "unknown" && h.Runners == nil
	}
	return h.Discovery == "known" && len(h.Runners) == 1 &&
		h.Runners[0] == (api.ReportRunner{Repo: "acme/web", ID: 42, Busy: true})
}

type smokeHarness struct {
	*smokeCloud
	client          *http.Client
	base, root, dir string
}

func newSmokeHarness(t *testing.T, mode, outcome string) *smokeHarness {
	t.Helper()
	base, err := filepath.Abs(t.TempDir())
	if err != nil || (runtime.GOOS != "windows" && os.Chmod(base, 0700) != nil) {
		t.Fatal("cannot prepare private temporary directory")
	}
	root := filepath.Join(base, "selected-runner")
	if os.Mkdir(root, 0700) != nil {
		t.Fatal("cannot create synthetic runner directory")
	}
	cloud := &smokeCloud{t: t, mode: mode, outcome: outcome, workspaceID: smokeWorkspaceID}
	if outcome == "wrong-workspace" {
		// Same display name, different immutable identity.
		cloud.workspaceID = strings.Repeat("c", 32)
	}
	cloud.state.now = time.Unix(1800000000, 0).UTC()
	cloud.state.cpu = 12.5
	server := httptest.NewUnstartedServer(cloud)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	// The httptest certificate covers example.com. Dial only the numeric
	// listener address, without a resolver, environment proxy or fallback.
	client := server.Client()
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "example.com:443" {
			t.Error("unexpected connection target")
			return nil, errors.New("unexpected connection target")
		}
		return new(net.Dialer).DialContext(ctx, network, server.Listener.Addr().String())
	}
	return &smokeHarness{cloud, client, base, root, filepath.Join(base, "state")}
}

// Read is called by the CLI's confirmation goroutine. Decide from the exact
// identity visible at the time of input, before any ticket exchange.
type smokeOperator struct {
	cloud *smokeCloud
	out   *bytes.Buffer
	asked bool
}

func (op *smokeOperator) Read(p []byte) (int, error) {
	st := op.cloud.snapshot()
	if op.asked || st.polls != 2 || st.confirms != 0 ||
		!strings.Contains(op.out.String(), smokeWorkspace) ||
		!strings.Contains(op.out.String(), op.cloud.workspaceID) {
		op.cloud.t.Error("expected a single prompt with workspace name and ID before confirmation")
		return 0, io.EOF
	}
	op.asked = true
	if !strings.Contains(op.out.String(), smokeWorkspaceID) {
		return copy(p, "no\n"), io.EOF
	}
	return copy(p, "yes\n"), io.EOF
}

// Start a fresh dispatcher for each command. The only state that survives
// a reporter restart is what the production store wrote to disk.
func (h *smokeHarness) execute(ticks int, args ...string) (string, error) {
	h.t.Helper()
	var out bytes.Buffer
	op := &smokeOperator{cloud: h.smokeCloud, out: &out}
	c := newCLI()
	c.dir, c.client, c.in, c.out = h.dir, h.client, op, &out
	c.now = func() time.Time { return h.snapshot().now }
	before := h.snapshot()
	waits := 0
	c.wait = func(ctx context.Context, d time.Duration) error {
		waits++
		if d <= 0 {
			h.t.Error("unexpected delay or retry loop")
			return context.Canceled
		}
		switch args[0] {
		case "pair":
			if waits > 2 {
				h.t.Error("unexpected retry after a terminal pairing response")
				return context.Canceled
			}
			if !strings.Contains(out.String(), smokeCode) || !strings.Contains(out.String(), smokeMatch) {
				h.t.Error("missing pairing code or match before polling")
			}
			if h.outcome == "expired-locally" && waits == 2 {
				h.advance(10 * time.Minute)
			}
		case "run":
			if ticks == 0 || before.revoked {
				h.t.Error("unpaired or revoked reporter entered a retry loop")
				return context.Canceled
			}
			if waits >= ticks {
				return context.Canceled
			}
		default:
			h.t.Error("unexpected wait in local command")
			return context.Canceled
		}
		h.advance(d)
		return ctx.Err()
	}
	c.metrics = func(context.Context, string) (*float64, *float64, *float64) {
		if args[0] != "run" {
			h.t.Error("unexpected sampling outside report run")
		}
		cpu, mem := h.snapshot().cpu, 50.0
		return &cpu, &mem, nil
	}
	c.processes = func(context.Context) ([]runner.Process, error) {
		if args[0] != "run" || h.mode != "ci" {
			h.t.Error("unexpected process discovery")
		}
		return []runner.Process{
			{PID: 123, Root: h.root},
			{PID: 124, PPID: 123, Root: h.root, Worker: true},
			{PID: 125, Root: filepath.Join(h.base, "unselected-runner")},
		}, nil
	}
	ctx, cancel := context.WithTimeout(h.t.Context(), 15*time.Second)
	defer cancel()
	err := c.execute(ctx, args)
	if ctx.Err() != nil {
		h.t.Fatal("reporter command timed out")
	}
	st := h.snapshot()
	prompt := st.polls > before.polls && st.polls == 2 && h.outcome != "denied" && h.outcome != "expired"
	if op.asked != prompt {
		h.t.Fatal("unexpected local confirmation behavior")
	}
	if (args[0] == "status" || args[0] == "forget") && st != before {
		h.t.Fatal("local command contacted Cloud")
	}
	text := out.String()
	if err != nil {
		text += err.Error()
	}
	for _, private := range []string{st.proof, st.proofHash, smokeTicket, smokeToken, smokeMarker, h.base,
		"selected-runner", "Authorization", "Bearer "} {
		if private != "" && strings.Contains(text, private) {
			h.t.Fatal("private data appeared in reporter output or error")
		}
	}
	if args[0] != "pair" && (strings.Contains(text, smokeCode) || strings.Contains(text, smokeMatch)) {
		h.t.Fatal("pairing details appeared outside pairing")
	}
	return out.String(), err
}

func (h *smokeHarness) pair() error {
	args := []string{"pair", "--origin", smokeOrigin, "--alias", "build-1", "--mode", h.mode}
	if h.mode == "ci" {
		args = append(args, "--runner", "acme/web:42="+h.root)
	}
	_, err := h.execute(0, args...)
	return err
}

func (h *smokeHarness) checkUnpaired() {
	h.t.Helper()
	if _, err := os.Lstat(filepath.Join(h.dir, credentialFile)); !errors.Is(err, os.ErrNotExist) {
		h.t.Fatal("unexpected credential file")
	}
	out, err := h.execute(0, "status")
	if err != nil || !strings.Contains(out, "Not paired") {
		h.t.Fatal("expected unpaired local status")
	}
	before := h.snapshot()
	if _, err := h.execute(0, "run"); !errors.Is(err, errUnpaired) || h.snapshot() != before {
		h.t.Fatal("unpaired reporter did not refuse to run")
	}
}

func (h *smokeHarness) checkIdentity() {
	h.t.Helper()
	out, err := h.execute(0, "status")
	if err != nil || !strings.Contains(out, smokeWorkspaceID) || !strings.Contains(out, smokeDeviceID) ||
		!strings.Contains(out, "build-1") || !strings.Contains(out, h.mode) {
		h.t.Fatal("unexpected persisted workspace, device, alias or mode")
	}
	st := h.snapshot()
	if st.starts != 1 || st.polls != 2 || st.confirms != 1 {
		h.t.Fatal("expected exactly one approved pairing and confirmation")
	}
}

func TestCloudSmokePairingRefusals(t *testing.T) {
	for _, tc := range []struct {
		outcome         string
		polls, confirms int
	}{
		{"denied", 2, 0},
		{"expired", 2, 0},
		{"expired-locally", 1, 0},
		{"replayed", 2, 1},
		{"wrong-workspace", 2, 0},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			h := newSmokeHarness(t, "personal", tc.outcome)
			err := h.pair()
			st := h.snapshot()
			if err == nil || st.starts != 1 || st.polls != tc.polls || st.confirms != tc.confirms || st.attempts != 0 {
				t.Fatal("pairing did not stop at the expected step")
			}
			switch tc.outcome {
			case "expired", "expired-locally":
				if !errors.Is(err, errExpired) {
					t.Fatal("expiry not recognized")
				}
			case "wrong-workspace":
				if !errors.Is(err, errDeclined) {
					t.Fatal("local rejection not recognized")
				}
			}
			h.checkUnpaired()
		})
	}
}

func TestCloudSmokeLifecycle(t *testing.T) {
	for _, mode := range []string{"personal", "ci"} {
		t.Run(mode, func(t *testing.T) {
			h := newSmokeHarness(t, mode, "approved")
			if h.pair() != nil {
				t.Fatal("pairing failed")
			}
			if h.pair() == nil {
				t.Fatal("pairing overwrote an existing identity")
			}
			h.checkIdentity()
			if h.snapshot().online() {
				t.Fatal("paired device already online before first heartbeat")
			}

			// End the foreground run at a wait boundary without advancing
			// the clock beyond its final accepted heartbeat.
			_, err := h.execute(3, "run")
			first := h.snapshot()
			if err != nil || first.attempts != 3 || first.accepted != 3 || !first.online() {
				t.Fatal("expected three advancing heartbeats")
			}

			// A new dispatcher in the same second sends a duplicate. The
			// peer returns 409. Recovery requires resampling after backoff.
			out, err := h.execute(2, "run")
			retry := h.snapshot()
			if err != nil || retry.conflicts != 1 || retry.accepted != 4 || !retry.lastSeen.After(first.lastSeen) ||
				!strings.Contains(out, "paused") || !strings.Contains(out, "resumed") {
				t.Fatal("failed to recover from a replayed heartbeat")
			}

			// Change the reading during the gap to catch a queued or cached
			// sample being sent in place of a new observation on restart.
			h.advance(121 * time.Second)
			h.mu.Lock()
			h.state.cpu = 37.5
			h.mu.Unlock()
			stale := h.snapshot()
			if stale.online() || stale.lastSeen != retry.lastSeen {
				t.Fatal("missing reports did not become stale")
			}
			h.checkIdentity()
			_, err = h.execute(1, "run")
			recovered := h.snapshot()
			if err != nil || !recovered.online() || recovered.accepted != 5 || recovered.lastSeen != stale.now {
				t.Fatal("restart did not send a fresh heartbeat immediately")
			}
			h.checkIdentity()

			h.advance(time.Minute)
			h.mu.Lock()
			h.state.revoked = true
			h.mu.Unlock()
			_, err = h.execute(0, "run")
			end := h.snapshot()
			if !errors.Is(err, errRevoked) || end.attempts != recovered.attempts+1 ||
				end.accepted != recovered.accepted || end.lastSeen != recovered.lastSeen {
				t.Fatal("revocation did not stop reporting on the first rejection")
			}
			if _, err := h.execute(0, "forget"); err != nil {
				t.Fatal("could not forget local state")
			}
			h.checkUnpaired()
		})
	}
}
