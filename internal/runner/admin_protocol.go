package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// Check identifies the last frame's writer and reverts before returning.
// An error means the OS thread is unusable: the caller must end it locked.
type adminWriter interface{ Check() (string, error) }
type adminWriterFunc func() (string, error)

func (f adminWriterFunc) Check() (string, error) { return f() }

type adminServerSnapshot struct {
	alive, running        bool
	serverPID, servicePID uint32
	serverUser, agentUser string
	pipe                  adminPipeSecurity
}

func authenticateAdminServer(read func() (adminServerSnapshot, error)) error {
	s, err := read()
	if err != nil || !s.alive || s.agentUser == "" || s.pipe.owner != s.agentUser || !s.pipe.highReadWrite() {
		return errAdminServerIdent
	}
	return checkAdminServer(s.serverPID, s.servicePID, s.running, s.serverUser, s.agentUser)
}

type adminHello struct {
	Type string `json:"type"`
}
type adminReady struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
}

// Apply the same bound and console cleaning to every agent-written string,
// including fields only emitted by --json.
func cleanAdminReply(reply *adminReply) {
	reply.Type = adminConsoleText(reply.Type)
	reply.Error = adminConsoleText(reply.Error)
	if reply.Doctor != nil {
		for i := range reply.Doctor.Checks {
			c := &reply.Doctor.Checks[i]
			c.Name = adminConsoleText(c.Name)
			c.Status = adminConsoleText(c.Status)
			c.Message = adminConsoleText(c.Message)
			c.Fix = adminConsoleText(c.Fix)
		}
	}
	if reply.Removed != nil {
		reply.Removed.Name = adminConsoleText(reply.Removed.Name)
	}
	for i := range reply.Orders {
		reply.Orders[i] = adminConsoleText(reply.Orders[i])
	}
	for i := range reply.Runners {
		r := &reply.Runners[i]
		r.Root = adminConsoleText(r.Root)
		r.State = adminConsoleText(r.State)
		r.Name = adminConsoleText(r.Name)
		r.Scope = adminConsoleText(r.Scope)
		r.RootHash = adminConsoleText(r.RootHash)
		r.IdentitySource = adminConsoleText(r.IdentitySource)
		r.ServiceScopeHint = adminConsoleText(r.ServiceScopeHint)
		r.ServiceState = adminConsoleText(r.ServiceState)
		r.Version = adminConsoleText(r.Version)
		r.Drain = adminConsoleText(r.Drain)
		for j := range r.Labels {
			r.Labels[j] = adminConsoleText(r.Labels[j])
		}
		for j := range r.Exposed {
			r.Exposed[j] = adminConsoleText(r.Exposed[j])
		}
	}
}

func decodeAdmin(line []byte, dst any) error {
	if err := uniqueAdminJSON(json.NewDecoder(bytes.NewReader(line))); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("invalid frame")
	}
	return nil
}

func serveAdmin(conn io.ReadWriter, home string, writer adminWriter, list func(context.Context) (runnerList, error), logf func(string, ...any), doctor ...AdminDoctor) error {
	line, err := readLine(conn, maxAdminRequest)
	if err != nil {
		return errAdminDrop
	}
	identity, err := writer.Check()
	if err != nil {
		return err
	}
	if identity == "" {
		return errAdminDrop
	}
	var hello adminHello
	if decodeAdmin(line, &hello) != nil || hello.Type != "hello" {
		return errAdminDrop
	}
	if q, ok := conn.(interface{ queued() bool }); ok && q.queued() {
		return errAdminDrop
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return errAdminDrop
	}
	challenge := hex.EncodeToString(nonce[:])
	if writeLine(conn, adminReady{Type: "ready", Challenge: challenge}) != nil {
		return errAdminDrop
	}
	line, err = readLine(conn, maxAdminRequest)
	if err != nil {
		return errAdminDrop
	}
	next, err := writer.Check()
	if err != nil {
		return err
	}
	if next != identity {
		return errAdminDrop
	}
	var req adminRequest
	if decodeAdmin(line, &req) != nil || req.Challenge != challenge {
		return errAdminDrop
	}
	if q, ok := conn.(interface{ queued() bool }); ok && q.queued() {
		return errAdminDrop
	}
	// There is no receive loop: this consumes the connection's only challenge.
	return dispatchAdmin(conn, home, req, list, logf, doctor...)
}

// verify pins and checks the server before either client write.
func exchangeAdmin(conn io.ReadWriter, req adminRequest, verify ...func() error) (adminReply, error) {
	check := func() error {
		if len(verify) != 0 {
			return verify[0]()
		}
		return nil
	}
	if check() != nil {
		return adminReply{}, errAdminServerIdent
	}
	if writeLine(conn, adminHello{Type: "hello"}) != nil {
		return adminReply{}, errors.New("the agent service did not reply; check the agent log")
	}
	line, err := readLine(conn, maxAdminRequest)
	var ready adminReady
	if err != nil || decodeAdmin(line, &ready) != nil || ready.Type != "ready" || len(ready.Challenge) != 64 {
		return adminReply{}, errors.New("the agent service did not reply with ready; check the local elevation and client/service versions")
	}
	if _, err := hex.DecodeString(ready.Challenge); err != nil {
		return adminReply{}, errors.New("invalid ready from the agent service")
	}
	if check() != nil {
		return adminReply{}, errAdminServerIdent
	}
	req.Challenge = ready.Challenge
	if writeLine(conn, req) != nil {
		return adminReply{}, errors.New("could not send the admin request")
	}
	line, err = readLine(conn, maxAdminReply)
	var reply adminReply
	if err != nil || decodeAdmin(line, &reply) != nil || reply.Type != "result" || reply.ExitCode < 0 || reply.ExitCode > 2 || reply.OK != (reply.ExitCode == 0) {
		return adminReply{}, errors.New("invalid result from the agent service")
	}
	cleanAdminReply(&reply)
	if reply.ExitCode != 0 {
		err := errors.New(reply.Error)
		if reply.ExitCode == 2 {
			return reply, cliutil.Wrap(cliutil.Usage, err)
		}
		return reply, err
	}
	return reply, nil
}

// Reject duplicate keys at every nesting depth, rather than accepting the
// last spelling of a security-sensitive field as encoding/json normally does.
func uniqueAdminJSON(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return errors.New("duplicate frame field")
			}
			seen[name] = true
			if err := uniqueAdminJSON(d); err != nil {
				return err
			}
		}
	case '[':
		for d.More() {
			if err := uniqueAdminJSON(d); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid frame")
	}
	_, err = d.Token()
	return err
}

// The OS boundary keeps the revert ordering testable on every platform.
// The pipe server owns the OS-thread lock across reads and these calls.
type adminImpersonation interface {
	Impersonate() bool
	Identity() string
	Revert() error
}
type checkedAdminWriter struct{ os adminImpersonation }

func (w checkedAdminWriter) Check() (string, error) {
	identity := ""
	if w.os.Impersonate() {
		identity = w.os.Identity()
	}
	if w.os.Revert() != nil {
		return "", errors.New("could not stop impersonating an admin pipe client")
	}
	return identity, nil
}

var errAdminDrop = errors.New("admin session dropped")

// Bound and clean every string crossing from the agent into an elevated
// console, without changing the direct macOS/Linux command output.
func adminConsoleText(s string) string {
	var clean strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || !unicode.IsPrint(r) {
			r = ' '
		}
		if clean.Len()+utf8.RuneLen(r) > 1024 {
			break
		}
		clean.WriteRune(r)
	}
	return clean.String()
}
