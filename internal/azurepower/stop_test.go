package azurepower

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

const (
	testRequest   = "00000000-0000-4000-8000-000000000009"
	testOperation = "/subscriptions/" + testSub + "/providers/Microsoft.Compute/locations/westus2/operations/00000000-0000-0000-0000-00000000000a"
	operationRef  = testOperation + "?p=FAKE&api-version=2025-04-01"
)

func yes() bool { return true }

func neverLook(t *testing.T) func() bool {
	return func() bool { t.Error("looked, although nothing can be sent"); return true }
}

func wantStop(t *testing.T, got, want StopAnswer) {
	t.Helper()
	if got != want {
		t.Fatalf("answer = %v operation %q, want %v operation %q", got, got.Operation, want, want.Operation)
	}
}

// echo is Azure's own answer to our request: it repeats its id.
func echo(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-ms-return-client-request-id") == "true" {
			w.Header().Set("x-ms-client-request-id", r.Header.Get("x-ms-client-request-id"))
		}
		reply(status, body)(w, r)
	}
}

// another is an answer that repeats the id of some other request.
func another(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-ms-client-request-id", testSub)
		reply(status, body)(w, r)
	}
}

// Whatever Azure answers, one POST reaches it. Only its own refusal of this
// request says that it has no effect.
func TestStopIsSentOnce(t *testing.T) {
	open := func(code string) StopAnswer { return StopAnswer{Sent: true, Code: code} }
	refused := func(code string) StopAnswer { return StopAnswer{Sent: true, Refused: true, Code: code} }
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		want   StopAnswer
	}{
		"accepted":                 {reply(202, ``), open("")},
		"done":                     {reply(200, ``), open("")},
		"401":                      {reply(401, azureError("ExpiredAuthenticationToken")), open(CodeCredential)},
		"401 to this request":      {echo(401, azureError("ExpiredAuthenticationToken")), refused(CodeCredential)},
		"401 without Azure's code": {echo(401, ``), open(CodeCredential)},
		"429":                      {reply(429, azureError("TooManyRequests")), open(CodeRateLimited)},
		"429 to this request":      {echo(429, azureError("TooManyRequests")), open(CodeRateLimited)},
		"403 to this request":      {echo(403, azureError("AuthorizationFailed")), refused(CodeForbidden)},
		"409 to this request":      {echo(409, azureError("OperationNotAllowed")), refused(CodeConflict)},
		"404 that is not Azure's":  {echo(404, ``), open(CodeUnavailable)},
		"408":                      {echo(408, azureError("RequestTimeout")), open(CodeUnavailable)},
		"500":                      {echo(500, azureError("InternalServerError")), open(CodeUnavailable)},
		"503":                      {echo(503, azureError("ServerBusy")), open(CodeUnavailable)},
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", testutil.FakeURL(r)+r.URL.Path)
			w.WriteHeader(307)
		}, open(CodeUnavailable)},
		"lost answer":                {cut, open(CodeUnavailable)},
		"refusal of another request": {another(409, azureError("OperationNotAllowed")), open(CodeConflict)},
		// Azure Resource Manager repeats no id.
		"bad token": {reply(401, azureError("InvalidAuthenticationToken")), refused(CodeCredential)},
		"no role":   {reply(403, azureError("AuthorizationFailed")), refused(CodeForbidden)},
		"locked":    {reply(409, azureError("ScopeLocked")), refused(CodeLocked)},
		"no role, cut off": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			reply(403, azureError("AuthorizationFailed"))(w, r)
			cut(w, r)
		}, open(CodeForbidden)},
		"no role, with an empty id": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-ms-client-request-id", "")
			reply(403, azureError("AuthorizationFailed"))(w, r)
		}, open(CodeForbidden)},
		"our id twice": {func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("x-ms-client-request-id")
			w.Header()["X-Ms-Client-Request-Id"] = []string{id, id}
			reply(409, azureError("OperationNotAllowed"))(w, r)
		}, open(CodeConflict)},
		"locked, with another status":         {reply(403, azureError("ScopeLocked")), open(CodeForbidden)},
		"no role, unreadable":                 {reply(403, `AuthorizationFailed`), open(CodeForbidden)},
		"no role, for another request":        {another(403, azureError("AuthorizationFailed")), open(CodeForbidden)},
		"that code with another status":       {reply(409, azureError("AuthorizationFailed")), open(CodeConflict)},
		"another 403 without an id":           {reply(403, azureError("Example")), open(CodeForbidden)},
		"the VM service's code without an id": {reply(409, azureError("OperationNotAllowed")), open(CodeConflict)},
		"cut refusal": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			echo(409, azureError("OperationNotAllowed"))(w, r)
			cut(w, r)
		}, open(CodeConflict)},
	} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			f.on("POST", testVM+"/deallocate", c.answer)
			looks := 0
			got := client.DeallocateOnce(ctx, testVM, testRequest, func() bool {
				looks++
				if f.tokens() != 1 || len(f.sent()) != 0 {
					t.Error("the last look was not between the sign-in and the request")
				}
				return true
			})
			wantStop(t, got, c.want)
			f.wantSent("POST " + testVM + "/deallocate?" + postQuery)
			if looks != 1 || f.tokens() != 1 || len(f.paused()) != 0 {
				t.Errorf("%d looks, %d sign-ins, pauses %v; want 1, 1, none", looks, f.tokens(), f.paused())
			}
		})
	}
}

func TestStopNotSent(t *testing.T) {
	f, c := newFake(t)
	wantStop(t, c.DeallocateOnce(ctx, testVM, testRequest, func() bool { return false }), StopAnswer{})
	wantStop(t, c.DeallocateOnce(ctx, testVM, "1", neverLook(t)), StopAnswer{Code: CodeInvalid})
	// It ends during the last look: nothing goes out after that.
	ending, cancel := context.WithCancel(ctx)
	wantStop(t, c.DeallocateOnce(ending, testVM, testRequest, func() bool { cancel(); return true }), StopAnswer{Code: CodeUnavailable})
	// No connection at all.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.management = "http://" + l.Addr().String()
	l.Close()
	wantStop(t, c.DeallocateOnce(ctx, testVM, testRequest, yes), StopAnswer{Code: CodeUnavailable})
	if len(f.sent()) != 0 {
		t.Fatalf("sent %v", f.sent())
	}
}

// A server of HTTP/2 that refuses each stream: Go's client sends such a
// request again by itself. A stop must not even speak HTTP/2.
func TestStopIsNotReplayedByHTTP2(t *testing.T) {
	_, c := newFake(t)
	cert := httptest.NewUnstartedServer(nil)
	cert.StartTLS()
	defer cert.Close()
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: cert.TLS.Certificates, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var posts atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go refuseStreams(conn.(*tls.Conn), &posts)
		}
	}()
	roots := x509.NewCertPool()
	roots.AddCert(cert.Certificate())
	c.stops.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	c.management = "https://" + l.Addr().String()
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	wantStop(t, c.DeallocateOnce(short, testVM, testRequest, yes), StopAnswer{Sent: true, Code: CodeUnavailable})
	if n := posts.Load(); n != 1 {
		t.Fatalf("%d requests reached the server, want 1", n)
	}
}

// refuseStreams counts the requests on conn: over HTTP/2 it refuses each
// stream, over HTTP/1 it hangs up.
func refuseStreams(conn *tls.Conn, posts *atomic.Int32) {
	defer conn.Close()
	if conn.Handshake() != nil {
		return
	}
	if conn.ConnectionState().NegotiatedProtocol != "h2" {
		buf := make([]byte, 4096)
		if n, _ := conn.Read(buf); strings.HasPrefix(string(buf[:n]), "POST ") {
			posts.Add(1)
		}
		return
	}
	frame := func(kind byte, stream uint32, payload []byte) {
		head := []byte{0, 0, byte(len(payload)), kind, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(head[5:], stream)
		_, _ = conn.Write(append(head, payload...))
	}
	_, _ = io.ReadFull(conn, make([]byte, 24)) // the preface
	frame(4, 0, nil)                           // SETTINGS
	for {
		head := make([]byte, 9)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		size := int64(head[0])<<16 | int64(head[1])<<8 | int64(head[2])
		if _, err := io.CopyN(io.Discard, conn, size); err != nil {
			return
		}
		if head[3] == 1 { // HEADERS
			posts.Add(1)
			frame(3, binary.BigEndian.Uint32(head[5:]), []byte{0, 0, 0, 7}) // RST_STREAM, REFUSED_STREAM
		}
	}
}

func TestStopKeepsTheOperation(t *testing.T) {
	for name, c := range map[string]struct{ ref, want string }{
		"Azure's":              {operationRef, operationRef},
		"another subscription": {strings.Replace(operationRef, testSub, testTenant, 1), ""},
		"no operation":         {testVM + "?x", ""},
		"a second path":        {testOperation + "/../x?y", ""},
		"too long":             {operationRef + strings.Repeat("a", 9000), ""},
	} {
		f, client := newFake(t)
		f.on("POST", testVM+"/deallocate", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Azure-AsyncOperation", client.management+c.ref)
			w.WriteHeader(202)
		})
		if got := client.DeallocateOnce(ctx, testVM, testRequest, yes); got != (StopAnswer{Sent: true, Operation: c.want}) {
			t.Errorf("%s: %+v, want the operation %q", name, got, c.want)
		}
	}
	f, client := newFake(t)
	f.on("POST", testVM+"/deallocate", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Azure-AsyncOperation", "https://example.com"+operationRef)
		w.WriteHeader(202)
	})
	wantStop(t, client.DeallocateOnce(ctx, testVM, testRequest, yes), StopAnswer{Sent: true})
}

func TestOperation(t *testing.T) {
	end := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	for body, want := range map[string]struct {
		state OperationState
		ended time.Time
	}{
		`{"status":"Succeeded","endTime":"2030-01-02T03:00:00.0000000+00:00"}`: {OperationSucceeded, end},
		`{"status":"Succeeded"}`:                               {OperationSucceeded, time.Time{}},
		`{"status":"Failed","endTime":"2030-01-02T03:00:00Z"}`: {OperationFailed, end},
		`{"status":"Canceled"}`:                                {OperationFailed, time.Time{}},
		`{"status":"InProgress"}`:                              {OperationOpen, time.Time{}},
		`{"status":"Else","endTime":"2030-01-02T03:00:00Z"}`:   {OperationOpen, time.Time{}},
	} {
		f, c := newFake(t)
		f.on("GET", testOperation, reply(200, body))
		if got, ended, err := c.Operation(ctx, testVM, operationRef); err != nil || got != want.state || !ended.Equal(want.ended) {
			t.Errorf("%s: %q at %v, %v, want %+v", body, got, ended, err, want)
		}
		f.wantSent("GET " + operationRef)
	}
	f, c := newFake(t)
	for _, tc := range []struct {
		answer http.HandlerFunc
		code   string
	}{{reply(200, `{}`), CodeUnavailable}, {reply(202, ``), CodeUnavailable}, {reply(404, azureError("NotFound")), CodeNotFound}, {reply(403, azureError("AuthorizationFailed")), CodeForbidden}} {
		f.on("GET", testOperation, tc.answer)
		_, _, err := c.Operation(ctx, testVM, operationRef)
		wantError(t, err, tc.code, true)
	}
	_, _, err := c.Operation(ctx, testVM, testVM)
	wantError(t, err, CodeInvalid, true)
}

func TestHandsoffStartOnce(t *testing.T) {
	for _, status := range []int{202, 401, 403, 307, 429, 503} {
		f, c := newFake(t)
		var calls atomic.Int32
		f.on("POST", testVM+"/start", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.Header.Get("x-ms-client-request-id") != testRequest {
				t.Error("wrong request id")
			}
			w.Header().Set("Location", c.management+testVM+"/start")
			w.Header().Set("Azure-AsyncOperation", c.management+operationRef)
			reply(status, azureError("AuthorizationFailed"))(w, r)
		})
		a := c.StartOnce(t.Context(), testVM, testRequest, yes)
		if !a.Sent || a.Refused || calls.Load() != 1 || (a.Operation == operationRef) != (status == 202) {
			t.Fatalf("%d: %v after %d calls", status, a, calls.Load())
		}
	}
	f, c := newFake(t)
	f.on("POST", testVM+"/start", echo(403, azureError("AuthorizationFailed")))
	if a := c.StartOnce(t.Context(), testVM, testRequest, yes); !a.Refused {
		t.Fatal(a)
	}
}
