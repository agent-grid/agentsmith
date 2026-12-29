package azurepower

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// maxBody bounds every answer. A VM with its instance view is far smaller.
const maxBody = 1 << 20

// op is one of the calls this package can send.
type op int

const (
	opRead op = iota
	opStart
	opDeallocate
	opSchedule
)

// call is a request on one VM: its resource id, then suffix and query. That of
// opSchedule goes to scheduleID instead.
type call struct {
	method, suffix, query string
}

// calls is every request the management host can get from this package.
// There is no create, no delete and no powerOff (a VM stopped that way keeps
// its hardware and its bill). TestCalls holds the same list.
//
// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/get?view=rest-compute-2025-04-01
// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/start?view=rest-compute-2025-04-01
// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/deallocate?view=rest-compute-2025-04-01
var calls = map[op]call{
	opRead:       {http.MethodGet, "", "&$expand=instanceView"},
	opStart:      {http.MethodPost, "/start", ""},
	opDeallocate: {http.MethodPost, "/deallocate", ""},
	opSchedule:   {http.MethodGet, "", ""},
}

// readPauses are the waits before a read is sent again: three sends at most.
var readPauses = []time.Duration{500 * time.Millisecond, 2 * time.Second}

// do sends one call for one VM. Only a read is sent again when there was no
// usable answer; a start goes out once, or twice after a 401.
// A deallocate has its own way: DeallocateOnce.
func (c *Client) do(ctx context.Context, o op, vmID string, dst any, dispatched func()) *Error {
	k, known := calls[o]
	if !known || o == opDeallocate || !validVMID(vmID) {
		return &Error{Code: CodeInvalid, Definite: true}
	}
	if now := c.now(); now.Before(c.cert.notBefore) || !now.Before(c.cert.notAfter) {
		return &Error{Code: CodeCredential, Definite: true}
	}
	address := c.management + vmID + k.suffix + "?api-version=" + computeVersion + k.query
	if o == opSchedule {
		address = c.management + scheduleID(vmID) + "?api-version=" + scheduleVersion
	}
	if k.method != http.MethodGet {
		return c.once(ctx, k.method, address, dst, dispatched)
	}
	var failure *Error
	for i := 0; ; i++ {
		failure = c.once(ctx, k.method, address, dst, nil)
		if failure != nil {
			// A read changes nothing, whatever became of it.
			failure = &Error{Code: failure.Code, Definite: true}
		}
		if failure == nil || failure.Code != CodeUnavailable || i == len(readPauses) || !c.sleep(ctx, readPauses[i]) {
			return failure
		}
	}
}

// once sends a request to the management host and decodes a 200 answer into
// dst, unless dst is nil: then the status alone is the answer. A 401 means
// nothing was done, so it is sent once more with a new token.
func (c *Client) once(ctx context.Context, method, address string, dst any, dispatched func()) *Error {
	unavailable := &Error{Code: CodeUnavailable}
	var status int
	var answer []byte
	used := ""
	for range 2 {
		bearer, failure := c.bearer(ctx, used)
		if failure != nil {
			return failure
		}
		used = bearer
		req, failure := c.request(ctx, method, address, bearer)
		if failure != nil {
			return failure
		}
		if dispatched != nil && ctx.Err() == nil {
			dispatched()
			dispatched = nil // a 401 can cause a second POST
		}
		var ok bool
		status, _, answer, ok = roundTrip(c.http, req)
		// What was accepted stays so when its body is cut off.
		if !ok && (dst != nil || !accepted(status)) {
			return unavailable
		}
		if status != http.StatusUnauthorized {
			break
		}
	}
	if !accepted(status) {
		return classify(status, answer)
	}
	if dst == nil {
		return nil
	}
	// A new value each time: half of a bad answer must not stay for the next.
	next := reflect.New(reflect.TypeOf(dst).Elem())
	if status != http.StatusOK || json.Unmarshal(answer, next.Interface()) != nil {
		return unavailable
	}
	reflect.ValueOf(dst).Elem().Set(next.Elem())
	return nil
}

// request is the only place that builds one for the management host.
func (c *Client) request(ctx context.Context, method, address, bearer string) (*http.Request, *Error) {
	req, err := http.NewRequestWithContext(ctx, method, address, http.NoBody)
	if err != nil {
		return nil, &Error{Code: CodeInvalid, Definite: true}
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	return req, nil
}

func accepted(status int) bool {
	return status == http.StatusOK || status == http.StatusAccepted
}

// roundTrip sends req and reads its whole answer. ok is false when there is
// none (status 0), or it is cut off or too big. The error itself is dropped: it can
// hold the URL and what was sent.
func roundTrip(client *http.Client, req *http.Request) (status int, header http.Header, body []byte, ok bool) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agentsmith")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, false
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	return resp.StatusCode, resp.Header, body, err == nil && len(body) <= maxBody
}

// errorCode is the code in Azure's JSON of a failure, "" when it is none.
func errorCode(body []byte) string {
	var answer struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	return answer.Error.Code
}

// classify turns a failed answer of the management host into a fixed code.
func classify(status int, body []byte) *Error {
	code := errorCode(body)
	definite := func(code string) *Error { return &Error{Code: code, Definite: true} }
	switch {
	case status == http.StatusTooManyRequests:
		return definite(CodeRateLimited)
	case status < 400 || status >= 500 || status == http.StatusRequestTimeout:
		return &Error{Code: CodeUnavailable}
	case status == http.StatusUnauthorized:
		return definite(CodeCredential)
	case status == http.StatusForbidden:
		return definite(CodeForbidden)
	case status == http.StatusNotFound && code == "":
		// Not Azure's own answer: nothing is known about the VM.
		return &Error{Code: CodeUnavailable}
	case status == http.StatusNotFound && strings.Contains(strings.ToLower(code), "subscription"):
		// The sign-in does not see the subscription: that says nothing about the VM.
		return definite(CodeForbidden)
	case status == http.StatusNotFound:
		return definite(CodeNotFound)
	case status == http.StatusConflict:
		return definite(CodeConflict)
	}
	return definite(CodeInvalid)
}
