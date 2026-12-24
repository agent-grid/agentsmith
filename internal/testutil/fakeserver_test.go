package testutil

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestNewServerHidesStrayRequests(t *testing.T) {
	var got []string
	s := NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.EscapedPath()+" "+r.RequestURI)
	}))
	origin := "http://" + s.Listener.Addr().String()
	for _, tc := range []struct {
		url    string
		status int
	}{
		{s.URL, 200},
		{s.URL + "/", 200},
		{s.URL + "/repos/acme%2Fweb?page=2", 200},
		{s.URL + "?q=1", 200},
		{origin, 404},
		{origin + "/repos/acme/web", 404},
		{s.URL + "x/repos", 404},
	} {
		resp, err := http.Get(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Errorf("%s: %d, want %d", tc.url, resp.StatusCode, tc.status)
		}
	}
	want := "/ /|/ /|/repos/acme%2Fweb /repos/acme%2Fweb?page=2|/ /?q=1"
	if g := strings.Join(got, "|"); g != want {
		t.Errorf("the handler got %s, want %s", g, want)
	}
}

type countErrors struct {
	testing.TB
	n int
}

func (c *countErrors) Errorf(string, ...any) { c.n++ }

func TestNewServerRefusesLinksWithoutItsPath(t *testing.T) {
	for _, tc := range []struct {
		header, value string // SELF is FakeURL, ORIGIN the same without the path
		errors        int
	}{
		{"Location", "/elsewhere", 1},
		{"Location", "ORIGIN/elsewhere", 1},
		{"Location", "SELF/elsewhere", 0},
		{"Location", "https://example.com/elsewhere", 0},
		{"Link", `</runs?page=2>; rel="next"`, 1},
		{"Link", `<ORIGIN/runs?page=2>; rel="next"`, 1},
		{"Link", `<SELF/runs?page=2>; rel="next"`, 0},
		{"Link", `<SELF/runs?page=2>; rel="next", </runs?page=9>; rel="last"`, 1},
	} {
		c := &countErrors{TB: t}
		s := NewServer(c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(tc.header, strings.NewReplacer("SELF", FakeURL(r), "ORIGIN", "http://"+r.Host).Replace(tc.value))
		}))
		resp, err := http.Get(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		s.Close() // waits for the handler
		if c.n != tc.errors {
			t.Errorf("%s: %s: %d errors, want %d", tc.header, tc.value, c.n, tc.errors)
		}
	}
}

func TestSetHandlerKeepsStrayRequestsOut(t *testing.T) {
	s := NewServer(t, http.NotFoundHandler())
	calls := 0
	SetHandler(s, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	for _, u := range []string{s.URL, "http://" + s.Listener.Addr().String()} {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if calls != 1 {
		t.Errorf("the new handler was called %d times, want 1", calls)
	}
}
