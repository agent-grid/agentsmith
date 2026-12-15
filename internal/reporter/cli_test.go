package reporter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
)

type reportTransport func(*http.Request) (*http.Response, error)

func (f reportTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reportResponse(status int, data any) (*http.Response, error) {
	b, err := json.Marshal(data)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}, err
}

func mockCLI(t *testing.T) (*cli, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	c := newCLI()
	c.dir = filepath.Join(t.TempDir(), "state")
	c.in = strings.NewReader("yes\n")
	c.out = &out
	now := time.Unix(1750000000, 0)
	c.now = func() time.Time { return now }
	c.wait = func(ctx context.Context, d time.Duration) error {
		if d <= 0 || d > maxDelay || now.Unix() > 1750003600 {
			t.Fatal("unbounded or invalid retry")
		}
		now = now.Add(d)
		return ctx.Err()
	}
	c.metrics = func(context.Context, string) (*float64, *float64, *float64) { return percent(20), nil, percent(51) }
	c.processes = func(context.Context) ([]runner.Process, error) {
		t.Fatal("unexpected process discovery")
		return nil, nil
	}
	c.client.Transport = reportTransport(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network request"); return nil, nil })
	return c, &out
}

func fakeBearer(b byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func pairedConfig() config {
	return config{Origin: "https://example.com", Alias: "build-1", Mode: "personal", WorkspaceID: strings.Repeat("b", 32), DeviceID: strings.Repeat("a", 32), Token: fakeBearer(1)}
}

func pairArgs(mode string) []string {
	return []string{"pair", "--origin", "https://example.com", "--alias", "build-1", "--mode", mode}
}

func TestReporterLifecycle(t *testing.T) {
	ctx := t.Context()
	c, out := mockCLI(t)
	dir := filepath.Join(t.TempDir(), "runner dir")
	args := append(pairArgs("ci"), "--runner", "acme/web:42="+dir)
	cfg := pairedConfig()
	ticket := fakeBearer(2)
	var proofHash string
	calls := 0
	c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" || r.URL.Scheme != "https" || r.URL.Host != "example.com" {
			t.Fatal("wrong request metadata")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || bytes.Contains(body, []byte("runner dir")) {
			t.Fatal("invalid or private request")
		}
		auth := r.Header.Get("Authorization")
		if calls >= 2 && calls <= 4 {
			proof := strings.TrimPrefix(auth, "Bearer ")
			digest := sha256.Sum256([]byte(proof))
			if !strings.HasPrefix(auth, "Bearer ") || !validSecret(proof) || hex.EncodeToString(digest[:]) != proofHash {
				t.Fatal("missing or incorrect proof")
			}
		}
		switch r.URL.Path {
		case "/report/v1/start":
			var start api.ReportStart
			if calls != 1 || auth != "" || !strictObject(body, &start) || start.Alias != "build-1" || start.Mode != "ci" || start.OS != runtime.GOOS || start.Arch != runtime.GOARCH {
				t.Fatal("invalid start")
			}
			proofHash = start.ProofHash
			return reportResponse(200, api.ReportStartResponse{Code: "ABCDEFGHIJKL", Match: "012345", ExpiresAt: c.now().Unix() + 600})
		case "/report/v1/poll":
			if string(body) != `{"code":"ABCDEFGHIJKL"}` {
				t.Fatal("wrong poll")
			}
			if calls == 2 {
				return reportResponse(200, api.ReportPollResponse{State: "pending"})
			}
			return reportResponse(200, api.ReportPollResponse{State: "approved", Workspace: "Team\x1b[31m\n", WorkspaceID: cfg.WorkspaceID, Ticket: ticket})
		case "/report/v1/confirm":
			var confirm api.ReportConfirm
			if calls != 4 || !strictObject(body, &confirm) || confirm.Ticket != ticket || !strings.Contains(out.String(), cfg.WorkspaceID) || !strings.Contains(out.String(), "Team") {
				t.Fatal("invalid confirmation")
			}
			return reportResponse(200, api.ReportConfirmResponse{DeviceID: cfg.DeviceID, Token: cfg.Token})
		case "/report/v1/heartbeat":
			if auth != "Bearer "+cfg.Token {
				t.Fatal("wrong bearer")
			}
			var h api.ReportHeartbeat
			if !strictObject(body, &h) || h.SentAt != c.now().Unix() || h.CPUPct == nil || *h.CPUPct != 20 || h.MemPct != nil || h.DiskPct == nil || *h.DiskPct != 51 || h.Discovery != "known" ||
				len(h.Runners) != 1 || h.Runners[0] != (api.ReportRunner{Repo: "acme/web", ID: 42, Busy: true}) {
				t.Fatal("wrong observation")
			}
			if calls == 5 {
				return reportResponse(200, struct{}{})
			}
			return reportResponse(401, map[string]string{"error": "never print me"})
		}
		t.Fatal("unexpected endpoint")
		return nil, nil
	})
	if err := c.execute(ctx, args); err != nil {
		t.Fatal(err)
	}
	if c.execute(ctx, args) == nil || calls != 4 {
		t.Fatal("existing pairing was replaced")
	}
	if err := c.execute(ctx, []string{"status"}); err != nil {
		t.Fatal(err)
	}
	c.processes = func(context.Context) ([]runner.Process, error) {
		return []runner.Process{{PID: 1, Root: dir}, {PID: 2, PPID: 1, Root: dir, Worker: true}, {PID: 3, Root: dir + "-other"}}, nil
	}
	if err := c.execute(ctx, []string{"run"}); !errors.Is(err, errRevoked) || calls != 6 {
		t.Fatal("revocation did not stop reporting", err)
	}
	if err := c.execute(ctx, []string{"forget"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(c.dir, credentialFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("credential remains")
	}
	if err := c.execute(ctx, []string{"run"}); !errors.Is(err, errUnpaired) {
		t.Fatal("unpaired run accepted")
	}
	if !strings.Contains(out.String(), "Pairing code: ABCDEFGHIJKL\nMatch: 012345") || !strings.Contains(out.String(), "Selected runners: 1") {
		t.Fatal("missing local guidance")
	}
	for _, forbidden := range []string{ticket, cfg.Token, proofHash, "runner dir", "never print me", "\x1b"} {
		if strings.Contains(out.String(), forbidden) {
			t.Fatal("unsafe CLI output")
		}
	}
}

func TestReporterConsent(t *testing.T) {
	for _, tc := range []string{"denied", "expired", "wrong ID", "blank", "no", "device limit", "account denied", "ambiguous denial", "ambiguous conflict", "rejected confirmation", "reflected proof", "bad code"} {
		t.Run(tc, func(t *testing.T) {
			c, _ := mockCLI(t)
			if tc == "blank" {
				c.in = strings.NewReader("")
			}
			if tc == "no" {
				c.in = strings.NewReader("no\n")
			}
			confirms := 0
			c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/report/v1/start":
					start := api.ReportStartResponse{Code: "ABCDEFGHIJKL", Match: "123456", ExpiresAt: c.now().Unix() + 600}
					if tc == "expired" {
						start.ExpiresAt = c.now().Unix() + 1
					}
					if tc == "bad code" {
						start.Code = "unsafe\n"
					}
					return reportResponse(200, start)
				case "/report/v1/poll":
					reply := api.ReportPollResponse{State: "approved", Workspace: "Acme", WorkspaceID: pairedConfig().WorkspaceID, Ticket: fakeBearer(2)}
					if tc == "denied" {
						reply.State = "denied"
					}
					if tc == "wrong ID" {
						reply.WorkspaceID = "invalid"
					}
					if tc == "reflected proof" {
						reply.Workspace = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					}
					return reportResponse(200, reply)
				case "/report/v1/confirm":
					confirms++
					if tc == "device limit" {
						return reportResponse(409, map[string]string{"error": "device_limit"})
					}
					if tc == "account denied" {
						return reportResponse(403, map[string]string{"error": "account_denied"})
					}
					if tc == "ambiguous denial" {
						return reportResponse(403, map[string]string{"error": "account_denied", "extra": "untrusted"})
					}
					if tc == "ambiguous conflict" {
						return reportResponse(409, map[string]string{"error": "device_limit", "extra": "untrusted"})
					}
					return reportResponse(503, nil)
				}
				t.Fatal("unexpected request")
				return nil, nil
			})
			err := c.execute(t.Context(), pairArgs("personal"))
			if err == nil {
				t.Fatal("unsafe pairing accepted")
			}
			attempted := true
			switch tc {
			case "account denied":
				if !strings.Contains(err.Error(), "sign in") || strings.Contains(err.Error(), "uncertain") {
					t.Fatal("wrong account denial recovery")
				}
			case "device limit":
				if !strings.Contains(err.Error(), "device limit") {
					t.Fatal("wrong device limit recovery")
				}
			case "ambiguous conflict", "ambiguous denial", "rejected confirmation":
				if !strings.Contains(err.Error(), "uncertain") {
					t.Fatal("missing uncertain confirmation warning")
				}
			default:
				attempted = false
			}
			if attempted && confirms != 1 || !attempted && confirms != 0 {
				t.Fatal("unexpected confirmation count")
			}
			if _, err := os.Stat(filepath.Join(c.dir, credentialFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unconfirmed state persisted")
			}
		})
	}
}

func TestReporterCLIHelpAndUsage(t *testing.T) {
	c, out := mockCLI(t)
	for _, args := range [][]string{
		nil, {"pair"}, {"run"}, {"status"}, {"forget"}, {"pair", "--origin"}, pairArgs("personal"),
	} {
		for _, h := range []string{"-h", "--help"} {
			out.Reset()
			err := c.execute(t.Context(), append(args, h))
			if !errors.Is(err, flag.ErrHelp) || cliutil.Code(err) != cliutil.OK || !strings.Contains(out.String(), "agentsmith report") {
				t.Fatal("expected help before accessing state")
			}
		}
	}
	out.Reset()
	for _, args := range [][]string{
		nil, {"private-value"}, {"pair"}, {"run", "--private-value"}, {"status", "private-value"},
		{"forget", "--private-value"}, {"pair", "--runner=private-value"}, {"pair", "--alias"},
		append(pairArgs("personal"), "--alias", "private-value"), pairArgs("private-value"),
	} {
		err := c.execute(t.Context(), args)
		if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error(), "private-value") || out.Len() != 0 {
			t.Fatal("expected a safe usage error without output")
		}
	}
	if _, err := os.Stat(c.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("help or invalid arguments created reporter state")
	}
	root := t.TempDir()
	args := append(pairArgs("ci")[1:], "--runner", "acme/web:1="+filepath.Join(root, "one"), "--runner=acme/web:2="+filepath.Join(root, "two"))
	if cfg, err := parsePair(args, out); err != nil || len(cfg.Runners) != 2 {
		t.Fatal("expected both explicit runner selections")
	}
	if err := c.execute(t.Context(), []string{"run"}); cliutil.Code(err) != cliutil.Failure || !errors.Is(err, errUnpaired) {
		t.Fatal("an unpaired reporter is an operational failure")
	}
}

func TestReporterInput(t *testing.T) {
	c, out := mockCLI(t)
	root := filepath.Join(t.TempDir(), "runner")
	for _, origin := range []string{
		"http://example.com", "https://example.com/", "https://user@example.com", "https://example.com?",
		"https://example.com#", "https://example.com:0", "https://example.com:65536", "https://example.com/path",
		"https://example.com\\other", "https://example.com:443", "https://example.com:08443",
	} {
		if validOrigin(origin) {
			t.Fatal("unsafe origin")
		}
	}
	if !validOrigin("https://example.com:8443") {
		t.Fatal("valid custom port refused")
	}
	for _, args := range [][]string{
		{"pair", "--unknown=private-value"}, {"run", "--origin", "https://example.com"},
		pairArgs("other"), append(pairArgs("personal"), "--runner", "acme/web:1="+root),
		append(pairArgs("ci"), "--runner", "acme/web:1=relative"),
		append(pairArgs("ci"), "--runner", "acme/web:1="+root, "--runner", "ACME/web:1="+root+"other"),
		append(pairArgs("ci"), "--runner", "acme/web:1="+root, "--runner", "acme/web:2="+root),
		append(pairArgs("ci"), "--runner", "acme/web:9007199254740992="+root),
		append(pairArgs("ci"), "--runner", "acme/..:1="+root),
		append(pairArgs("personal"), "--alias", "asa_TESTTOKEN"),
	} {
		err := c.execute(t.Context(), args)
		if cliutil.Code(err) != cliutil.Usage || strings.Contains(err.Error()+out.String(), "private-value") {
			t.Fatal("unsafe arguments or output")
		}
	}
}

func TestReporterSelection(t *testing.T) {
	c, _ := mockCLI(t)
	cfg := pairedConfig()
	cfg.Runners = []selection{{Repo: "acme/web", ID: 1, Root: "selected"}}
	if h := c.sample(t.Context(), cfg); h.Discovery != "unknown" || len(h.Runners) > 0 {
		t.Fatal("personal mode disclosed runners")
	}
	cfg.Mode = "ci"
	c.processes = func(context.Context) ([]runner.Process, error) { return nil, errors.New("scan failed") }
	if h := c.sample(t.Context(), cfg); h.Discovery != "unknown" || len(h.Runners) > 0 {
		t.Fatal("failed scan presented as known")
	}
	ps := []runner.Process{{Root: "selected"}, {Root: "other", PID: 1}}
	if rs, ok := observed(cfg.Runners, ps); !ok || len(rs) > 0 {
		t.Fatal("reported stopped service or unselected runner")
	}
	ps = append(ps, runner.Process{Root: "selected", PID: 2})
	if rs, ok := observed(cfg.Runners, ps); !ok || len(rs) != 1 || rs[0].Busy {
		t.Fatal("idle listener missing")
	}
	ps = append(ps, runner.Process{Root: "selected", PID: 3})
	if _, ok := observed(cfg.Runners, ps); ok {
		t.Fatal("ambiguous identity reported as known")
	}
}
