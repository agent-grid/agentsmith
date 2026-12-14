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
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("unexpected cache or referrer policy for %s", urlPath)
		}
		switch urlPath {
		case "/":
			body := rec.Body.String()
			if !strings.Contains(body, "<title>AgentSmith Cloud</title>") || !strings.Contains(body, `src="/app.js"`) {
				t.Error("unexpected landing page")
			}
			// The static shell must not offer a fallback before discovery.
			if strings.Contains(body, "/auth/") || strings.Contains(body, "<form") {
				t.Error("sign-in controls in static landing page")
			}
		case "/account.js":
			body := rec.Body.String()
			if !strings.Contains(body, "auth/providers") || !strings.Contains(body, "agentgrid") {
				t.Error("embedded dashboard lacks shared sign-in discovery")
			}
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
