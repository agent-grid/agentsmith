package cloud

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCloudDashboardAssets(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	for urlPath, want := range map[string]string{
		"/": "text/html", "/app.js": "text/javascript", "/cloud.css": "text/css",
		"/account.js": "text/javascript", "/ui.js": "text/javascript", "/setup.js": "text/javascript",
		"/github.js": "text/javascript", "/fleet.js": "text/javascript",
		"/js/dom.js": "text/javascript", "/js/icons/lucide.js": "text/javascript",
		"/brand/fonts.css": "text/css", "/brand/tokens.css": "text/css",
		"/brand/fonts/ibm-plex-sans-400.woff2": "font/woff2", "/brand/favicon.svg": "image/svg+xml",
	} {
		req := httptest.NewRequest("GET", s.Config.Origin+urlPath, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), want) || rec.Body.Len() == 0 {
			t.Errorf("missing asset or incorrect MIME type for %s", urlPath)
		}
		if urlPath == "/" && !strings.Contains(rec.Body.String(), "<title>AgentSmith Cloud</title>") {
			t.Error("unexpected landing page")
		}
	}
	for _, p := range []string{"/index.html", "/js/", "/js/app.js", "/static/index.html", "/brand/", "/demo", "/dl/", "/install.sh", "/api/ui/login", "/debug/pprof/"} {
		req := httptest.NewRequest("GET", s.Config.Origin+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 404 {
			t.Errorf("unexpected route %s", p)
		}
	}
}
