package runner

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestProtocolRefusesFrames(t *testing.T) {
	for _, scenario := range []string{"old", "repeat hello", "missing challenge", "wrong challenge", "changed writer", "failed revert", "oversized", "partial", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(time.Second))
			server.SetDeadline(time.Now().Add(100 * time.Millisecond))
			calls, work := 0, false
			failed := errors.New("revert failed")
			done := make(chan error, 1)
			go func() {
				defer server.Close()
				done <- serveAdmin(server, "", adminWriterFunc(func() (string, error) {
					calls++
					if calls == 2 && scenario == "failed revert" {
						return "", failed
					}
					if calls == 2 && scenario == "changed writer" {
						return "other/logon", nil
					}
					return "user/logon", nil
				}), func(context.Context) (runnerList, error) { work = true; return runnerList{}, nil }, func(string, ...any) {})
			}()
			if scenario == "old" {
				_ = writeLine(client, adminRequest{Op: adminList})
			} else if scenario == "partial" {
				_, _ = client.Write([]byte(`{"type":`))
			} else if scenario == "oversized" {
				_, _ = client.Write([]byte(strings.Repeat("x", maxAdminRequest+1)))
			} else {
				_ = writeLine(client, adminHello{Type: "hello"})
				line, err := readLine(client, maxAdminRequest)
				var ready adminReady
				if err != nil || decodeAdmin(line, &ready) != nil {
					t.Fatal("missing ready", err)
				}
				req := adminRequest{Op: adminList, Challenge: ready.Challenge}
				switch scenario {
				case "repeat hello":
					req.Op = "hello"
				case "unknown":
					req.Op = "unknown"
				case "missing challenge":
					req.Challenge = ""
				case "wrong challenge":
					req.Challenge = strings.Repeat("0", 64)
				}
				_ = writeLine(client, req)
			}
			// Drain a possible terminal invalid-operation result.
			_, _ = readLine(client, maxAdminReply)
			err := <-done
			if work {
				t.Fatal("unauthorized dispatch")
			}
			if scenario == "failed revert" && !errors.Is(err, failed) {
				t.Fatal("lost fatal revert error", err)
			}
		})
	}
}

func TestClientIdentityFailureSendsNothing(t *testing.T) {
	for _, reason := range []string{"dead PID", "wrong SID", "SCM PID", "SCM read", "missing install record", "untrusted install record"} {
		t.Run(reason, func(t *testing.T) {
			var conn bytes.Buffer
			_, err := exchangeAdmin(&conn, adminRequest{Op: adminList}, func() error { return errors.New(reason) })
			if !errors.Is(err, errAdminServerIdent) || conn.Len() != 0 {
				t.Fatalf("sent to untrusted peer: %v", err)
			}
		})
	}
}

func TestAdminConsoleCleaning(t *testing.T) {
	s := strings.Repeat("x", 2048) + "\x1b\a\n"
	if len(printable(s)) > 1024 {
		t.Fatal("unbounded output")
	}
	if strings.ContainsAny(printable("\x1b]52;clipboard\a\n\r\t"), "\x1b\a\n\r\t") {
		t.Fatal("console controls survived")
	}
}

type queuedAdminConn struct{ bytes.Buffer }

func (*queuedAdminConn) queued() bool { return true }

func TestProtocolRejectsPipeline(t *testing.T) {
	conn := &queuedAdminConn{}
	_ = writeLine(conn, adminHello{Type: "hello"})
	err := serveAdmin(conn, "", adminWriterFunc(func() (string, error) { return "user/logon", nil }), nil, func(string, ...any) {})
	if err != nil || conn.Len() != 0 {
		t.Fatal("pipelined client received ready", err)
	}
}

func TestClientRechecksBeforeOperation(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	client.SetDeadline(time.Now().Add(time.Second))
	server.SetDeadline(time.Now().Add(time.Second))
	done := make(chan int, 1)
	go func() {
		defer server.Close()
		_, _ = readLine(server, maxAdminRequest)
		_ = writeLine(server, adminReady{Type: "ready", Challenge: strings.Repeat("a", 64)})
		line, _ := readLine(server, maxAdminRequest)
		done <- len(line)
	}()
	checks := 0
	_, err := exchangeAdmin(client, adminRequest{Op: adminList}, func() error {
		checks++
		if checks == 2 {
			return errors.New("service restarted")
		}
		return nil
	})
	client.Close()
	if !errors.Is(err, errAdminServerIdent) || checks != 2 || <-done != 0 {
		t.Fatal("operation sent after restart", err)
	}
}

func TestDuplicateFrameFields(t *testing.T) {
	for _, line := range []string{`{"type":"hello","type":"hello"}`, `{"op":"list","observe":{"name":"a","name":"b"}}`, `{"type":"hello"} {}`} {
		if decodeAdmin([]byte(line), new(adminRequest)) == nil {
			t.Fatal("accepted ambiguous frame")
		}
	}
}
