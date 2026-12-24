package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/runner"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

func TestRemoteDoctorGuidanceIsClientOwned(t *testing.T) {
	for _, name := range []string{"runner:build-1", "server.auth", "install.binary", "service", "github.api", "agent.pipe"} {
		for _, asJSON := range []bool{false, true} {
			d := fakeDoctor(t, filepath.Join(t.TempDir(), "must-not-read"))
			d.skipAgentState = true
			d.remoteAgentChecks = func() (api.DoctorReport, error) {
				return api.DoctorReport{Checks: []api.DoctorCheck{{Name: name, Status: api.CheckWarn, Message: "remote diagnostic data", Fix: "UNTRUSTED_FIX_COMMAND"}}}, nil
			}
			std := pipedStreams("")
			var args []string
			if asJSON {
				args = []string{"--json"}
			}
			err := d.main(t.Context(), args, std.streams)
			if strings.Contains(std.out.String(), "UNTRUSTED_FIX_COMMAND") {
				t.Fatal("remote guidance printed", std.out)
			}
			_, allowed := runner.DoctorFixForOperator(name, api.CheckWarn)
			want := 0
			if !allowed {
				want = cliutil.CheckFailed
				if !strings.Contains(std.out.String(), "invalid agent doctor report") || strings.Contains(std.out.String(), "remote diagnostic data") {
					t.Fatal("local check spoof was not refused", std.out)
				}
			}
			if cliutil.Code(err) != want {
				t.Fatal("remote report status", err)
			}
		}
	}
}

func TestServiceDoctorFixesContainNoStateValues(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runner' ; $(TEST) ` sample")
	d := doctor{readOnlyServer: true}
	var lines checks
	d.observedRunner(&lines, "runner:observed", runner.Local{Root: root})
	d.managedRunner(t.Context(), &lines, "runner:managed", "managed' ; $(TEST) ` name", runner.Local{Root: root})
	for _, c := range lines {
		if c.Fix == "" || strings.Contains(c.Fix, root) || strings.ContainsAny(c.Fix, "'`()$") || strings.Contains(c.Fix, "TEST") {
			t.Fatalf("state value in service fix: %+v", c)
		}
	}
	local := fakeDoctor(t, filepath.Join(t.TempDir(), "must-not-read"))
	local.skipAgentState = true
	local.remoteAgentChecks = func() (api.DoctorReport, error) { return api.DoctorReport{Checks: lines}, nil }
	std := pipedStreams("")
	_ = local.main(t.Context(), nil, std.streams)
	for _, line := range strings.Split(std.out.String(), "\n") {
		if strings.Contains(line, "fix:") && strings.Contains(line, root) {
			t.Fatal("state value reached elevated fix", std.out)
		}
	}
}

func TestUnixDoctorGuidanceUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix guidance")
	}
	root := filepath.Join(t.TempDir(), "runner' ; $(TEST) ` sample")
	var out checks
	d := doctor{}
	d.observedRunner(&out, "runner:test", runner.Local{Root: root})
	want := "map it: agentsmith runner observe " + cliutil.ShellQuote(root) + " --name NAME [--repo owner/repo]"
	if len(out) != 1 || out[0].Fix != want {
		t.Fatalf("Unix guidance changed: %+v", out)
	}
}

func TestServiceDoctorDiscoveryWording(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"incomplete", errors.New("Windows runner discovery is incomplete")},
		{"busy", errors.New("runner discovery is busy or timed out")},
		{"5s timeout", context.DeadlineExceeded},
		{"scan failure", errors.New("service query failed")},
		{"unavailable", platform.ErrNotOnWindows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := doctor{readOnlyServer: true, list: func(context.Context) ([]runner.Process, error) { return nil, tc.err }}
			var out checks
			d.checkRunners(t.Context(), &out, config.Config{})
			if len(out) != 1 || out[0].Status != api.CheckFail || strings.Contains(out[0].Message, "ps") || strings.Contains(out[0].Message, "not supported") || strings.Contains(out[0].Fix, "PATH") {
				t.Fatalf("Unix wording in service diagnostic: %+v", out)
			}
			local := fakeDoctor(t, filepath.Join(t.TempDir(), "must-not-read"))
			local.skipAgentState = true
			local.remoteAgentChecks = func() (api.DoctorReport, error) { return api.DoctorReport{Checks: out}, nil }
			std := pipedStreams("")
			if err := local.main(t.Context(), []string{"--json"}, std.streams); cliutil.Code(err) != cliutil.CheckFailed {
				t.Fatal("discovery failure lost exit 6", err)
			}
			if runtime.GOOS != "windows" {
				var unix checks
				d.readOnlyServer = false
				d.checkRunners(t.Context(), &unix, config.Config{})
				if tc.name != "unavailable" && (unix[0].Message != "runner discovery failed: `ps` did not run" || unix[0].Fix != "make sure ps is on PATH for this user") {
					t.Fatalf("Unix discovery wording changed: %+v", unix)
				}
			}
		})
	}
}

func TestServiceDoctorManagedProcessWording(t *testing.T) {
	d := doctor{readOnlyServer: true, alive: func(context.Context, string) (bool, error) { return true, nil }}
	var out checks
	d.managedRunner(t.Context(), &out, "runner:test", "test", runner.Local{Root: t.TempDir()})
	if len(out) != 1 || out[0].Status != api.CheckWarn || !strings.Contains(out[0].Message, "runner process is running") || strings.Contains(out[0].Message, "run.sh") {
		t.Fatalf("Windows managed-process wording: %+v", out)
	}
}

func TestElevatedDoctorUsesPipeWithoutHomeFallback(t *testing.T) {
	for _, status := range []string{api.CheckOK, api.CheckWarn, api.CheckFail, "pipe refused"} {
		for _, jsonOutput := range []bool{false, true} {
			d := fakeDoctor(t, filepath.Join(t.TempDir(), "must-not-read"))
			d.skipAgentState = true
			d.agentRunning = func(string) bool { t.Fatal("read agent lock"); return false }
			d.list = func(context.Context) ([]runner.Process, error) { t.Fatal("local runner discovery"); return nil, nil }
			calls := 0
			d.remoteAgentChecks = func() (api.DoctorReport, error) {
				calls++
				if status == "pipe refused" {
					return api.DoctorReport{}, errors.New("access to the admin pipe was denied")
				}
				return api.DoctorReport{Checks: []api.DoctorCheck{{Name: "server.auth", Status: status, Message: "service diagnostic", Fix: "retry"}}}, nil
			}
			std := pipedStreams("")
			var args []string
			if jsonOutput {
				args = []string{"--json"}
			}
			err := d.main(t.Context(), args, std.streams)
			want := 0
			if status == api.CheckFail || status == "pipe refused" {
				want = cliutil.CheckFailed
			}
			if cliutil.Code(err) != want || calls != 1 || strings.Contains(std.out.String(), "must-not-read") {
				t.Fatalf("routing/status %s json=%v: %v, %s", status, jsonOutput, err, std.out)
			}
			if jsonOutput {
				var report api.DoctorReport
				if json.Unmarshal(std.out.Bytes(), &report) != nil || report.OK != (want == 0) {
					t.Fatalf("JSON status: %s", std.out)
				}
			}
		}
	}
}

func TestServiceDoctorReadOnlyCredentialCheck(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusForbidden} {
		requests := []string{}
		server := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests = append(requests, r.Method+" "+r.URL.Path)
			switch r.URL.Path {
			case "/healthz":
				w.WriteHeader(http.StatusOK)
			case "/api/agent/v1/credential":
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer asa_TESTTOKEN" {
					t.Error("credential check method/auth")
				}
				w.WriteHeader(status)
			default:
				t.Error("mutating or unexpected request", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
		home := enrolledHome(t, server.URL)
		before, err := os.ReadFile(filepath.Join(home, "agent.json"))
		if err != nil {
			t.Fatal(err)
		}
		d := fakeDoctor(t, home)
		d.readOnlyServer = true
		report := d.agentChecks(t.Context())
		server.Close()
		if strings.Join(requests, ",") != "GET /healthz,GET /api/agent/v1/credential" {
			t.Fatal("unexpected requests", requests)
		}
		want := api.CheckOK
		if status != http.StatusOK {
			want = api.CheckFail
		}
		if checkStatus(t, report, "server.auth") != want || report.OK != (want == api.CheckOK) {
			t.Fatalf("credential status %d: %+v", status, report)
		}
		after, err := os.ReadFile(filepath.Join(home, "agent.json"))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("doctor changed config", err)
		}
		encoded, _ := json.Marshal(report)
		if bytes.Contains(encoded, []byte("asa_TESTTOKEN")) || bytes.Contains(encoded, []byte("asj_")) {
			t.Fatal("credential leaked in diagnostics")
		}
	}
}
