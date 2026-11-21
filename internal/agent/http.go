package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

type client struct {
	http  *http.Client
	plain *http.Client
}

func newClient() client {
	standard := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	direct := *standard
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	direct.Transport = transport
	return client{http: standard, plain: &direct}
}

func parseServerURL(raw string, allowHTTP bool) (*url.URL, error) {
	base, err := url.Parse(raw)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Opaque != "" ||
		base.ForceQuery || base.RawQuery != "" || base.Fragment != "" ||
		(base.Scheme != "https" && base.Scheme != "http") {
		return nil, errors.New("server URL must be an HTTP(S) URL without credentials, query or fragment")
	}
	if base.Scheme == "http" && !allowHTTP {
		host := base.Hostname()
		addr, _ := netip.ParseAddr(host)
		if !strings.EqualFold(host, "localhost") && !addr.Unmap().IsLoopback() {
			return nil, errors.New("plain HTTP to a non-loopback server requires --allow-http")
		}
	}
	return base, nil
}

func (c client) request(ctx context.Context, base *url.URL, path, token string, body, result any) (int, error) {
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		method = http.MethodPost
		data, err := json.Marshal(body)
		if err != nil {
			return 0, errors.New("cannot encode request")
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.JoinPath(path).String(), reader)
	if err != nil {
		return 0, errors.New("cannot create server request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	transport := c.http
	if base.Scheme == "http" {
		transport = c.plain
	}
	resp, err := transport.Do(req)
	if err != nil {
		return 0, errors.New("server request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("server returned HTTP %d", resp.StatusCode)
	}
	if result != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(result); err != nil {
			return resp.StatusCode, errors.New("invalid server response")
		}
	}
	return resp.StatusCode, nil
}
