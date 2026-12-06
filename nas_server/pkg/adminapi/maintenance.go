package adminapi

// MaintenancePath is served only on the local administrator socket.
const MaintenancePath = "/maintenance/"

type MaintenanceRequest struct {
	Backup  string `json:"backup,omitempty"`
	Dest    string `json:"dest,omitempty"`
	After   string `json:"after,omitempty"`
	User    string `json:"user,omitempty"`
	Job     string `json:"job,omitempty"`
	State   string `json:"state,omitempty"`
	Since   string `json:"since,omitempty"`
	Action  string `json:"action,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Deep    bool   `json:"deep,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
	Confirm bool   `json:"confirm,omitempty"`
}

// Bytes is the logical volume examined. ReclaimedBytes counts the allocated
// bytes actually removed; preview uses CandidateBytes without unlinking.
type MaintenanceProgress struct {
	Phase          string `json:"phase"`
	Scanned        int64  `json:"scanned"`
	Bytes          int64  `json:"bytes"`
	Candidates     int64  `json:"candidates"`
	CandidateBytes int64  `json:"candidate_bytes"`
	Reclaimed      int64  `json:"reclaimed"`
	ReclaimedBytes int64  `json:"reclaimed_bytes"`
	Problems       int64  `json:"problems"`
}

// DiagnosticCheck is the text and JSON rendering of one observed subsystem.
type DiagnosticCheck struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type Job struct {
	ID              string              `json:"id"`
	Action          string              `json:"action"`
	State           string              `json:"state"`
	User            string              `json:"user,omitempty"`
	StartedNS       int64               `json:"started_ns"`
	FinishedNS      *int64              `json:"finished_ns"`
	CancelRequested bool                `json:"cancel_requested"`
	Progress        MaintenanceProgress `json:"progress"`
	Error           string              `json:"error,omitempty"`
}
