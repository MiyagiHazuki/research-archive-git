package adminapi

// AuditEntry is a public summary of a local management decision. Target is
// a validated resource identifier. It is never a request body or a bearer.
type AuditEntry struct {
	TimeNS  int64  `json:"time_ns"`
	UID     uint32 `json:"uid"`
	GID     uint32 `json:"gid"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Outcome string `json:"outcome"`
}
