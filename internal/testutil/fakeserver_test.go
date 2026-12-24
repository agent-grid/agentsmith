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
