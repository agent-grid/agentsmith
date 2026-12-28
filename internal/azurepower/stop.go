package azurepower

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// A stop is one POST, never two (SPEC.md §3.10 "One request per stop"). A
// second one that comes late could turn off a machine that is on again and
// works. So nothing here, nor in Go's HTTP client, sends it again: not after a
// 401, not on a kept connection that closed, not after a redirect.

// StopAnswer is what became of the one request of DeallocateOnce.
type StopAnswer struct {
	// Sent: it may have reached Azure. False only when it certainly did not.
	Sent bool
	// Refused: Azure refused this very request, so it has no effect and never
	// will. False when there is any doubt.
	Refused bool
	// Code is why it failed, "" when Azure accepted it.
	Code string
	// Operation is Azure's reference to what it accepted, for Operation; ""
	// when it gave none. It can hold a signature: store it, never log it.
	Operation string
}

// Format leaves the operation out for every verb.
func (a StopAnswer) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{sent:%t refused:%t code:%s}", a.Sent, a.Refused, a.Code)
}

// DeallocateOnce asks Azure at most once to stop the VM and give up its
// hardware. It gets the token first, so that no sign-in comes between look and
// the request, then calls look, and sends only when look says true. requestID
// is a GUID that names this request at Azure.
//
// look has to record that the request may have been sent before it says true.
func (c *Client) DeallocateOnce(ctx context.Context, vmID, requestID string, look func() bool) StopAnswer {
	return c.powerOnce(ctx, opDeallocate, vmID, requestID, look)
}

// StartOnce uses the same single POST transport as a stop. Only a refusal
// tied to this request is conclusive for a start.
func (c *Client) StartOnce(ctx context.Context, vmID, requestID string, look func() bool) StopAnswer {
	return c.powerOnce(ctx, opStart, vmID, requestID, look)
}

func (c *Client) powerOnce(ctx context.Context, action op, vmID, requestID string, look func() bool) StopAnswer {
	k := calls[action]
	if !validVMID(vmID) || !uuidRE.MatchString(requestID) {
		return StopAnswer{Code: CodeInvalid}
	}
	if now := c.now(); now.Before(c.cert.notBefore) || !now.Before(c.cert.notAfter) {
		return StopAnswer{Code: CodeCredential}
	}
	bearer, failure := c.bearer(ctx, "")
	if failure != nil {
		return StopAnswer{Code: failure.Code}
	}
	var reached atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { reached.Store(true) }})
	req, failure := c.request(traced, k.method, c.management+vmID+k.suffix+"?api-version="+computeVersion+k.query, bearer)
	if failure != nil {
		return StopAnswer{Code: failure.Code}
	}
	req.Header.Set("x-ms-client-request-id", requestID)
	req.Header.Set("x-ms-return-client-request-id", "true")
	if !look() {
		return StopAnswer{}
	}
	status, header, body, ok := roundTrip(c.stops, req)
	if status == 0 {
		// Without a connection not a byte of it left this machine.
		return StopAnswer{Sent: reached.Load(), Code: CodeUnavailable}
	}
	answer := StopAnswer{Sent: true}
	if accepted(status) {
		if ids := header.Values("x-ms-client-request-id"); action == opStart && (len(ids) > 1 || len(ids) == 1 && !strings.EqualFold(ids[0], requestID)) {
			return StopAnswer{Sent: true, Code: CodeUnavailable}
		}
		if ref, found := strings.CutPrefix(header.Get("Azure-AsyncOperation"), c.management); found && validOperation(vmID, ref) {
			answer.Operation = ref
		}
		return answer
	}
	refused := classify(status, body)
	answer.Code = refused.Code
	// A proxy or a gateway can answer too, and an answer can be about another
	// request. The VM service says its code and repeats our id; what stands in
	// front of it says one of a few codes and no id. A 429 does not say how far
	// the request came.
	code, ids := errorCode(body), header.Values("x-ms-client-request-id")
	ours := len(ids) == 1 && strings.EqualFold(ids[0], requestID)
	if code == "ScopeLocked" && status == http.StatusConflict {
		answer.Code = CodeLocked
	}
	answer.Refused = ok && status != http.StatusTooManyRequests && refused.Definite && code != "" && (ours || action == opDeallocate && len(ids) == 0 && turnedAway[code] == status)
	return answer
}

// turnedAway are the refusals of Azure Resource Manager, which looks at the
// token, the role and the locks before it hands a request to the VM service. It
// does not repeat our id (tried, docs/azure-power.md).
var turnedAway = map[string]int{
	"InvalidAuthenticationToken": http.StatusUnauthorized,
	"AuthorizationFailed":        http.StatusForbidden,
	"ScopeLocked":                http.StatusConflict,
}

// onlyOnce makes t send a request once: HTTP/2 sends one again by itself when
// the server closes the connection or refuses the stream.
func onlyOnce(t *http.Transport) *http.Transport {
	t.DisableKeepAlives = true
	t.ForceAttemptHTTP2 = false
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = nil
	}
	return t
}

// OperationState is what Azure says of one accepted request.
type OperationState string

const (
	OperationSucceeded OperationState = "succeeded"
	// OperationFailed: it ended without having been done, or was canceled.
	OperationFailed OperationState = "failed"
	// OperationOpen: it is not over, whatever else Azure calls it.
	OperationOpen OperationState = "open"
)

// Operation is what became of an accepted request, by the reference in its
// StopAnswer, and when it ended, zero when Azure doesn't say.
// https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/async-operations
func (c *Client) Operation(ctx context.Context, vmID, ref string) (state OperationState, ended time.Time, err error) {
	if !validVMID(vmID) || !validOperation(vmID, ref) {
		return "", ended, &Error{Code: CodeInvalid, Definite: true}
	}
	if now := c.now(); now.Before(c.cert.notBefore) || !now.Before(c.cert.notAfter) {
		return "", ended, &Error{Code: CodeCredential, Definite: true}
	}
	var answer struct {
		Status  string `json:"status"`
		EndTime string `json:"endTime"`
	}
	if err := c.once(ctx, http.MethodGet, c.management+ref, &answer, nil); err != nil {
		return "", ended, &Error{Code: err.Code, Definite: true}
	}
	ended, _ = time.Parse(time.RFC3339, answer.EndTime)
	switch strings.ToLower(answer.Status) {
	case "succeeded":
		return OperationSucceeded, ended, nil
	case "failed", "canceled":
		return OperationFailed, ended, nil
	case "":
		return "", ended, &Error{Code: CodeUnavailable, Definite: true}
	}
	return OperationOpen, time.Time{}, nil
}

var operationRE = regexp.MustCompile(`(?i)^/subscriptions/([^/?]+)/providers/Microsoft\.Compute/locations/[a-z0-9]+/operations/[0-9a-f-]{36}\?[\x21\x24-\x7e]*$`)

// validOperation reports whether ref is a compute operation of the VM's own
// subscription and safe to append to the management host.
func validOperation(vmID, ref string) bool {
	m, vm := operationRE.FindStringSubmatch(ref), vmRE.FindStringSubmatch(vmID)
	return len(ref) <= 8192 && m != nil && vm != nil && strings.EqualFold(m[1], vm[1])
}
