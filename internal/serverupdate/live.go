package serverupdate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/upgrade"
)

type runner struct{}

func (runner) Run(ctx context.Context, program string, args ...string) (string, error) {
	return upgrade.RunProgram(ctx, program, args...)
}

// SafeRunner runs programs as `agentsmith upgrade` runs a staged one.
func SafeRunner() Runner { return runner{} }

type httpServer struct{ client *http.Client }

// HTTPServer asks the server at its public address, as `server doctor` does:
// no proxy, no redirect, no credential.
func HTTPServer(rt http.RoundTripper) Server {
	if rt == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		rt = t
	}
	return httpServer{&http.Client{Transport: rt, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (s httpServer) get(ctx context.Context, address string) ([]byte, string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", errors.New("the address is not usable")
	}
	resp, err := s.client.Do(r)
	if err != nil {
		return nil, "", errors.New("no answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := readLimited(resp.Body, 4<<20)
	return data, resp.Header.Get("Content-Type"), err
}

func (s httpServer) Look(ctx context.Context, address string) (out Look, err error) {
	body, _, err := s.get(ctx, address+"/healthz")
	if err != nil {
		return out, err
	}
	out.Healthy = strings.TrimSpace(string(body)) == "ok"
	if body, _, err = s.get(ctx, address+"/api/agent/v1/info"); err != nil {
		return out, err
	}
	var info struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return out, errors.New("its version can't be read")
	}
	out.Version = info.Version
	body, kind, err := s.get(ctx, address+"/")
	if err != nil {
		return out, err
	}
	out.Page = strings.HasPrefix(kind, "text/html") && bytes.Contains(bytes.ToLower(body), []byte("</html>"))
	return out, nil
}
