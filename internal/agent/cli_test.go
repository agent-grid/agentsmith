package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/service"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

const (
	testJoinToken  = "asj_TESTTOKEN"
	testAgentToken = "asa_TESTTOKEN"
)

type testStreams struct {
	streams
	out, errOut *bytes.Buffer
}

// pipedStreams is a session without a terminal: stdin is a pipe.
func pipedStreams(stdin string) testStreams {
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	return testStreams{streams: streams{stdin: strings.NewReader(stdin), stdout: out, stderr: errOut}, out: out, errOut: errOut}
}

// fakeServer answers enroll and heartbeat. enrollStatus/beatStatus pick the
// reply code.
func fakeServer(t *testing.T, enrollStatus, beatStatus int, beats *[]api.Heartbeat) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte("ok"))
		case "/api/agent/v1/enroll":
			var req api.EnrollRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.JoinToken != testJoinToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if enrollStatus != http.StatusOK {
				w.WriteHeader(enrollStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(api.EnrollResponse{MachineID: "build-1", AgentToken: testAgentToken, ServerTime: time.Now()})
		case "/api/agent/v1/heartbeat":
			var hb api.Heartbeat
			if r.Header.Get("Authorization") != "Bearer "+testAgentToken || json.NewDecoder(r.Body).Decode(&hb) != nil {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if beats != nil {
				*beats = append(*beats, hb)
			}
			w.WriteHeader(beatStatus)
			_ = json.NewEncoder(w).Encode(api.HeartbeatResponse{ServerTime: time.Now()})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testAgentHome(t *testing.T) string {
	t.Helper()
	testutil.RequireDirectAgentState(t, config.SystemTrust().CheckPath)
	return filepath.Join(t.TempDir(), "agent")
}

func TestJoinExitCodes(t *testing.T) {
	t.Setenv("AGENTSMITH_JOIN_TOKEN", "")
	ok := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	refused := fakeServer(t, http.StatusUnauthorized, http.StatusOK, nil)
	gone := httptest.NewServer(http.NotFoundHandler())
	goneURL := gone.URL
	gone.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := cliutil.WriteSecretFile(tokenFile, testJoinToken); err != nil {
		t.Fatal(err)
	}
	type joinCase struct {
		name  string
		args  []string
		stdin string
		tty   bool
		code  int
	}
	cases := []joinCase{
		{"no url", nil, "", false, cliutil.Usage},
		{"no token anywhere", []string{ok.URL}, "", false, cliutil.Usage},
		{"empty stdin", []string{ok.URL, "-"}, "", false, cliutil.Usage},
		{"stdin is a terminal", []string{ok.URL, "-"}, testJoinToken, true, cliutil.Usage},
		{"unknown flag", []string{ok.URL, "-", "--bogus"}, testJoinToken, false, cliutil.Usage},
		{"plain http to a remote host", []string{"http://build-1.example.com", "-"}, testJoinToken, false, cliutil.Usage},
		{"token twice", []string{ok.URL, "-", "--token-file", tokenFile}, testJoinToken, false, cliutil.Usage},
		{"missing token file", []string{ok.URL, "--token-file", tokenFile + ".nope"}, "", false, cliutil.Usage},
		{"server refuses the token", []string{refused.URL, "-"}, testJoinToken, false, cliutil.AuthRefused},
		{"server unreachable", []string{goneURL, "-"}, testJoinToken, false, cliutil.Unreachable},
		{"stdin token", []string{ok.URL, "-"}, testJoinToken + "\n", false, cliutil.OK},
		{"token file", []string{ok.URL, "--token-file", tokenFile}, "", false, cliutil.OK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "agent")
			switch tc.name {
			case "no url", "unknown flag", "plain http to a remote host", "token twice":
			default:
				testutil.RequireDirectAgentState(t, config.SystemTrust().CheckPath)
			}
			s := pipedStreams(tc.stdin)
			s.stdinTTY = tc.tty
			err := join(t.Context(), home, tc.args, s.streams)
			if got := cliutil.Code(err); got != tc.code {
				t.Fatalf("exit code %d, want %d (err: %v)", got, tc.code, err)
			}
			if err != nil && strings.Contains(cliutil.Line(err), "\n") {
				t.Fatal("error is not one line")
			}
			if strings.Contains(s.out.String()+s.errOut.String()+errString(err), testJoinToken) {
				t.Fatal("join printed the token")
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestJoinPositionalTokenWarns(t *testing.T) {
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	s := pipedStreams("")
	if err := join(t.Context(), testAgentHome(t), []string{srv.URL, testJoinToken}, s.streams); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.errOut.String(), "discouraged") && !strings.Contains(s.errOut.String(), "shell history") {
		t.Fatalf("no warning for a token in argv: %q", s.errOut)
	}
}

func TestJoinJSON(t *testing.T) {
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	home := testAgentHome(t)
	s := pipedStreams(testJoinToken)
	if err := join(t.Context(), home, []string{srv.URL, "-", "--name", "build-1", "--json"}, s.streams); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(s.out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, s.out)
	}
	want := map[string]any{"server_url": srv.URL, "machine_id": "build-1", "display_name": "build-1"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if _, ok := got["agent_token"]; ok || strings.Contains(s.out.String(), testAgentToken) {
		t.Fatal("join --json printed the agent credential")
	}
	if !strings.Contains(s.errOut.String(), "Enrollment saved.") {
		t.Fatal("human log did not go to stderr")
	}
}

func enrolledHome(t *testing.T, serverURL string) string {
	t.Helper()
	home := testAgentHome(t)
	if err := config.EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	err := config.Update(home, func(c *config.Config) error {
		c.ServerURL, c.MachineID, c.AgentToken = serverURL, "build-1", testAgentToken
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return home
}

func noProcesses(context.Context) ([]runner.Process, error) { return nil, nil }

func TestStatusJSONAndExitCodes(t *testing.T) {
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)

	t.Run("not enrolled", func(t *testing.T) {
		s := pipedStreams("")
		err := status(t.Context(), testAgentHome(t), []string{"--json"}, s.streams, newClient(), noProcesses)
		if cliutil.Code(err) != cliutil.NotConfigured {
			t.Fatalf("exit code %d, want 3", cliutil.Code(err))
		}
	})
	t.Run("reachable", func(t *testing.T) {
		s := pipedStreams("")
		err := status(t.Context(), enrolledHome(t, srv.URL), []string{"--json"}, s.streams, newClient(), noProcesses)
		if err != nil {
			t.Fatal(err)
		}
		var got api.StatusResult
		if err := json.Unmarshal(s.out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.ServerReachable || !got.RunnersOK || got.MachineID != "build-1" || got.Runners == nil {
			t.Fatalf("unexpected status: %+v", got)
		}
		var raw map[string]json.RawMessage
		_ = json.Unmarshal(s.out.Bytes(), &raw)
		for _, k := range []string{"server_url", "machine_id", "server_reachable", "runners_ok", "runners"} {
			if _, ok := raw[k]; !ok {
				t.Errorf("missing field %q", k)
			}
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		gone := httptest.NewServer(http.NotFoundHandler())
		gone.Close()
		s := pipedStreams("")
		err := status(t.Context(), enrolledHome(t, gone.URL), []string{"--json"}, s.streams, newClient(), noProcesses)
		if cliutil.Code(err) != cliutil.Unreachable || !cliutil.Reported(err) {
			t.Fatalf("want exit 4 already reported, got %v", err)
		}
		var got api.StatusResult
		if err := json.Unmarshal(s.out.Bytes(), &got); err != nil || got.ServerReachable {
			t.Fatalf("want one status object with server_reachable=false: %s", s.out)
		}
	})
}

// fakeDoctor is a doctor whose every probe is a fake.
func fakeDoctor(t *testing.T, home string) *doctor {
	t.Helper()
	self := filepath.Join(t.TempDir(), "agentsmith")
	if err := os.WriteFile(self, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return &doctor{
		home:       home,
		executable: func() (string, error) { return self, nil },
		lookPath:   func(string) (string, error) { return self, nil },
		service: func(context.Context) service.Probe {
			return service.Probe{Manager: "launchd", Name: "dev.agentsmith.agent", Installed: true, System: true, Running: true}
		},
		agentRunning: func(string) bool { return true },
		client:       newClient(),
		host: func(context.Context) api.Host {
			return api.Host{Hostname: "build-1", OS: "linux", Arch: "amd64", Cores: 2}
		},
		list:   noProcesses,
		alive:  func(context.Context, string) (bool, error) { return false, nil },
		github: func(context.Context) (int, error) { return http.StatusOK, nil },
		now:    time.Now,
	}
}

func checkStatus(t *testing.T, report api.DoctorReport, name string) string {
	t.Helper()
	for _, c := range report.Checks {
		if c.Name == name {
			if c.Status != api.CheckOK && c.Fix == "" {
				t.Errorf("%s is %s without a fix", name, c.Status)
			}
			return c.Status
		}
	}
	return ""
}

func TestDoctorAllOK(t *testing.T) {
	var beats []api.Heartbeat
	srv := fakeServer(t, http.StatusOK, http.StatusOK, &beats)
	d := fakeDoctor(t, enrolledHome(t, srv.URL))
	s := pipedStreams("")
	if err := d.main(t.Context(), []string{"--json"}, s.streams); err != nil {
		t.Fatalf("doctor failed: %v\n%s", err, s.out)
	}
	var report api.DoctorReport
	if err := json.Unmarshal(s.out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if !report.OK {
		t.Fatalf("report not ok: %s", s.out)
	}
	for _, name := range []string{"install.binary", "install.home", "install.config", "service", "server.health", "server.auth", "runners.discovery", "github.api"} {
		if got := checkStatus(t, report, name); got != api.CheckOK {
			t.Errorf("%s = %q, want ok", name, got)
		}
	}
	// One heartbeat, and it cannot replace the runner set.
	if len(beats) != 1 || beats[0].RunnersOK || len(beats[0].Samples) != 0 || beats[0].Host.Hostname != "build-1" {
		t.Fatalf("doctor heartbeat = %+v", beats)
	}
	var raw struct {
		Checks []map[string]any `json:"checks"`
	}
	_ = json.Unmarshal(s.out.Bytes(), &raw)
	for _, c := range raw.Checks {
		for _, k := range []string{"name", "status", "message"} {
			if _, ok := c[k]; !ok {
				t.Fatalf("check without %q: %v", k, c)
			}
		}
	}
}

func TestDoctorFailures(t *testing.T) {
	t.Run("not enrolled", func(t *testing.T) {
		d := fakeDoctor(t, testAgentHome(t))
		d.service = func(context.Context) service.Probe {
			return service.Probe{Manager: "systemd", Name: "agentsmith-agent.service"}
		}
		d.agentRunning = func(string) bool { return false }
		s := pipedStreams("")
		err := d.main(t.Context(), nil, s.streams)
		if cliutil.Code(err) != cliutil.CheckFailed || !cliutil.Reported(err) {
			t.Fatalf("want exit 6, got %v", err)
		}
		report := d.run(t.Context())
		for name, want := range map[string]string{"install.home": api.CheckFail, "install.config": api.CheckFail, "service": api.CheckFail, "server.health": ""} {
			if got := checkStatus(t, report, name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		if !strings.Contains(s.out.String(), "fix: ") {
			t.Fatalf("human output has no fix lines:\n%s", s.out)
		}
	})
	t.Run("credential revoked, github down, service stopped", func(t *testing.T) {
		srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
		home := enrolledHome(t, srv.URL)
		_ = config.Update(home, func(c *config.Config) error { c.AgentToken = "asa_REVOKEDTOKEN"; return nil })
		d := fakeDoctor(t, home)
		d.github = func(context.Context) (int, error) { return 0, errors.New("dial tcp: no route") }
		d.agentRunning = func(string) bool { return false }
		d.service = func(context.Context) service.Probe {
			return service.Probe{Manager: "systemd", Name: "agentsmith-agent.service", Installed: true, System: true}
		}
		report := d.run(t.Context())
		for name, want := range map[string]string{"server.health": api.CheckOK, "server.auth": api.CheckFail, "github.api": api.CheckFail, "service": api.CheckFail} {
			if got := checkStatus(t, report, name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		if report.OK {
			t.Fatal("report ok despite failures")
		}
	})
	t.Run("home mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod changes Unix permissions only")
		}
		srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
		home := enrolledHome(t, srv.URL)
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatal(err)
		}
		report := fakeDoctor(t, home).run(t.Context())
		if got := checkStatus(t, report, "install.home"); got != api.CheckFail {
			t.Fatalf("install.home = %q, want fail", got)
		}
		if fi, _ := os.Stat(home); fi.Mode().Perm() != 0o755 {
			t.Fatal("doctor changed the home mode")
		}
	})
}

func TestDoctorRunners(t *testing.T) {
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	home := enrolledHome(t, srv.URL)
	online := filepath.Join(home, "runners", "build-1-aaaa")
	stopped := filepath.Join(home, "runners", "build-1-bbbb")
	for _, dir := range []string{online, stopped} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	err := config.Update(home, func(c *config.Config) error {
		c.Managed = []config.Managed{{Name: "build-1-aaaa", Repo: "acme/web"}, {Name: "build-1-bbbb", Repo: "acme/web"}, {Name: "build-1-cccc", Repo: "acme/web"}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	observed := filepath.Join(t.TempDir(), "someone-elses-runner")
	d := fakeDoctor(t, home)
	d.list = func(context.Context) ([]runner.Process, error) {
		return []runner.Process{{PID: 100, Root: online}, {PID: 200, Root: observed}}, nil
	}
	var probed []string
	d.alive = func(_ context.Context, root string) (bool, error) {
		probed = append(probed, root)
		return false, nil
	}
	report := d.run(t.Context())
	want := map[string]string{
		"runner:build-1-aaaa": api.CheckOK,   // listener alive
		"runner:build-1-bbbb": api.CheckFail, // directory there, nothing running
		"runner:build-1-cccc": api.CheckFail, // directory missing
		"runners.discovery":   api.CheckOK,
	}
	for name, status := range want {
		if got := checkStatus(t, report, name); got != status {
			t.Errorf("%s = %q, want %q", name, got, status)
		}
	}
	var sawObserved bool
	for _, c := range report.Checks {
		if strings.Contains(c.Message, "observed (read-only)") {
			sawObserved = true
			if c.Status != api.CheckWarn { // unnamed: a hint to map it
				t.Errorf("unnamed observed runner = %q", c.Status)
			}
		}
	}
	if !sawObserved {
		t.Fatal("observed runner not listed")
	}
	if slices.Contains(probed, observed) {
		t.Fatal("doctor probed an observed runner's process")
	}
}

func TestAgentLockHeld(t *testing.T) {
	home := testAgentHome(t)
	if agentLockHeld(home) {
		t.Fatal("no lock file, but reported running")
	}
	lock, err := config.Lock(home, "agent", true)
	if err != nil {
		t.Fatal(err)
	}
	if !agentLockHeld(home) {
		t.Fatal("held lock not detected")
	}
	lock.Close()
	if agentLockHeld(home) {
		t.Fatal("released lock reported as held")
	}
	// The probe never takes the lock away from a starting agent.
	again, err := config.Lock(home, "agent", true)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
}

func TestJoinHelpAndLooseTokenFile(t *testing.T) {
	s := pipedStreams("")
	if err := join(t.Context(), "", []string{"-h"}, s.streams); cliutil.Code(err) != cliutil.OK || !strings.Contains(s.out.String(), "usage: agentsmith join") {
		t.Fatalf("join -h: %v %q", err, s.out)
	}
	if err := Main([]string{"-h"}); cliutil.Code(err) != cliutil.OK {
		t.Fatalf("agent -h: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // Windows DACL refusals are covered by cliutil's Windows tests.
	}
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	loose := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(loose, []byte(testJoinToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	home := testAgentHome(t)
	err := join(t.Context(), home, []string{srv.URL, "--token-file", loose}, pipedStreams("").streams)
	if cliutil.Code(err) != cliutil.Usage || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("0644 token file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "agent.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("enrolled with a token from a 0644 file")
	}
}

// On Windows, join URL runs service enroll agent (cmd/agentsmith); the help
// served here says so and names the Windows token sources only.
func TestWindowsJoinHelp(t *testing.T) {
	saved := windowsJoin
	windowsJoin = true
	t.Cleanup(func() { windowsJoin = saved })
	help := pipedStreams("")
	if err := join(t.Context(), "", []string{"-h"}, help.streams); cliutil.Code(err) != cliutil.OK {
		t.Fatalf("join -h: %v", err)
	}
	out := help.out.String()
	for _, want := range []string{"service enroll agent", "elevated", "--join-token-file", "join --check"} {
		if !strings.Contains(out, want) {
			t.Errorf("Windows join help lacks %q: %q", want, out)
		}
	}
	for _, refused := range []string{"[-]", "--name", "--re-enroll", "--json", "AGENTSMITH_JOIN_TOKEN"} {
		if strings.Contains(out, refused) {
			t.Errorf("Windows join help lists %q, which the Windows join refuses: %q", refused, out)
		}
	}
	if !strings.Contains(out, "(- | --join-token-file FILE)") {
		t.Errorf("Windows join help lacks the token-source choice: %q", out)
	}
}

// Unix commands quote process-derived paths and use the configured runner
// name. Windows guidance is fixed and contains neither state-derived value.
func TestDoctorFixesAreShellSafe(t *testing.T) {
	srv := fakeServer(t, http.StatusOK, http.StatusOK, nil)
	home := enrolledHome(t, srv.URL)
	root := filepath.Join(home, "runners", "build-1-aaaa")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// A job can rewrite .runner; its name must not reach a fix command.
	if err := os.WriteFile(filepath.Join(root, ".runner"), []byte(`{"agentName":"x; touch pwned"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := config.Update(home, func(c *config.Config) error {
		c.Managed = []config.Managed{{Name: "build-1-aaaa", Repo: "acme/web", State: config.Removing}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	observed := "/srv/other user/$(touch pwned)/actions-runner"
	if runtime.GOOS == "windows" {
		observed = filepath.Join(t.TempDir(), "other user", "$(TEST)", "actions-runner")
	}
	d := fakeDoctor(t, home)
	d.list = func(context.Context) ([]runner.Process, error) {
		return []runner.Process{{PID: 300, Root: observed}}, nil
	}
	report := d.run(t.Context())
	var managedFix, observedFix string
	for _, c := range report.Checks {
		switch {
		case c.Name == "runner:build-1-aaaa":
			managedFix = c.Fix
		case strings.Contains(c.Message, "observed"):
			observedFix = c.Fix
		}
	}
	if runtime.GOOS == "windows" {
		const guidance = "inspect runner services and processes on this machine; use agentsmith runner list for details"
		if managedFix != guidance || observedFix != guidance {
			t.Errorf("Windows guidance: managed=%q observed=%q", managedFix, observedFix)
		}
		for _, c := range report.Checks {
			if strings.Contains(c.Fix, observed) || strings.Contains(c.Fix, root) || strings.Contains(c.Fix, "build-1-aaaa") {
				t.Errorf("%s fix contains state-derived arguments: %q", c.Name, c.Fix)
			}
		}
	} else {
		if managedFix != "finish it: agentsmith runner remove build-1-aaaa" {
			t.Errorf("managed fix = %q", managedFix)
		}
		if !strings.Contains(observedFix, "runner observe '"+observed+"' --name") {
			t.Errorf("observed fix not quoted: %q", observedFix)
		}
	}
	for _, c := range report.Checks {
		if strings.Contains(c.Fix, "x; touch pwned") {
			t.Errorf("%s fix uses the .runner name: %q", c.Name, c.Fix)
		}
	}
}

// Elevated status on Windows is refused before any agent state is read.
func TestStatusRefusesElevated(t *testing.T) {
	err := refuseElevatedStatus(func() (bool, error) { return true, nil })
	if cliutil.Code(err) != cliutil.Usage || !strings.Contains(err.Error(), "agentsmith runner list") {
		t.Fatalf("elevated: %v", err)
	}
	if err := refuseElevatedStatus(func() (bool, error) { return false, nil }); err != nil {
		t.Fatalf("not elevated: %v", err)
	}
	if err := refuseElevatedStatus(func() (bool, error) { return false, errors.New("token unreadable") }); err == nil {
		t.Fatal("an unreadable token was treated as not elevated")
	}
}

// `agentsmith agent -h`: Windows is watch-only (SPEC.md §3.6, #350), so its
// help has no sudo line; macOS and Linux print the same four lines as before.
func TestAgentHelpLines(t *testing.T) {
	unix := "usage: agentsmith agent [run]   # run the agent in the foreground (the service does this)\n" +
		"       agentsmith agent undrain # back in service without the server\n" +
		"       sudo agentsmith agent provision allow|deny OWNER|OWNER/REPO   # runner orders this machine accepts\n" +
		"       agentsmith agent provision list"
	for _, goos := range []string{"linux", "darwin"} {
		if got := strings.Join(helpLines(goos), "\n"); got != unix {
			t.Errorf("%s help changed:\n%s", goos, got)
		}
	}
	win := strings.Join(helpLines("windows"), "\n")
	if strings.Contains(win, "sudo") || strings.Contains(win, "allow") || len(helpLines("windows")) != 3 ||
		!strings.HasSuffix(win, "\n       agentsmith agent provision list") {
		t.Errorf("Windows help:\n%s", win)
	}
}
