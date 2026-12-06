package adminapi

// OperationPath carries a named management operation in a POST on the local
// socket. The server validates the fixed action and its fields independently.
const OperationPath = "/operations/"

type OperationRequest struct {
	User       string `json:"user,omitempty"`
	Repo       string `json:"repo,omitempty"` // repository name, relative to User
	Session    string `json:"session,omitempty"`
	State      string `json:"state,omitempty"`
	LimitBytes *int64 `json:"limit_bytes,omitempty"`
	MaxObjects *int64 `json:"max_objects,omitempty"`
	DryRun     bool   `json:"dry_run,omitempty"`
	Confirm    bool   `json:"confirm,omitempty"`
}

// Impact reports the durable resources within the scope of a change. A
// preview is computed from the same target as execution but changes nothing.
type Impact struct {
	Action       string `json:"action"`
	User         string `json:"user"`
	Repo         string `json:"repo,omitempty"`
	Session      string `json:"session,omitempty"`
	Repositories int64  `json:"repositories"`
	Snapshots    int64  `json:"snapshots"`
	Sessions     int64  `json:"active_sessions"`
	Leases       int64  `json:"leases"`
	DryRun       bool   `json:"dry_run"`
}
