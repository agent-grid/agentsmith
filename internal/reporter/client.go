package reporter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	errDeviceLimit   = errors.New("workspace owner reached the device limit. Free a slot or check the plan in Cloud, then pair again")
	errAccountDenied = errors.New("Cloud denied pairing. Ask the workspace owner to sign in again, then pair again")
	errStaleReport   = errors.New("stale report; check the device clock and other running reporters")
	errProtocol      = errors.New("unexpected Cloud response; check the origin and reporter version")
	errConnect       = errors.New("could not reach Cloud securely; check the origin, certificate and network")
	errRevoked       = errors.New("Cloud rejected the device credential; check revocation and pair again")
	errExpired       = errors.New("pairing expired or already used; start a new pairing")
)

type failure struct {
	reason     error
	retryAfter time.Duration
}

func (f failure) Error() string { return f.reason.Error() }
func (f failure) Unwrap() error { return f.reason }

// A separate type distinguishes temporary failures from authorization and
// protocol failures. Only polling and observations may be retried.
func retryDelay(err error, base time.Duration) (time.Duration, bool) {
	var f failure
	if !errors.As(err, &f) {
		return 0, false
	}
	// Equal jitter, never below half the backoff. A retry hint can extend
	// the pause but never permanently disable reporting.
	return max(f.retryAfter, base/2+time.Duration(rand.Int64N(int64(base/2)))), true
}

const maxDelay = 5 * time.Minute

func retryAfter(s string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(maxDelay/time.Second))) * time.Second
	}
	if until, err := http.ParseTime(s); err == nil {
		return min(maxDelay, max(0, until.Sub(now)))
	}
	return 0
}

func strictObject(b []byte, v any) bool {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' || !utf8.Valid(b) {
		return false
	}
	// encoding/json otherwise accepts conflicting "state" or "workspace"
	// fields and binds the last one, including case variants.
	fields := json.NewDecoder(bytes.NewReader(b))
	if _, err := fields.Token(); err != nil {
		return false
	}
	seen := make(map[string]bool)
	for fields.More() {
		key, err := fields.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || name != strings.ToLower(name) {
			return false
		}
		seen[name] = true
		var value json.RawMessage
		if fields.Decode(&value) != nil {
			return false
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && dec.Decode(new(any)) == io.EOF
}

// Only an unambiguous Cloud error can establish that a write was rejected.
func cloudErrorCode(body io.Reader) string {
	var reply struct {
		Error string `json:"error"`
	}
	b, err := io.ReadAll(io.LimitReader(body, 257))
	if err != nil || len(b) > 256 || !strictObject(b, &reply) {
		return ""
	}
	return reply.Error
}

// Only callers in this package choose endpoints. Never expose an HTTP
// error, Location, body or header in CLI output.
func (c *cli) post(ctx context.Context, origin, endpoint, bearer string, payload, result any) error {
	if !validOrigin(origin) {
		return errProtocol
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return errProtocol
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/report/v1/"+endpoint, bytes.NewReader(b))
	if err != nil {
		return errProtocol
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	client := *c.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return failure{reason: errConnect}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		const limit = 16 << 10
		body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return failure{reason: errConnect}
		}
		if len(body) > limit || !strictObject(body, result) {
			return errProtocol
		}
		return nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		if endpoint == "heartbeat" {
			return errRevoked
		}
		if endpoint == "confirm" && resp.StatusCode == http.StatusForbidden && cloudErrorCode(resp.Body) == "account_denied" {
			return errAccountDenied
		}
		return errExpired
	case http.StatusConflict:
		if endpoint == "confirm" && cloudErrorCode(resp.Body) == "device_limit" {
			return errDeviceLimit
		}
		if endpoint != "heartbeat" {
			return errExpired
		}
		if cloudErrorCode(resp.Body) == "stale_report" {
			return failure{reason: errStaleReport}
		}
		return failure{reason: errProtocol}
	case http.StatusTooManyRequests, http.StatusRequestTimeout:
		return failure{errors.New("Cloud is busy"), retryAfter(resp.Header.Get("Retry-After"), c.now())}
	default:
		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			return failure{errConnect, retryAfter(resp.Header.Get("Retry-After"), c.now())}
		}
		return errProtocol
	}
}
