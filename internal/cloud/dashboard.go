package cloud

import "net/http"

// Replaced by the embedded dashboard in the UI change. There is intentionally
// no fallback to the private server or its login, demo, installer or API.
func mountDashboard(m *http.ServeMux) {
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { fail(w, 503, "dashboard_unavailable") })
}
