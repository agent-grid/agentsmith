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

// CloudWorkspaces binds an account deletion confirmation to the inventory
// displayed by the browser. The version is a precondition only.
type CloudWorkspaces struct {
	Workspaces      []CloudWorkspace `json:"workspaces"`
	DeletionVersion string           `json:"deletion_version"`
}

type CloudWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

type CloudDeleteAccount struct {
	DeletionVersion string `json:"deletion_version"`
}
