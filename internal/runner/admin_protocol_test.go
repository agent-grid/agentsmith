package runner

import (
	"bytes"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUnobserveProtocol(t *testing.T) {
	for _, scenario := range []string{"success", "missing challenge", "wrong challenge", "reused challenge", "changed writer", "unknown field", "duplicate root"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAdminFixture(t)
			before := f.agentJSON(t)
			start := func() (net.Conn, <-chan error) {
				client, server := net.Pipe()
				t.Cleanup(func() { client.Close() })
				client.SetDeadline(time.Now().Add(2 * time.Second))
				server.SetDeadline(time.Now().Add(2 * time.Second))
				done := make(chan error, 1)
				calls := 0
				go func() {
					defer server.Close()
					done <- serveAdmin(server, f.home, adminWriterFunc(func() (string, error) {
						calls++
						if calls == 2 && scenario == "changed writer" {
							return "other/logon", nil
						}
						return "user/logon", nil
					}), nil, func(string, ...any) {})
				}()
				return client, done
			}
			hello := func(client net.Conn) string {
				t.Helper()
				if err := writeLine(client, adminHello{Type: "hello"}); err != nil {
					t.Fatal(err)
				}
				line, err := readLine(client, maxAdminReply)
				var ready adminReady
				if err != nil || decodeAdmin(line, &ready) != nil || ready.Type != "ready" {
					t.Fatal("missing ready", err)
				}
				return ready.Challenge
			}
			var previous string
			if scenario == "reused challenge" {
				client, done := start()
				previous = hello(client)
				client.Close()
				<-done
			}
			client, done := start()
			challenge := hello(client)
			switch scenario {
			case "missing challenge":
				challenge = ""
			case "wrong challenge":
				challenge = strings.Repeat("0", 64)
			case "reused challenge":
				if challenge == previous {
					t.Fatal("challenge repeated")
				}
				challenge = previous
			}
			req := adminRequest{Op: adminUnobserve, Root: filepath.Dir(f.root), Challenge: challenge}
			if scenario == "unknown field" || scenario == "duplicate root" {
				line := strings.TrimSuffix(adminRequestLine(req), "}\n")
				if scenario == "unknown field" {
					line += `,"extra":true}` + "\n"
				} else {
					line += `,"root":"other"}` + "\n"
				}
				_, _ = client.Write([]byte(line))
			} else {
				_ = writeLine(client, req)
			}
			line, readErr := readLine(client, maxAdminReply)
			serveErr := <-done
			if scenario == "success" {
				var reply adminReply
				if readErr != nil || serveErr != nil || decodeAdmin(line, &reply) != nil || !reply.OK || reply.Type != "result" || reply.ExitCode != 0 || reply.Removed == nil || reply.Removed.Name != "seed" {
					t.Fatalf("unobserve result %s: %v, %v", line, readErr, serveErr)
				}
				if bytes.Equal(before, f.agentJSON(t)) {
					t.Fatal("success did not remove entry")
				}
			} else if readErr == nil || !errors.Is(serveErr, errAdminDrop) || !bytes.Equal(before, f.agentJSON(t)) {
				t.Fatalf("refused frame dispatched or replied: %s, %v, %v", line, readErr, serveErr)
			}
		})
	}
}

func TestProtocolRefusesFrames(t *testing.T) {
	for _, scenario := range []string{"old", "non-admin", "unknown field", "repeat hello", "missing challenge", "wrong challenge", "changed writer", "failed revert", "oversized", "partial", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			client.SetDeadline(time.Now().Add(2 * time.Second))
			server.SetDeadline(time.Now().Add(2 * time.Second))
			if scenario == "partial" {
				server.SetDeadline(time.Now().Add(100 * time.Millisecond))
			}
			calls, work := 0, false
			failed := errors.New("revert failed")
			done := make(chan error, 1)
			go func() {
				defer server.Close()
				done <- serveAdmin(server, "", adminWriterFunc(func() (string, error) {
					calls++
					if scenario == "non-admin" {
						return "", nil
					}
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
			} else if scenario == "non-admin" {
				_ = writeLine(client, adminHello{Type: "hello"})
			} else if scenario == "unknown field" {
				_, _ = client.Write([]byte("{\"type\":\"hello\",\"extra\":true}\n"))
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
	for _, reason := range []string{"dead PID", "wrong SID", "SCM PID", "SCM read"} {
		t.Run(reason, func(t *testing.T) {
			var conn bytes.Buffer
			verify := func() error {
				return authenticateAdminServer(func() (adminServerSnapshot, error) {
					s := adminServerSnapshot{alive: true, running: true, serverPID: 42, servicePID: 42, serverUser: "agent", agentUser: "agent", pipe: adminPipeSecurity{owner: "agent", label: adminHighLabel, policy: adminLabelPolicy}}
					switch reason {
					case "dead PID":
						s.alive = false
					case "wrong SID":
						s.serverUser = "other"
					case "SCM PID":
						s.servicePID = 43
					default:
						return adminServerSnapshot{}, errors.New(reason)
					}
					return s, nil
				})
			}
			_, err := exchangeAdmin(&conn, adminRequest{Op: adminList}, verify)
			if !errors.Is(err, errAdminServerIdent) || conn.Len() != 0 {
				t.Fatalf("sent to untrusted peer: %v", err)
			}
		})
	}
}

func TestAdminConsoleCleaning(t *testing.T) {
	s := strings.Repeat("x", 2048) + "\x1b\a\n"
	if len(adminConsoleText(s)) > 1024 {
		t.Fatal("unbounded output")
	}
	if strings.ContainsAny(adminConsoleText("\x1b]52;clipboard\a\n\r\t"), "\x1b\a\n\r\t") {
		t.Fatal("console controls survived")
	}
}

func TestAdminFrameReaderLimits(t *testing.T) {
	for _, extra := range []int{0, 1} {
		line, err := readLine(strings.NewReader(strings.Repeat("x", maxAdminRequest+extra)+"\n"), maxAdminRequest)
		if extra == 0 && (err != nil || len(line) != maxAdminRequest) {
			t.Fatal("limit-sized frame refused", err)
		}
		if extra == 1 && !errors.Is(err, errAdminTooLarge) {
			t.Fatal("oversized frame was not bounded", err)
		}
	}
}

type queuedAdminConn struct{ bytes.Buffer }

func (*queuedAdminConn) queued() bool { return true }

func TestProtocolRejectsPipeline(t *testing.T) {
	conn := &queuedAdminConn{}
	_ = writeLine(conn, adminHello{Type: "hello"})
	err := serveAdmin(conn, "", adminWriterFunc(func() (string, error) { return "user/logon", nil }), nil, func(string, ...any) {})
	if !errors.Is(err, errAdminDrop) || conn.Len() != 0 {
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

type fakeAdminOS struct {
	impersonate bool
	identity    string
	revert      error
	calls       []string
}

func (f *fakeAdminOS) Impersonate() bool {
	f.calls = append(f.calls, "impersonate")
	return f.impersonate
}
func (f *fakeAdminOS) Identity() string { f.calls = append(f.calls, "identity"); return f.identity }
func (f *fakeAdminOS) Revert() error    { f.calls = append(f.calls, "revert"); return f.revert }

func TestWriterAlwaysReverts(t *testing.T) {
	for _, ok := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			os := &fakeAdminOS{impersonate: ok, identity: "user/logon"}
			if fail {
				os.revert = errors.New("failed")
			}
			identity, err := (checkedAdminWriter{os}).Check()
			want := "impersonate,revert"
			if ok {
				want = "impersonate,identity,revert"
			}
			if strings.Join(os.calls, ",") != want || (err != nil) != fail || ((!ok || fail) && identity != "") {
				t.Fatalf("writer: %+v, %q, %v", os, identity, err)
			}
		}
	}
}

func TestChallengeIsConnectionBoundAndSingleUse(t *testing.T) {
	var previous string
	for session := 0; session < 2; session++ {
		client, server := net.Pipe()
		client.SetDeadline(time.Now().Add(time.Second))
		server.SetDeadline(time.Now().Add(time.Second))
		done := make(chan int, 1)
		go func() {
			defer server.Close()
			work := 0
			_ = serveAdmin(server, "", adminWriterFunc(func() (string, error) { return "user/logon", nil }), func(context.Context) (runnerList, error) { work++; return runnerList{}, nil }, func(string, ...any) {})
			done <- work
		}()
		_ = writeLine(client, adminHello{Type: "hello"})
		line, _ := readLine(client, maxAdminRequest)
		var ready adminReady
		if decodeAdmin(line, &ready) != nil || ready.Challenge == previous {
			t.Fatal("challenge not fresh")
		}
		challenge := ready.Challenge
		if session == 1 {
			challenge = previous
		}
		_ = writeLine(client, adminRequest{Op: adminList, Challenge: challenge})
		_, err := readLine(client, maxAdminReply)
		if (err == nil) != (session == 0) {
			t.Fatal("challenge acceptance", err)
		}
		if session == 0 {
			if writeLine(client, adminRequest{Op: adminList, Challenge: challenge}) == nil {
				t.Fatal("second operation accepted")
			}
		}
		if got := <-done; got != 1-session {
			t.Fatal("dispatch count", got)
		}
		previous = ready.Challenge
		client.Close()
	}
}
