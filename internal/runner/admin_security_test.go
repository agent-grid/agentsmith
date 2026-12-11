package runner

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"
)

func TestPipeObjectAuthentication(t *testing.T) {
	for _, fault := range []string{"wrong owner", "missing owner", "missing label", "Medium", "System", "NW only", "NR only", "read failure"} {
		for _, second := range []bool{false, true} {
			t.Run(fault+map[bool]string{false: "/hello", true: "/operation"}[second], func(t *testing.T) {
				checks := 0
				verify := func() error {
					checks++
					return authenticateAdminServer(func() (adminServerSnapshot, error) {
						// All process checks pass, including the stale creator PID
						// reused by a live, correctly configured agent process.
						s := adminServerSnapshot{alive: true, running: true, serverPID: 42, servicePID: 42, serverUser: "agent", agentUser: "agent",
							pipe: adminPipeSecurity{owner: "agent", label: adminHighLabel, policy: adminLabelPolicy}}
						if second && checks == 1 {
							return s, nil
						}
						switch fault {
						case "wrong owner":
							s.pipe.owner = "squatter"
						case "missing owner":
							s.pipe.owner = ""
						case "missing label":
							s.pipe.label = ""
						case "Medium":
							s.pipe.label = "S-1-16-8192"
						case "System":
							s.pipe.label = "S-1-16-16384"
						case "NW only":
							s.pipe.policy = 1
						case "NR only":
							s.pipe.policy = 2
						case "read failure":
							return adminServerSnapshot{}, errors.New("descriptor query failed")
						}
						return s, nil
					})
				}
				if !second {
					var conn bytes.Buffer
					_, err := exchangeAdmin(&conn, adminRequest{Op: adminList}, verify)
					if !errors.Is(err, errAdminServerIdent) || conn.Len() != 0 {
						t.Fatal("hello sent to untrusted object", err)
					}
					return
				}
				client, server := net.Pipe()
				defer client.Close()
				client.SetDeadline(time.Now().Add(time.Second))
				server.SetDeadline(time.Now().Add(time.Second))
				done := make(chan int, 1)
				go func() {
					defer server.Close()
					_, _ = readLine(server, maxAdminRequest)
					_ = writeLine(server, adminReady{Type: "ready", Challenge: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
					line, _ := readLine(server, maxAdminRequest)
					done <- len(line)
				}()
				_, err := exchangeAdmin(client, adminRequest{Op: adminList}, verify)
				client.Close()
				if !errors.Is(err, errAdminServerIdent) || checks != 2 || <-done != 0 {
					t.Fatal("operation sent after object mismatch", err)
				}
			})
		}
	}
}

func TestCreatedPipeLabelReadback(t *testing.T) {
	for _, label := range []adminPipeSecurity{{}, {label: adminHighLabel, policy: 1}, {label: adminHighLabel, policy: adminLabelPolicy}} {
		err := checkCreatedAdminPipe(func() (adminPipeSecurity, error) { return label, nil })
		if (err == nil) != label.highReadWrite() {
			t.Fatal("label readback acceptance", err)
		}
	}
	if checkCreatedAdminPipe(func() (adminPipeSecurity, error) { return adminPipeSecurity{}, errors.New("query failed") }) == nil {
		t.Fatal("failed readback accepted")
	}
}
