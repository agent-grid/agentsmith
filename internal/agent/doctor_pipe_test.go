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
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runner"
)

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
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
