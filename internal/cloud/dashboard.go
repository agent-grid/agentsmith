package cloud

import (
	"bytes"
	"io/fs"
	"net/http"
	"path"
	"time"

	"github.com/agent-grid/agentsmith/web"
)

// Only Cloud assets and the shared brand/design primitives belong here.
// In particular neither the private dashboard nor its demo is a fallback.
func mountDashboard(m *http.ServeMux) {
	types := map[string]string{
		".html":  "text/html; charset=utf-8",
		".js":    "text/javascript; charset=utf-8",
		".css":   "text/css; charset=utf-8",
		".svg":   "image/svg+xml",
		".woff2": "font/woff2",
	}
	add := func(source fs.FS, file, route string) {
		content, err := fs.ReadFile(source, file)
		if err != nil {
			panic("missing embedded dashboard asset")
		}
		mime := types[path.Ext(file)]
		m.HandleFunc("GET "+route, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mime)
			http.ServeContent(w, r, file, time.Time{}, bytes.NewReader(content))
		})
	}
	add(web.Cloud, "cloud/index.html", "/{$}")
	for _, name := range []string{"cloud.css", "app.js", "ui.js", "fleet.js", "setup.js", "account.js", "github.js"} {
		add(web.Cloud, "cloud/"+name, "/"+name)
	}
	for _, name := range []string{"brand/favicon.svg", "brand/fonts.css", "brand/tokens.css", "js/dom.js", "js/icons/lucide.js"} {
		add(web.Static, "static/"+name, "/"+name)
	}
	fonts, err := fs.Glob(web.Static, "static/brand/fonts/*.woff2")
	if err != nil || len(fonts) == 0 {
		panic("missing embedded dashboard fonts")
	}
	for _, file := range fonts {
		add(web.Static, file, "/brand/fonts/"+path.Base(file))
	}
}
