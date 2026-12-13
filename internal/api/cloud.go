package api

// CloudExport is a portable history snapshot. Fleet and GitHub use the
// dashboard's report projections, never a raw database or issuer credentials.
type CloudExport struct {
	Version    int    `json:"version"`
	Workspace  string `json:"workspace"`
	ExportedAt int64  `json:"exported_at"`
	Fleet      any    `json:"fleet"`
	GitHub     any    `json:"github"`
}
