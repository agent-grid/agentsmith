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
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/version"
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
	if resp.StatusCode == http.StatusUpgradeRequired {
		return resp.StatusCode, readUpgradeRequired(resp.Body)
	}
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

// maxUpgradeRequiredBody bounds how much of a 426 body the agent reads.
const maxUpgradeRequiredBody = 4 << 10

// upgradeRequiredError is a 426 from the server. Known is false when the body
// was missing, too long or malformed: the request still counts as refused,
// with the details unknown. Reason and ServerVersion are already checked
// (version.Untrusted) and safe to log.
type upgradeRequiredError struct {
	Known         bool
	Reason        string // agent_too_old | agent_too_new | unknown
	ServerVersion string
	ProtocolMin   int
	ProtocolMax   int
}

func (e *upgradeRequiredError) Error() string {
	return "server requires an agent upgrade (HTTP 426)"
}

func readUpgradeRequired(body io.Reader) error {
	refused := &upgradeRequiredError{Reason: "unknown", ServerVersion: "unknown"}
	data, err := io.ReadAll(io.LimitReader(body, maxUpgradeRequiredBody+1))
	if err != nil || len(data) > maxUpgradeRequiredBody {
		return refused
	}
	var reply api.UpgradeRequired
	if json.Unmarshal(data, &reply) != nil || reply.Error.Code != "upgrade_required" {
		return refused
	}
	refused.Known = true
	switch reply.Reason {
	case api.ReasonAgentTooOld, api.ReasonAgentTooNew:
		refused.Reason = reply.Reason
	}
	refused.ServerVersion = version.Untrusted(reply.Server.Version)
	if reply.Server.ProtocolMin >= 0 && reply.Server.ProtocolVersion >= reply.Server.ProtocolMin && reply.Server.ProtocolVersion < 1<<20 {
		refused.ProtocolMin, refused.ProtocolMax = reply.Server.ProtocolMin, reply.Server.ProtocolVersion
	}
	return refused
}

// sameServer reports whether a and b name the same server: equal scheme,
// host (case-insensitive; IP literals in canonical form), effective port and
// path, a trailing slash aside.
func sameServer(a, b *url.URL) bool {
	if !strings.EqualFold(a.Scheme, b.Scheme) || canonicalHost(a.Hostname()) != canonicalHost(b.Hostname()) {
		return false
	}
	if effectivePort(a) != effectivePort(b) {
		return false
	}
	return strings.TrimSuffix(a.EscapedPath(), "/") == strings.TrimSuffix(b.EscapedPath(), "/")
}

func canonicalHost(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" {
		return addr.Unmap().String()
	}
	return strings.ToLower(host)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil {
			return port
		}
		return strconv.Itoa(n)
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}
