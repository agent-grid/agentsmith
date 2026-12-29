//go:build !windows

package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/azurepower"
	"github.com/agent-grid/agentsmith/internal/store"
)

const wireOperation = "/subscriptions/00000000-0000-0000-0000-000000000001/providers/Microsoft.Compute/locations/westus2/operations/00000000-0000-0000-0000-00000000000a?p=FAKE"

// wire is Azure behind the real client: what counts is what reaches it.
type wire struct {
	mu        sync.Mutex
	stops     []string // the request id of each POST that came in
	power     string
	operation string // the state of the accepted one
	ended     string // when Azure says that it was over
	noAnswer  int    // the status instead of that state
	cut       bool   // no new connection is made
	answer    http.HandlerFunc
	tokens    int
}

func (w *wire) set(f func()) { w.mu.Lock(); defer w.mu.Unlock(); f() }

func (w *wire) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	answer, power, operation, ended, noAnswer := w.answer, w.power, w.operation, w.ended, w.noAnswer
	stop := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/deallocate")
	if stop {
		w.stops = append(w.stops, r.Header.Get("x-ms-client-request-id"))
	}
	if strings.HasSuffix(r.URL.Path, "/token") {
		w.tokens++
	}
	w.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/token"):
		fmt.Fprint(rw, `{"access_token":"FAKE-TOKEN","expires_in":3600}`)
	case stop:
		answer(rw, r)
	case strings.Contains(r.URL.Path, "/operations/") && noAnswer != 0:
		rw.WriteHeader(noAnswer)
		fmt.Fprint(rw, `{"error":{"code":"Example"}}`)
	case strings.Contains(r.URL.Path, "/operations/"):
		fmt.Fprintf(rw, `{"status":%q,"endTime":%q}`, operation, ended)
	default:
		fmt.Fprintf(rw, `{"id":%q,"tags":{"scaled":"yes"},"properties":{"instanceView":{"statuses":[{"code":"PowerState/%s"}]}}}`, r.URL.Path, power)
	}
}

// onWire is an idle machine whose Azure is a server of its own.
func onWire(t *testing.T, answer http.HandlerFunc) (*liveFixture, *wire) {
	t.Helper()
	w := &wire{power: "running", operation: "InProgress", answer: answer}
	srv := httptest.NewUnstartedServer(w)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := azurepower.Config{TenantID: "00000000-0000-0000-0000-000000000002", ClientID: "00000000-0000-0000-0000-000000000003",
		CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem"),
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // both of Azure's names are this server
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				w.mu.Lock()
				cut := w.cut
				w.mu.Unlock()
				if cut {
					return nil, errors.New("no connection")
				}
				return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
			},
		}}
	for path, block := range map[string]*pem.Block{
		cfg.CertFile: {Type: "CERTIFICATE", Bytes: der},
		cfg.KeyFile:  {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	power, err := azurepower.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := idling(t)
	l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) { return power, nil }
	l.e.srv.scaler.power = nil
	return l, w
}

// wantOpen: one POST came in, the stop is open under its hold, and nothing else
// of the machine may begin.
func (l *liveFixture) wantOpen(w *wire, when string) {
	l.t.Helper()
	w.mu.Lock()
	stops := slices.Clone(w.stops)
	w.mu.Unlock()
	var id string
	if err := l.e.st.DB.QueryRow(`SELECT id FROM scaler_stops WHERE state = 'possibly_sent'`).Scan(&id); err != nil {
		l.t.Fatalf("%s: no open request: %v", when, err)
	}
	if !slices.Equal(stops, []string{id}) {
		l.t.Errorf("%s: POSTs %q, want one of %s", when, stops, id)
	}
	if rows := l.auto(); len(rows) != 1 || rows[0].EndedAt != nil {
		l.t.Errorf("%s: rows %+v", when, rows)
	}
	holds, err := l.e.st.ScalerHolds(l.t.Context())
	if err != nil || len(holds) != 1 || holds[0].Phase != store.HoldSent || holds[0].ActionID == 0 {
		l.t.Errorf("%s: holds %+v, %v", when, holds, err)
	}
}

func hangUp(w http.ResponseWriter, _ *http.Request) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

func azureSays(status int, body string, echo bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if echo {
			w.Header().Set("x-ms-client-request-id", r.Header.Get("x-ms-client-request-id"))
		}
		if status == http.StatusAccepted {
			w.Header().Set("Azure-AsyncOperation", "https://management.azure.com"+wireOperation)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

// Whatever becomes of the request, one POST reaches Azure, and while its effect
// is not certain the stop stays open under its hold: for longer than 15 minutes,
// across a restart, with the scaler off and the machine off the list.
func TestStopReachesAzureOnce(t *testing.T) {
	const failure = `{"error":{"code":"Example"}}`
	for name, answer := range map[string]http.HandlerFunc{
		"401":         azureSays(401, failure, false),
		"429":         azureSays(429, failure, true),
		"503":         azureSays(503, failure, true),
		"lost answer": hangUp,
		"202":         azureSays(202, "", true),
	} {
		t.Run(name, func(t *testing.T) {
			l, w := onWire(t, answer)
			l.minute()
			l.wantOpen(w, "sent")
			for range 3 {
				l.minute()
			}
			l.wantOpen(w, "after the old minute to send again")
			l.restart()
			l.quiet(20 * time.Minute)
			l.minute()
			l.wantOpen(w, "after 20 minutes and a restart")
			l.wantAlerts("stop_slow 1")
			l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`)
			l.look()
			l.wantOpen(w, "while the scaler is off")
			l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"machines":[]}}`)
			l.look()
			l.wantOpen(w, "with the machine off the list")

			w.set(func() { w.power, w.operation = "deallocated", "Succeeded" })
			l.look()
			if state, _ := l.request(); state != store.StopOff || l.auto()[0].Ended != "off" {
				t.Errorf("off: request %s, row %+v", state, l.auto()[0])
			}
			if len(w.stops) != 1 {
				t.Errorf("POSTs %q", w.stops)
			}
		})
	}
}

// Azure's word on exactly this request ends it, and only that.
func TestStopRefusedByAzure(t *testing.T) {
	l, w := onWire(t, azureSays(409, `{"error":{"code":"OperationNotAllowed"}}`, true))
	l.minute()
	if state, reason := l.request(); state != store.StopRefused || reason != "conflict" || len(w.stops) != 1 {
		t.Fatalf("request %s, %s, POSTs %q", state, reason, w.stops)
	}
	if a := l.auto(); len(a) != 1 || a[0].Ended != "failed" || a[0].Error != "conflict" {
		t.Fatalf("rows %+v", a)
	}
	if l.e.srv.scaler.holds.tried[l.id[0]].IsZero() {
		t.Error("it doesn't count for whose turn it is")
	}
	l.minute()
	if got := l.refusal(0, "stop"); got != "stop_failed" {
		t.Errorf("refusal %q", got)
	}
}

// Azure Resource Manager turns a stop away before the VM service sees it, and
// repeats no id. That ends this stop. The machine is left alone for an hour, with
// one warning that says what is missing; the next stop is a new one.
func TestStopTurnedAway(t *testing.T) {
	for _, c := range []struct {
		status             int
		code, reason, text string
	}{
		{401, "InvalidAuthenticationToken", azureCredential, "credential"},
		{403, "AuthorizationFailed", azureForbidden, "deallocate/action"},
		{409, "ScopeLocked", azureLocked, "read-only lock"},
	} {
		l, w := onWire(t, azureSays(c.status, `{"error":{"code":"`+c.code+`"}}`, false))
		l.minute()
		for range 50 { // a lot of decisions, none of which asks Azure again
			l.renewTestToken()
			l.minute()
		}
		if state, reason := l.request(); state != store.StopRefused || reason != c.reason || len(w.stops) != 1 {
			t.Fatalf("%s: request %s, %s, POSTs %q", c.code, state, reason, w.stops)
		}
		if got := l.refusal(0, "stop"); got != "stop_failed" {
			t.Errorf("%s: refusal %q", c.code, got)
		}
		l.wantAlerts("no_effect 1")
		if a := l.warnings(); len(a) != 1 || !strings.Contains(a[0].Text, c.text) {
			t.Errorf("%s: alerts %+v", c.code, a)
		}
		for range 12 {
			l.renewTestToken()
			l.minute()
		}
		if len(w.stops) != 2 || w.stops[0] == w.stops[1] {
			t.Errorf("%s: POSTs %q after an hour, want a second one with its own id", c.code, w.stops)
		}
		var holds int
		if err := l.e.st.DB.QueryRow(`SELECT COUNT(DISTINCT hold_id) FROM scaler_stops WHERE state = 'refused'`).Scan(&holds); err != nil || holds != 2 {
			t.Errorf("%s: two stops under %d holds, %v", c.code, holds, err)
		}
	}
}

// What Azure says of the accepted operation counts for more than the power.
func TestStopFollowsTheOperation(t *testing.T) {
	for _, c := range []struct {
		power, operation string
		noAnswer         int
		state, reason    string
	}{
		{"deallocated", "InProgress", 0, store.StopPossiblySent, ""}, // someone else's stop: ours may still come
		{"running", "InProgress", 0, store.StopPossiblySent, ""},
		{"running", "Failed", 0, store.StopRefused, store.StopOperationFailed},
		{"running", "Canceled", 0, store.StopRefused, store.StopOperationFailed},
		{"running", "Succeeded", 0, store.StopOff, ""}, // and started again since
		// The operation can't be read just now, so ours may still come.
		{"deallocated", "", 0, store.StopPossiblySent, ""},
		{"deallocated", "", 429, store.StopPossiblySent, ""},
		{"deallocated", "", 503, store.StopPossiblySent, ""},
		// It never can: no right to, or no such record any more.
		{"deallocated", "", 403, store.StopOff, ""},
		{"deallocated", "", 404, store.StopOff, ""},
		{"running", "", 403, store.StopPossiblySent, ""},
	} {
		l, w := onWire(t, azureSays(202, "", true))
		l.minute()
		w.set(func() { w.power, w.operation, w.noAnswer = c.power, c.operation, c.noAnswer })
		l.look()
		if state, reason := l.request(); state != c.state || reason != c.reason || len(w.stops) != 1 {
			t.Errorf("%+v: request %s, %s, POSTs %q", c, state, reason, w.stops)
		}
		if c.reason == store.StopOperationFailed {
			if a := l.warnings(); len(a) != 1 || a[0].Code != "no_effect" || !strings.Contains(a[0].Text, "partly off") {
				t.Errorf("%+v: alerts %+v", c, a)
			}
		}
	}
}

// Azure did it, and somebody started the machine again before we looked: it was
// off when Azure says that the operation was over.
func TestStopWasOverBefore(t *testing.T) {
	l, w := onWire(t, azureSays(202, "", true))
	l.minute()
	l.e.advance(2 * time.Minute)
	over := l.e.now().Add(-time.Minute).Truncate(time.Second).UTC()
	w.set(func() { w.power, w.operation, w.ended = "running", "Succeeded", over.Format(time.RFC3339) })
	l.look()
	if a := l.auto(); len(a) != 1 || a[0].Ended != "off" || a[0].ConfirmedAt == nil || !a[0].ConfirmedAt.Equal(over) {
		t.Errorf("rows %+v, want off at %v", a, over)
	}
}

// A failed read while Azure already says stopping leaves no error behind.
func TestStopErrorIsCleared(t *testing.T) {
	l, w := onWire(t, azureSays(202, "", true))
	l.minute()
	w.set(func() { w.power = "deallocating" })
	l.look()
	row := l.auto()[0]
	if err := l.e.st.SetScalerActionError(t.Context(), row.ID, azureCredential); err != nil || row.Stage != store.ScalerStopping {
		t.Fatalf("%v, row %+v", err, row)
	}
	l.look()
	if a := l.auto(); len(a) != 1 || a[0].Error != "" || a[0].EndedAt != nil {
		t.Errorf("rows %+v", a)
	}
	l.wantAlerts()
}

// A crash at each step: a stop that may have been sent is never sent again, and
// one that certainly was not leaves nothing open.
func TestStopCrash(t *testing.T) {
	t.Run("before it is saved", func(t *testing.T) {
		l, w := onWire(t, azureSays(202, "", true))
		l.e.srv.scaler.checking = func(inside bool) {
			if inside {
				l.e.srv.scaler.sendMu.Unlock()
				defer l.e.srv.scaler.sendMu.Lock()
				runtime.Goexit()
			}
		}
		l.scalerFixture.minute()
		l.e.srv.Wait()
		if state, _ := l.request(); state != store.StopPermit || len(w.stops) != 0 {
			t.Fatalf("request %s, POSTs %q", state, w.stops)
		}
		l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"mode":"off"}}`) // no new stop meanwhile
		ctx, stop := context.WithCancel(t.Context())
		srv := l.restart()
		srv.startScaler(ctx)
		stop()
		srv.Wait()
		if state, reason := l.request(); state != store.StopNeverSent || reason != "restart" || len(w.stops) != 0 {
			t.Fatalf("request %s, %s, POSTs %q", state, reason, w.stops)
		}
	})
	t.Run("between saving and sending", func(t *testing.T) {
		l, w := onWire(t, azureSays(202, "", true))
		l.e.srv.scaler.written = runtime.Goexit
		l.scalerFixture.minute()
		l.e.srv.Wait()
		l.e.srv.scaler.written = nil
		for range 3 {
			l.restart()
			l.minute()
		}
		if state, _ := l.request(); state != store.StopPossiblySent || len(w.stops) != 0 {
			t.Fatalf("request %s, POSTs %q", state, w.stops)
		}
	})
	t.Run("before the answer", func(t *testing.T) {
		came := make(chan struct{})
		l, w := onWire(t, func(_ http.ResponseWriter, r *http.Request) { close(came); <-r.Context().Done() })
		base, crash := context.WithCancel(t.Context())
		l.e.srv.scaler.actMu.Lock()
		l.e.srv.scaler.base = base
		l.e.srv.scaler.actMu.Unlock()
		l.scalerFixture.minute()
		<-came
		crash()
		l.e.srv.Wait()
		for range 3 {
			l.e.advance(time.Minute)
			l.restart()
		}
		l.wantOpen(w, "after the crash")
	})
}

// The stop is saved as sent, and then no connection is made: only this call
// knows that nothing went out, and the hold can be used again.
func TestStopWithoutConnection(t *testing.T) {
	l, w := onWire(t, azureSays(202, "", true))
	l.e.srv.scaler.written = func() { w.set(func() { w.cut = true }) }
	l.scalerFixture.minute()
	l.e.srv.Wait()
	if state, reason := l.request(); state != store.StopNeverSent || reason != refusedAzure || len(w.stops) != 0 {
		t.Fatalf("request %s, %s, POSTs %q", state, reason, w.stops)
	}
	holds, err := l.e.st.ScalerHolds(t.Context())
	if err != nil || len(holds) != 1 || holds[0].Phase != store.HoldWanted || holds[0].ActionID != 0 {
		t.Errorf("holds %+v, %v", holds, err)
	}
}

// A stop from before schema v42 has no request: the machine's power alone says
// how it ended, and it is not sent again either.
func TestStopWithoutRequest(t *testing.T) {
	l, w := onWire(t, azureSays(503, `{"error":{"code":"Example"}}`, true))
	l.minute()
	if _, err := l.e.st.DB.Exec(`DELETE FROM scaler_stops`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		l.minute()
	}
	if rows := l.auto(); len(rows) != 1 || rows[0].EndedAt != nil || len(w.stops) != 1 {
		t.Fatalf("rows %+v, POSTs %q", rows, w.stops)
	}
	w.set(func() { w.power = "deallocated" })
	l.look()
	if rows := l.auto(); len(rows) != 1 || rows[0].Ended != "off" || len(w.stops) != 1 {
		t.Errorf("rows %+v, POSTs %q", rows, w.stops)
	}
}

// No sign-in: nothing went out, and that is certain.
func TestStopNeverSent(t *testing.T) {
	l := idling(t)
	l.az.set(func() { l.az.beforePost = func() error { return &azureError{Code: azureCredential, Definite: true} } })
	l.minute()
	l.wantSent()
	if state, reason := l.request(); state != store.StopNeverSent || reason != refusedAzure || len(l.auto()) != 0 {
		t.Fatalf("request %s, %s, rows %+v", state, reason, l.auto())
	}
	// Someone aborts between the last look and the send: the send loses.
	l = idling(t)
	l.e.srv.scaler.checking = func(inside bool) {
		if !inside {
			return
		}
		var id string
		if err := l.e.st.DB.QueryRow(`SELECT id FROM scaler_stops WHERE state = 'permit'`).Scan(&id); err != nil {
			t.Error(err)
		} else if won, err := l.e.st.AbortStop(t.Context(), id, l.e.now(), store.StopByAbort, "job"); err != nil || !won {
			t.Error(won, err)
		}
	}
	l.minute()
	l.wantSent()
	if state, reason := l.request(); state != store.StopNeverSent || reason != "job" {
		t.Fatalf("request %s, %s", state, reason)
	}
}
