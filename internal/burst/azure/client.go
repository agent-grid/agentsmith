package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-grid/agentsmith/internal/burst"
)

const (
	// maxBody bounds every answer. A page holds far less.
	maxBody = 8 << 20
	// maxPages ends a list whose pages never do.
	maxPages = 100
)

// unavailable is no usable answer: what was asked may have been done.
var unavailable = &burst.CloudError{Code: burst.CloudUnavailable}

// refused is a request this package won't send.
var refused = &burst.CloudError{Code: burst.CloudRefused, Definite: true}

// url is a resource's address. path starts with a slash and is made of
// checked parts only.
func (p *Provider) url(path, version string) string {
	return p.management + path + "?api-version=" + version
}

// call sends one request to the management host and decodes a 2xx answer
// into dst, unless dst is nil: then the status alone is the answer. A 401
// means nothing was done, so it is sent once more with a new token.
func (p *Provider) call(ctx context.Context, method, address string, body []byte, dst any) *burst.CloudError {
	var status int
	var answer []byte
	used := ""
	for range 2 {
		bearer, failure := p.bearer(ctx, used)
		if failure != nil {
			// Without a token the request itself was never sent.
			return &burst.CloudError{Code: failure.Code, Definite: true}
		}
		used = bearer
		req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
		if err != nil {
			return refused
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
			// Only ever create: never change a VM that is already there.
			req.Header.Set("If-None-Match", "*")
		}
		var ok bool
		status, answer, ok = p.roundTrip(req)
		// A create or delete that was accepted stays so when its body is cut off.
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
	if dst != nil && (status != http.StatusOK || json.Unmarshal(answer, dst) != nil) {
		return unavailable
	}
	return nil
}

func accepted(status int) bool {
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent:
		return true
	}
	return false
}

// roundTrip sends req and reads its whole answer. ok is false when there is
// none, or it is cut off or too big. The error itself is dropped: it can
// hold the URL and what was sent.
func (p *Provider) roundTrip(req *http.Request) (status int, body []byte, ok bool) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "agentsmith")
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, nil, false
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	return resp.StatusCode, body, err == nil && len(body) <= maxBody
}

// classify turns a failed answer into a fixed code.
func classify(status int, body []byte) *burst.CloudError {
	var answer struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &answer) // no code when it is not Azure's JSON
	code := answer.Error.Code
	definite := func(c string) *burst.CloudError { return &burst.CloudError{Code: c, Definite: true} }
	switch {
	case status == http.StatusTooManyRequests:
		return definite(burst.CloudRateLimited)
	case status < 400 || status >= 500 || status == http.StatusRequestTimeout:
		return unavailable
	case isQuota(code, answer.Error.Message):
		return definite(burst.CloudQuota)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return definite(burst.CloudCredential)
	case status == http.StatusNotFound && code == "":
		return unavailable
	case status == http.StatusNotFound && code == "ResourceNotFound":
		// Not ResourceGroupNotFound or SubscriptionNotFound: with those,
		// nothing is known about the resource.
		return definite(burst.CloudNotFound)
	}
	return definite(burst.CloudRefused)
}

// isQuota reports whether the subscription's limit, or a lack of machines of
// this size, is why Azure refused.
// https://learn.microsoft.com/en-us/azure/azure-resource-manager/troubleshooting/error-resource-quota
// https://learn.microsoft.com/en-us/azure/azure-resource-manager/troubleshooting/error-sku-not-available
// https://learn.microsoft.com/en-us/troubleshoot/azure/virtual-machines/windows/allocation-failure
// https://learn.microsoft.com/en-us/troubleshoot/azure/azure-kubernetes/error-codes/publicipcountlimitreached-error
func isQuota(code, message string) bool {
	code = strings.ToLower(code)
	switch code {
	case "quotaexceeded", "resourcequotaexceeded", "skunotavailable", "allocationfailed", "zonalallocationfailed",
		"overconstrainedallocationrequest", "overconstrainedzonalallocationrequest":
		return true
	case "operationnotallowed":
		// Azure's code for the vCPU quota, and for much else.
		return strings.Contains(strings.ToLower(message), "quota")
	}
	return strings.HasSuffix(code, "publicipcountlimitreached")
}

// list reads every page of a collection in the resource group, or fails.
func list[T any](ctx context.Context, p *Provider, kind, version string) ([]T, *burst.CloudError) {
	var out []T
	address := p.url(p.cfg.groupPath()+kind, version)
	for range maxPages {
		var page struct {
			Value *[]T   `json:"value"`
			Next  string `json:"nextLink"`
		}
		if err := p.call(ctx, http.MethodGet, address, nil, &page); err != nil {
			if err.Code == burst.CloudNotFound {
				return nil, refused // a collection is never "not found"
			}
			return nil, err
		}
		if page.Value == nil {
			return nil, unavailable
		}
		out = append(out, *page.Value...)
		if page.Next == "" {
			return out, nil
		}
		var ok bool
		if address, ok = p.nextPage(page.Next); !ok {
			return nil, unavailable
		}
	}
	return nil, unavailable
}

// nextPage is the address of the next page, on the management host whatever
// the link says: the token goes with it.
func (p *Provider) nextPage(link string) (string, bool) {
	base, err := url.Parse(p.management)
	if err != nil {
		return "", false
	}
	next, err := url.Parse(link)
	if err != nil || next.User != nil || next.Scheme != base.Scheme {
		return "", false
	}
	if next.Scheme == "https" {
		next.Host = strings.TrimSuffix(next.Host, ":443")
	}
	if !strings.EqualFold(next.Host, base.Host) {
		return "", false
	}
	next.Host = base.Host
	return next.String(), true
}
