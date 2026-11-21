package agent

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

// credentialServer answers the credential check with status (and machine id
// for 200) and enrolls with a fresh identity.
func credentialServer(t *testing.T, status int, machineID string) *fakeHandshakeServer {
	t.Helper()
	return newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/agent/v1/credential":
			if r.Method != http.MethodGet {
				t.Error("credential check is not a GET")
			}
			if status == http.StatusOK {
				writeJSONReply(w, 200, api.CredentialCheck{MachineID: machineID})
				return
			}
			writeJSONReply(w, status, api.ErrorResponse{})
		case "/api/agent/v1/enroll":
			writeJSONReply(w, 200, api.EnrollResponse{MachineID: "m_new", AgentToken: "asa_NEWTOKEN"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checkWord(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := join(t.Context(), home, append([]string{"--check"}, args...), ioStreams(failingReader{t}, &out))
	return strings.TrimSpace(out.String()), err
}

// failingReader fails the test when the join token is read.
type failingReader struct{ t *testing.T }

func (f failingReader) Read([]byte) (int, error) {
	f.t.Error("the join token was read")
	return 0, io.EOF
}

func TestJoinCheckClassifies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		id     string
		want   string
		fails  bool
	}{
		{"enrolled", 200, "m_build1", EnrollEnrolled, false},
		{"revoked", 401, "", EnrollRevoked, false},
		{"unverified", 404, "", EnrollUnverified, false},
		{"different machine", 200, "m_other", "", true},
		{"server error", 500, "", "", true},
		{"upgrade required", 426, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := credentialServer(t, tc.status, tc.id)
			home := enrolledHandshakeHome(t, srv.URL+"/")
			before := readFile(t, filepath.Join(home, "agent.json"))
			entriesBefore, _ := os.ReadDir(home)
			got, err := checkWord(t, home, srv.URL, "--allow-http")
			if (err != nil) != tc.fails || got != tc.want {
				t.Fatalf("check = %q, %v", got, err)
			}
			if srv.count("/api/agent/v1/credential") != 1 || srv.total() != 1 {
				t.Fatalf("requests: %v", srv.hits)
			}
			if srv.auth["/api/agent/v1/credential"][0] != "Bearer asa_TESTTOKEN" {
				t.Fatal("credential check did not carry the stored credential")
			}
			if !bytes.Equal(before, readFile(t, filepath.Join(home, "agent.json"))) {
				t.Fatal("check changed agent.json")
			}
			if entries, _ := os.ReadDir(home); len(entries) != len(entriesBefore) {
				t.Fatal("check created a file in the agent home")
			}
		})
	}
}

func TestJoinCheckSendsNothingForNoneAndOther(t *testing.T) {
	srv := credentialServer(t, 200, "m_build1")
	missing := filepath.Join(t.TempDir(), "not-created")
	if got, err := checkWord(t, missing, srv.URL, "--allow-http"); err != nil || got != EnrollNone {
		t.Fatalf("no home: %q %v", got, err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("check created the agent home")
	}
	unenrolled := filepath.Join(t.TempDir(), "agent")
	if err := config.Update(unenrolled, func(cfg *config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := checkWord(t, unenrolled, srv.URL, "--allow-http"); err != nil || got != EnrollNone {
		t.Fatalf("no credential: %q %v", got, err)
	}
	other := enrolledHandshakeHome(t, "https://ci.example.com")
	if got, err := checkWord(t, other, srv.URL, "--allow-http"); err != nil || got != EnrollOther {
		t.Fatalf("other server: %q %v", got, err)
	}
	if srv.total() != 0 {
		t.Fatalf("requests sent for none/other: %v", srv.hits)
	}
}

func TestJoinCheckNetworkFailureIsAnError(t *testing.T) {
	srv := credentialServer(t, 200, "m_build1")
	home := enrolledHandshakeHome(t, srv.URL)
	srv.Close()
	if got, err := checkWord(t, home, srv.URL, "--allow-http"); err == nil || got != "" {
		t.Fatalf("network failure classified as %q", got)
	}
}

func TestJoinCheckRejectsURLs(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent")
	for _, raw := range []string{
		"https://runner@ci.example.com",
		"https://ci.example.com/?a=1",
		"https://ci.example.com/#frag",
		"ftp://ci.example.com",
		"http://ci.example.com", // plain HTTP without --allow-http
	} {
		if _, err := checkWord(t, home, raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestSameServer(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://ci.example.com", "https://CI.example.com/", true},
		{"https://ci.example.com", "https://ci.example.com:443", true},
		{"http://ci.example.com", "http://ci.example.com:80/", true},
		{"https://ci.example.com", "http://ci.example.com", false},
		{"https://ci.example.com:8443", "https://ci.example.com", false},
		{"https://ci.example.com/agentsmith", "https://ci.example.com/agentsmith/", true},
		{"https://ci.example.com/agentsmith", "https://ci.example.com/other", false},
		{"https://ci.example.com/agentsmith", "https://ci.example.com", false},
		{"http://[2001:db8:0:0::1]:7878", "http://[2001:db8::1]:7878", true},
		{"http://[::ffff:192.0.2.1]:7878", "http://192.0.2.1:7878", true},
		{"http://192.0.2.1:07878", "http://192.0.2.1:7878", true},
	} {
		a, _ := parseServerURL(tc.a, true)
		b, _ := parseServerURL(tc.b, true)
		if a == nil || b == nil {
			t.Fatalf("parse %q %q", tc.a, tc.b)
		}
		if got := sameServer(a, b); got != tc.same {
			t.Errorf("sameServer(%q, %q) = %t", tc.a, tc.b, got)
		}
	}
}

func TestJoinOnEnrolledMachineChangesNothing(t *testing.T) {
	srv := credentialServer(t, 200, "m_build1")
	home := enrolledHandshakeHome(t, srv.URL)
	before := readFile(t, filepath.Join(home, "agent.json"))
	var out bytes.Buffer
	if err := join(t.Context(), home, []string{srv.URL, "-", "--allow-http"}, ioStreams(failingReader{t}, &out)); err != nil {
		t.Fatal(err)
	}
	if srv.count("/api/agent/v1/enroll") != 0 || !bytes.Equal(before, readFile(t, filepath.Join(home, "agent.json"))) {
		t.Fatal("join on an enrolled machine enrolled or changed agent.json")
	}
	if os.Geteuid() != 0 && !strings.Contains(out.String(), "m_build1") {
		t.Fatalf("join did not name the machine: %q", out.String())
	}
}

func TestJoinUnverifiedAndOtherStop(t *testing.T) {
	srv := credentialServer(t, 404, "")
	home := enrolledHandshakeHome(t, srv.URL)
	before := readFile(t, filepath.Join(home, "agent.json"))
	err := join(t.Context(), home, []string{srv.URL, "-", "--allow-http"}, ioStreams(failingReader{t}, io.Discard))
	if err == nil || !strings.Contains(err.Error(), "--re-enroll") {
		t.Fatalf("unverified: %v", err)
	}
	other := enrolledHandshakeHome(t, "https://ci.example.com")
	if err := join(t.Context(), other, []string{srv.URL, "-", "--allow-http"}, ioStreams(failingReader{t}, io.Discard)); err == nil {
		t.Fatal("join to another server did not stop")
	}
	if srv.count("/api/agent/v1/enroll") != 0 || !bytes.Equal(before, readFile(t, filepath.Join(home, "agent.json"))) {
		t.Fatal("unverified or other changed something")
	}
}

func TestJoinRevokedEnrollsAndDropsDrain(t *testing.T) {
	srv := credentialServer(t, 401, "")
	home := enrolledHandshakeHome(t, srv.URL)
	if err := config.Update(home, func(cfg *config.Config) error {
		cfg.Drain = []byte(`{"desired":"drain","rev":5}`)
		cfg.Managed = []config.Managed{{Name: "build-1-abcd", Repo: "acme/web"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := join(t.Context(), home, []string{srv.URL, "-", "--allow-http"}, ioStreams(strings.NewReader("asj_TESTTOKEN\n"), io.Discard)); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home)
	if err != nil || cfg.MachineID != "m_new" || cfg.Drain != nil || len(cfg.Managed) != 1 {
		t.Fatalf("after re-join: %+v %v", cfg, err)
	}
}

func TestJoinReEnrollNeverSendsOldCredential(t *testing.T) {
	old := credentialServer(t, 200, "m_build1")
	fresh := credentialServer(t, 200, "m_build1")
	home := enrolledHandshakeHome(t, old.URL)
	if err := join(t.Context(), home, []string{fresh.URL, "-", "--allow-http", "--re-enroll"}, ioStreams(strings.NewReader("asj_TESTTOKEN\n"), io.Discard)); err != nil {
		t.Fatal(err)
	}
	if old.total() != 0 || fresh.count("/api/agent/v1/credential") != 0 || fresh.count("/api/agent/v1/enroll") != 1 {
		t.Fatalf("old %v fresh %v", old.hits, fresh.hits)
	}
	for _, body := range fresh.bodies["/api/agent/v1/enroll"] {
		if strings.Contains(body, "asa_TESTTOKEN") {
			t.Fatal("the old credential reached the new server")
		}
	}
	if cfg, _ := config.Load(home); cfg.MachineID != "m_new" {
		t.Fatal("re-enroll did not save the new identity")
	}
}

func TestStatusPrintsStateWithoutForgedText(t *testing.T) {
	home := filepath.Join(t.TempDir(), "agent")
	if err := config.EnsureHome(home); err != nil {
		t.Fatal(err)
	}
	if err := config.WriteState(home, config.AgentState{
		PID: 42, Version: "v0.4.0\n\x1b[2Jforged", ProtocolVersion: 2,
		Server: config.ServerState{State: config.StateUpgradeRequired, Reason: "agent_too_old\nx", Version: "v0.5.0"},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	printState(&out, home)
	text := out.String()
	if strings.Contains(text, "forged") || strings.Contains(text, "\x1b") || strings.Count(text, "\n") != 2 ||
		!strings.Contains(text, "upgrade required (unknown)") || !strings.Contains(text, "pid 42") {
		t.Fatalf("status output: %q", text)
	}
}

func TestConcurrentJoinsEnrollOnce(t *testing.T) {
	var mu sync.Mutex
	enrolled := ""
	srv := newFakeHandshakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/agent/v1/enroll":
			enrolled = "m_new"
			writeJSONReply(w, 200, api.EnrollResponse{MachineID: "m_new", AgentToken: "asa_NEWTOKEN"})
		case "/api/agent/v1/credential":
			if r.Header.Get("Authorization") == "Bearer asa_NEWTOKEN" && enrolled != "" {
				writeJSONReply(w, 200, api.CredentialCheck{MachineID: enrolled})
				return
			}
			writeJSONReply(w, 401, api.ErrorResponse{})
		}
	})
	home := filepath.Join(t.TempDir(), "agent")
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = join(t.Context(), home, []string{srv.URL, "-", "--allow-http"}, ioStreams(strings.NewReader("asj_TESTTOKEN\n"), io.Discard))
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if srv.count("/api/agent/v1/enroll") != 1 {
		t.Fatalf("concurrent joins enrolled %d times", srv.count("/api/agent/v1/enroll"))
	}
}

func ioStreams(stdin io.Reader, stdout io.Writer) streams {
	return streams{stdin: stdin, stdout: stdout, stderr: io.Discard}
}
