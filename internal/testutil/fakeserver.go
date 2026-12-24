package testutil

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
// request in. A link or redirect to this server starts with FakeURL: a client
// that follows one without the random part would only get the 404, and a test
// that must catch it following would pass. Such a Location or
// Link header fails the test; links in a body are not checked.
func NewServer(t testing.TB, h http.Handler) *httptest.Server {
	t.Helper()
	f := &fake{t: t, prefix: "/fake-" + rand.Text(), h: h}
	s := httptest.NewUnstartedServer(f)
	// Set before it starts: the race detector sees no order between this and a
	// request from another process, such as curl.
	f.url = "http://" + s.Listener.Addr().String() + f.prefix
	s.Start()
	s.URL = f.url
	t.Cleanup(s.Close)
	return s
}

// SetHandler replaces the handler of a server made by NewServer.
func SetHandler(s *httptest.Server, h http.Handler) {
	f := s.Config.Handler.(*fake)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.h = h
}

// Handler is the handler of a server made by NewServer.
func Handler(s *httptest.Server) http.Handler { return s.Config.Handler.(*fake).handler() }

// FakeURL is the URL of the NewServer server that r came to.
func FakeURL(r *http.Request) string { return r.Context().Value(fakeURL{}).(string) }

type fakeURL struct{}

type fake struct {
	t           testing.TB
	prefix, url string

	mu sync.Mutex
	h  http.Handler
}

func (f *fake) handler() http.Handler {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h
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
	f.handler().ServeHTTP(w, r)
	for _, v := range append(w.Header().Values("Location"), w.Header().Values("Link")...) {
		if f.losesPrefix(v) {
			f.t.Errorf("the fake server sent the link %q: start it with testutil.FakeURL(r)", v)
		}
	}
}

// losesPrefix reports whether a Location or Link names a path of this server
// without the random part.
func (f *fake) losesPrefix(v string) bool {
	v = strings.ReplaceAll(v, f.url, "FAKE")
	return strings.HasPrefix(v, "/") || strings.Contains(v, "</") || strings.Contains(v, strings.TrimSuffix(f.url, f.prefix))
}
