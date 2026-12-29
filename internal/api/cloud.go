package api

// CloudExport is a portable history snapshot. Fleet and GitHub use the
// dashboard's report projections with authority checked at serialization.
// Provider outages allow fleet-only downloads without any repository data.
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

// CloudSelectRepos replaces the watched set only for the displayed owner
// selection. An empty list clears visible watches only. Hidden watches stay
// intact. A missing list is invalid.
type CloudSelectRepos struct {
	IDs     []int64 `json:"ids"`
	Version string  `json:"selection_version"`
}

// CloudDisconnect requires the displayed version for an installation owner.
// A viewer may only remove their own grant and sends an empty object.
type CloudDisconnect struct {
	Version string `json:"selection_version,omitempty"`
}
