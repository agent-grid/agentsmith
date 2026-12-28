package azurepower

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLive asks real Azure what docs/azure-power.md says of a stop. It is
// skipped unless AGENTSMITH_AZURE_LIVE names a file with the settings below and
// AGENTSMITH_AZURE_STEP says what to do. It turns the VM on and off, so give it
// a throwaway one, never a machine that runs jobs. Run it with -count=1, or Go
// may show an earlier result again.
//
// It prints statuses, Azure's codes and yes or no; never a token, an id, a name
// or Azure's reference.
func TestLive(t *testing.T) {
	path := os.Getenv("AGENTSMITH_AZURE_LIVE")
	if path == "" {
		t.Skip("needs a throwaway VM: set AGENTSMITH_AZURE_LIVE")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("the settings can't be read")
	}
	var set struct{ Tenant, Client, Cert, Key, VM string }
	if json.Unmarshal(raw, &set) != nil {
		t.Fatal("the settings are not JSON")
	}
	c, err := New(Config{TenantID: set.Tenant, ClientID: set.Client, CertFile: set.Cert, KeyFile: set.Key})
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport, c.stops.Transport = liveLog{t, c.http.Transport}, liveLog{t, c.stops.Transport}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	stop := func(vm string) StopAnswer {
		id := make([]byte, 16) // a new one each time, as the scaler does
		rand.Read(id)
		id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
		a := c.DeallocateOnce(ctx, vm, fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), func() bool { return true })
		t.Logf("stop: %v, reference usable: %t", a, a.Operation != "")
		return a
	}
	follow := func(a StopAnswer) {
		for began := time.Now(); a.Operation != ""; time.Sleep(5 * time.Second) {
			state, ended, err := c.Operation(ctx, set.VM, a.Operation)
			t.Logf("operation after %s: %q, has an end: %t, error: %v", time.Since(began).Round(time.Second), state, !ended.IsZero(), err)
			if err != nil || state != OperationOpen {
				break
			}
		}
		vm, err := c.Read(ctx, set.VM)
		t.Logf("VM: %s, error: %v", vm.Power, err)
	}
	switch step := os.Getenv("AGENTSMITH_AZURE_STEP"); step {
	case "read":
		vm, err := c.Read(ctx, set.VM)
		t.Logf("VM: %s, error: %v", vm.Power, err)
	case "start":
		t.Logf("start: %v", c.Start(ctx, set.VM, func() {}))
	case "stop": // also a refused one: no role, no such VM
		stop(set.VM)
	case "stop and follow":
		follow(stop(set.VM))
	case "missing VM":
		stop(set.VM + "-none")
	case "bad token":
		c.cached = token{newSecret("not-a-token"), time.Now().Add(time.Hour)}
		stop(set.VM)
	case "busy": // while a start is under way, then twice
		t.Logf("start: %v", c.Start(ctx, set.VM, func() {}))
		first := stop(set.VM)
		stop(set.VM)
		follow(first)
	default:
		t.Fatalf("unknown step %q", step)
	}
}

type liveLog struct {
	t  *testing.T
	to http.RoundTripper
}

func (l liveLog) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.to.RoundTrip(r)
	if err != nil || r.URL.Host != strings.TrimPrefix(managementURL, "https://") {
		return resp, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1)) // so one that is too long stays too long
	resp.Body.Close()
	resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), failing{err})) // a cut-off answer stays one
	id := r.Header.Get("x-ms-client-request-id")
	var names []string // never their values
	for name := range resp.Header {
		if name = strings.ToLower(name); strings.HasPrefix(name, "x-ms-") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	l.t.Logf("%s: %d, code %q, our id repeated: %t, operation header: %t, %v", r.Method, resp.StatusCode, errorCode(body),
		id != "" && strings.EqualFold(resp.Header.Get("x-ms-client-request-id"), id), resp.Header.Get("Azure-AsyncOperation") != "", names)
	return resp, nil
}

// failing ends a body as the real one ended.
type failing struct{ err error }

func (f failing) Read([]byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return 0, io.EOF
}
