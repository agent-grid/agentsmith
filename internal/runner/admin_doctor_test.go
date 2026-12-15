package runner

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestDoctorProtocol(t *testing.T) {
	for _, scenario := range []string{"success", "missing challenge", "wrong challenge", "changed writer", "unknown field", "mixed root"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAdminFixture(t)
			before := f.agentJSON(t)
			client, server := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(2 * time.Second))
			server.SetDeadline(time.Now().Add(2 * time.Second))
			calls, work := 0, 0
			done := make(chan error, 1)
			go func() {
				defer server.Close()
				done <- serveAdmin(server, f.home, adminWriterFunc(func() (string, error) {
					calls++
					if calls == 2 && scenario == "changed writer" {
						return "other/logon", nil
					}
					return "user/logon", nil
				}), nil, func(string, ...any) {}, func(ctx context.Context, home string) api.DoctorReport {
					work++
					if home != f.home || ctx.Err() != nil {
						t.Error("invalid service check context")
					}
					return api.DoctorReport{Checks: []api.DoctorCheck{{Name: "server.auth", Status: api.CheckFail, Message: "credential refused"}}}
				})
			}()
			_ = writeLine(client, adminHello{Type: "hello"})
			line, err := readLine(client, maxAdminReply)
			var ready adminReady
			if err != nil || decodeAdmin(line, &ready) != nil {
				t.Fatal("missing ready", err)
			}
			req := adminRequest{Op: adminDoctor, Challenge: ready.Challenge}
			switch scenario {
			case "missing challenge":
				req.Challenge = ""
			case "wrong challenge":
				req.Challenge = strings.Repeat("0", 64)
			case "mixed root":
				req.Root = f.root
			}
			if scenario == "unknown field" {
				_, _ = client.Write([]byte(strings.TrimSuffix(adminRequestLine(req), "}\n") + `,"url":"https://example.com"}` + "\n"))
			} else {
				_ = writeLine(client, req)
			}
			line, readErr := readLine(client, maxAdminReply)
			serveErr := <-done
			if !bytes.Equal(before, f.agentJSON(t)) {
				t.Fatal("doctor mutated agent state")
			}
			if scenario == "success" {
				var reply adminReply
				if readErr != nil || decodeAdmin(line, &reply) != nil || !reply.OK || reply.Doctor == nil || reply.Doctor.OK || len(reply.Doctor.Checks) != 1 || work != 1 {
					t.Fatalf("diagnostic result %s: %v", line, readErr)
				}
			} else if scenario == "mixed root" {
				var reply adminReply
				if readErr != nil || decodeAdmin(line, &reply) != nil || reply.OK || reply.ExitCode != 1 || work != 0 {
					t.Fatalf("mixed doctor payload accepted: %s", line)
				}
			} else if work != 0 || readErr == nil || !errors.Is(serveErr, errAdminDrop) {
				t.Fatalf("refused doctor dispatched: %d, %v, %v", work, readErr, serveErr)
			}
		})
	}
}

func TestDoctorWorkBoundAndCleaning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	started, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := runAdminDoctor(ctx, "", func(context.Context, string) api.DoctorReport {
			close(started)
			<-release
			close(stopped)
			return api.DoctorReport{}
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatal("unbounded doctor", err)
	}
	if _, err := runAdminDoctor(t.Context(), "", func(context.Context, string) api.DoctorReport {
		t.Error("second worker started")
		return api.DoctorReport{}
	}); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatal("worker bound missing", err)
	}
	close(release)
	<-stopped
	// Synchronize with the worker releasing the slot before another request.
	adminDoctorWork <- struct{}{}
	<-adminDoctorWork
	report, err := runAdminDoctor(t.Context(), "", func(context.Context, string) api.DoctorReport {
		checks := make([]api.DoctorCheck, maxDoctorChecks+1)
		for i := range checks {
			checks[i] = api.DoctorCheck{Name: "runner:test", Status: api.CheckWarn, Message: strings.Repeat("x", 2048) + "\x1b\n"}
		}
		return api.DoctorReport{Checks: checks}
	})
	if err != nil || report.OK || len(report.Checks) != maxDoctorChecks || len(report.Checks[0].Message) > 1024 || strings.ContainsAny(report.Checks[0].Message, "\x1b\n") {
		t.Fatalf("unbounded report: %+v, %v", report, err)
	}
}

func TestDoctorInvalidReport(t *testing.T) {
	for _, checks := range [][]api.DoctorCheck{nil, {{Name: "server.auth", Status: "unknown"}}} {
		if _, err := runAdminDoctor(t.Context(), "", func(context.Context, string) api.DoctorReport {
			return api.DoctorReport{OK: true, Checks: checks}
		}); err == nil {
			t.Fatal("invalid status/report accepted")
		}
	}
}

func TestDoctorOversizedResult(t *testing.T) {
	var out bytes.Buffer
	check := func(context.Context, string) api.DoctorReport {
		checks := make([]api.DoctorCheck, maxDoctorChecks)
		for i := range checks {
			text := strings.Repeat(`"`, 1024)
			checks[i] = api.DoctorCheck{Name: "runner:" + text, Status: api.CheckWarn, Message: text, Fix: text}
		}
		return api.DoctorReport{Checks: checks}
	}
	if err := dispatchAdmin(&out, "", adminRequest{Op: adminDoctor}, nil, func(string, ...any) {}, check); err != nil {
		t.Fatal(err)
	}
	var reply adminReply
	if decodeAdmin(bytes.TrimSpace(out.Bytes()), &reply) != nil || reply.OK || reply.Error != "the agent could not return the result" || out.Len() > maxAdminReply {
		t.Fatalf("oversized result was not refused: %s", out.String())
	}
}
