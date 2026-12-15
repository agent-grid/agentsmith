package reporter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestReporterRefusesRedirects(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/report/v1/heartbeat" {
			t.Error("redirect followed")
			return
		}
		w.Header().Set("Location", "/other")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	c, _ := mockCLI(t)
	c.client = server.Client()
	cfg := pairedConfig()
	cfg.Origin = server.URL
	if err := c.run(t.Context(), cfg, testDeliveryStore(t, c)); !errors.Is(err, errProtocol) || calls.Load() != 1 {
		t.Fatal("redirect not refused")
	}
}

func TestReporterRejectsInstructions(t *testing.T) {
	for _, body := range []string{`{"state":"denied","state":"approved"}`, `{"state":"denied","State":"approved"}`} {
		if strictObject([]byte(body), &api.ReportPollResponse{}) {
			t.Fatal("ambiguous decision accepted")
		}
	}
	for _, data := range []string{`{"command":"run"}`, `{"origin":"https://example.com"}`, `{} {}`, "null", "[]", "{}" + strings.Repeat(" ", 16<<10)} {
		c, out := mockCLI(t)
		c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
		})
		if err := c.run(t.Context(), pairedConfig(), testDeliveryStore(t, c)); !errors.Is(err, errProtocol) || strings.Contains(err.Error()+out.String(), data) {
			t.Fatal("unsafe reply handling")
		}
	}
}

func TestReporterBackoff(t *testing.T) {
	c, out := mockCLI(t)
	var delays []time.Duration
	wait := c.wait
	c.wait = func(ctx context.Context, d time.Duration) error {
		delays = append(delays, d)
		return wait(ctx, d)
	}
	var last int64
	calls := 0
	c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
		var h api.ReportHeartbeat
		if json.NewDecoder(r.Body).Decode(&h) != nil || h.Discovery != "unknown" || len(h.Runners) != 0 || h.SentAt <= last {
			t.Fatal("stale or excessive report")
		}
		last = h.SentAt
		calls++
		switch calls {
		case 1, 2, 6:
			return nil, errors.New("do not print")
		case 3:
			resp, _ := reportResponse(429, nil)
			resp.Header.Set("Retry-After", "18446744073709551615")
			return resp, nil
		case 4:
			return reportResponse(503, nil)
		case 5:
			return reportResponse(200, struct{}{})
		default:
			return reportResponse(403, nil)
		}
	})
	if err := c.run(t.Context(), pairedConfig(), testDeliveryStore(t, c)); !errors.Is(err, errRevoked) || len(delays) != 6 {
		t.Fatal("wrong termination")
	}
	for i, base := range []time.Duration{2 * interval, 4 * interval, maxDelay, 16 * interval, interval, 2 * interval} {
		if delays[i] < base/2 || delays[i] > base {
			t.Fatal("incorrect retry bounds")
		}
	}
	if delays[2] != maxDelay || delays[4] != interval || strings.Contains(out.String(), "do not print") || strings.Count(out.String(), "Reporting paused") != 2 {
		t.Fatal("backoff or diagnostic leak")
	}
	now := c.now().UTC().Truncate(time.Second)
	if retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute {
		t.Fatal("HTTP date ignored")
	}
}

func TestReporterClockRollback(t *testing.T) {
	c, _ := mockCLI(t)
	calls := 0
	c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return reportResponse(200, struct{}{})
	})
	n := 0
	c.wait = func(context.Context, time.Duration) error {
		n++
		if n == 3 {
			return context.Canceled
		}
		return nil
	}
	if err := c.run(t.Context(), pairedConfig(), testDeliveryStore(t, c)); err != nil || calls != 1 {
		t.Fatal("repeated timestamp sent")
	}
}

func TestReporterClockCorrection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		rejected bool
	}{
		{"stale", 409, `{"error":"stale_report"}`, true},
		{"lost response", 0, "", false},
		{"unavailable", 503, `{"error":"stale_report"}`, false},
		{"unknown conflict", 409, `{}`, false},
		{"ambiguous conflict", 409, `{"error":"other","error":"stale_report"}`, false},
		{"oversized conflict", 409, `{"error":"stale_report"}` + strings.Repeat(" ", 256), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := mockCLI(t)
			start := c.now().Unix()
			// After the jump, repeat the accepted time before sampling fresh data.
			offsets := []int64{0, 3600, 0, 15, 3615}
			i := 0
			c.now = func() time.Time { return time.Unix(start+offsets[i], 0) }
			c.wait = func(context.Context, time.Duration) error {
				i++
				if i == len(offsets) {
					return context.Canceled
				}
				return nil
			}
			var sent []int64
			c.client.Transport = reportTransport(func(r *http.Request) (*http.Response, error) {
				var h api.ReportHeartbeat
				if json.NewDecoder(r.Body).Decode(&h) != nil {
					t.Fatal("invalid sample")
				}
				sent = append(sent, h.SentAt-start)
				if i != 1 {
					return reportResponse(200, struct{}{})
				}
				if tc.status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			want := []int64{0, 3600, 3615}
			if tc.rejected {
				want = []int64{0, 3600, 15, 3615}
			}
			if err := c.run(t.Context(), pairedConfig(), testDeliveryStore(t, c)); err != nil || !slices.Equal(sent, want) {
				t.Fatalf("sent offsets %v, want %v", sent, want)
			}
		})
	}
}
