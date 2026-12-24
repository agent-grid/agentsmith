package testutil

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// NewServer is httptest.NewServer for a fake of somebody else's service. Its
// URL has a random first path part that h does not see. Jobs share a machine
// and its loopback ports, so a request meant for a server that had this port
// before can arrive here. It lacks that part: it gets a 404 and a log line, and
// h, which may count or judge what it is asked, never hears of it.
//
// A client that drops the path of its base URL gets the 404 too. To change the
// handler later use SetHandler, not Config.Handler, which would let every
// request in. A link in an answer starts with FakeURL.
func NewServer(t testing.TB, h http.Handler) *httptest.Server {
	t.Helper()
	f := &fake{t: t, prefix: "/fake-" + rand.Text(), h: h}
	s := httptest.NewServer(f)
	f.url = s.URL + f.prefix
	s.URL = f.url
	t.Cleanup(s.Close)
	return s
}

// SetHandler replaces the handler of a server made by NewServer.
func SetHandler(s *httptest.Server, h http.Handler) {
	s.Config.Handler = s.Config.Handler.(*fake).with(h)
}

// Handler is the handler of a server made by NewServer.
func Handler(s *httptest.Server) http.Handler { return s.Config.Handler.(*fake).h }

// FakeURL is the URL of the NewServer server that r came to.
func FakeURL(r *http.Request) string { return r.Context().Value(fakeURL{}).(string) }

type fakeURL struct{}

type fake struct {
	t           testing.TB
	prefix, url string
	h           http.Handler
}

func (f *fake) with(h http.Handler) *fake {
	g := *f
	g.h = h
	return &g
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rest, ok := strings.CutPrefix(r.URL.Path, f.prefix); !ok || rest != "" && rest[0] != '/' {
		f.t.Logf("the fake server ignored a stray %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
		return
	}
	root := func(p string) string {
		p = strings.TrimPrefix(p, f.prefix)
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		return p
	}
	r = r.Clone(context.WithValue(r.Context(), fakeURL{}, f.url))
	r.URL.Path, r.RequestURI = root(r.URL.Path), root(r.RequestURI)
	if r.URL.RawPath != "" {
		r.URL.RawPath = root(r.URL.RawPath)
	}
	f.h.ServeHTTP(w, r)
}
