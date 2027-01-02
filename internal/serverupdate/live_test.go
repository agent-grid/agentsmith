//go:build !windows

package serverupdate

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// roundTrip answers requests without a network.
type roundTrip func(*http.Request) (int, string, http.Header)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	code, body, h := f(r)
	if code == 0 {
		return nil, errors.New("refused")
	}
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestGitHub(t *testing.T) {
	to := ""
	var asked []string
	src := GitHub(roundTrip(func(r *http.Request) (int, string, http.Header) {
		asked = append(asked, r.URL.String())
		if r.Header.Get("Authorization") != "" {
			t.Error("a login was sent")
		}
		switch {
		case r.URL.Host == "api.github.com":
			return 200, `[{"tag_name":"v0.2.1"},{"tag_name":"v0.2.2","draft":true},{"tag_name":"v0.2.3","prerelease":true},{"tag_name":"v0.3.0-rc.1"},{"tag_name":"nightly"},{"tag_name":"v0.2.0"}]`, nil
		case r.URL.Host == "github.com":
			return 302, "", http.Header{"Location": {to}}
		}
		return 200, "file", nil
	}))
	list, err := src.List(t.Context())
	if err != nil || strings.Join(list, " ") != "v0.2.1 v0.2.0" {
		t.Errorf("%v %v", list, err)
	}
	to = "https://storage.example.com/x"
	body, err := src.Open(t.Context(), "v0.2.1", "checksums.txt")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(body); string(data) != "file" {
		t.Errorf("%q", data)
	}
	if asked[1] != "https://github.com/agent-grid/agentsmith/releases/download/v0.2.1/checksums.txt" {
		t.Errorf("asked %v", asked)
	}
	to = "http://storage.example.com/x"
	if _, err := src.Open(t.Context(), "v0.2.1", "checksums.txt"); err == nil {
		t.Error("an open way was taken")
	}
	to = "https://github.com/again"
	if _, err := src.Open(t.Context(), "v0.2.1", "checksums.txt"); err == nil {
		t.Error("an endless way was taken")
	}
	if _, err := src.Open(t.Context(), "../../x", "checksums.txt"); err == nil {
		t.Error("that is no release")
	}
}

func TestReadLimited(t *testing.T) {
	if b, err := readLimited(bytes.NewReader(make([]byte, 10)), 10); err != nil || len(b) != 10 {
		t.Error(err)
	}
	if _, err := readLimited(bytes.NewReader(make([]byte, 11)), 10); err == nil {
		t.Error("too much was read")
	}
}

func TestLook(t *testing.T) {
	pages := map[string]string{"/healthz": "ok\n", "/api/agent/v1/info": `{"version":"v0.2.1"}`, "/": "<!doctype html><html></html>"}
	s := HTTPServer(roundTrip(func(r *http.Request) (int, string, http.Header) {
		body, ok := pages[r.URL.Path]
		if !ok {
			return 302, "", http.Header{"Location": {"/"}}
		}
		h := http.Header{}
		if r.URL.Path == "/" {
			h.Set("Content-Type", "text/html; charset=utf-8")
		}
		return 200, body, h
	}))
	look := func() Look { l, _ := s.Look(t.Context(), "http://127.0.0.1:7878"); return l }
	if l := look(); l != (Look{Healthy: true, Version: "v0.2.1", Page: true}) {
		t.Errorf("%+v", l)
	}
	pages["/"] = "<html>half"
	if look().Page {
		t.Error("half a page is good")
	}
	pages["/healthz"] = "no"
	if look().Healthy {
		t.Error("healthy")
	}
	delete(pages, "/api/agent/v1/info")
	if _, err := s.Look(t.Context(), "http://127.0.0.1:7878"); err == nil {
		t.Error("a redirect is an answer")
	}
}

// The real clock of this machine: it goes on, and it is not the time of day.
func TestSystemClock(t *testing.T) {
	c := SystemClock()
	id, up, err := c.Boot()
	if err != nil || id == "" || up <= 0 || up > 10*365*24*time.Hour {
		t.Fatalf("%v %v", up, err)
	}
	again, later, err := c.Boot()
	if err != nil || again != id || later < up {
		t.Errorf("%v then %v, %v", up, later, err)
	}
	if c.Elapsed() < 0 || c.Sleep(t.Context(), 0) != nil {
		t.Error("the clock does not run")
	}
}

func TestLocalDisk(t *testing.T) {
	dir := t.TempDir()
	dev, free, err := LocalDisk{}.Free(dir)
	if err != nil || free == 0 {
		t.Fatal(free, err)
	}
	w := newWorld(t)
	r, err := LocalData{Dir: w.data}.Do(t.Context(), Request{Op: OpSpace})
	if err != nil || r.Free == 0 || r.Size == 0 {
		t.Fatalf("%+v %v", r, err)
	}
	// Both name a disk the same way, or one disk would count as two.
	if other, _, _ := (LocalDisk{}).Free(w.data); other != r.Dev {
		t.Errorf("%d and %d", other, r.Dev)
	}
	_ = dev
	if _, _, err := (LocalDisk{}).Free(dir + "/no"); !os.IsNotExist(err) {
		t.Error(err)
	}
}
