// Package adminapi contains the wire format shared by ragd and ragctl.
package adminapi

const (
	DefaultSocket = "/run/ragd/admin.sock"
	StatusPath    = "/status"
)

// UptimeSeconds counts completed seconds since this daemon started.
type Status struct {
	UptimeSeconds     int64  `json:"uptime_seconds"`
	Maintenance       bool   `json:"maintenance"`
	ExclusiveAction   string `json:"exclusive_action,omitempty"`
	RemoteConnections int    `json:"remote_connections"`
	RemoteRequests    int    `json:"remote_requests"`
	LocalRequests     int    `json:"local_requests"`
	ConnectionLimit   int    `json:"connection_limit"`
	RequestLimit      int    `json:"request_limit"`
	IOBytesPerSecond  int64  `json:"maintenance_bytes_per_second"`
	MetadataLocked    bool   `json:"metadata_locked"`
	VolumeLocked      bool   `json:"volume_locked"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Details carries structured facts behind a refusal, such as the
	// occupancy that blocks a quota reduction. Never request content.
	Details map[string]any `json:"details,omitempty"`
}

// Envelope is the common response format for local management commands.
type Envelope[T any] struct {
	OK    bool   `json:"ok"`
	Data  *T     `json:"data"`
	Error *Error `json:"error"`
}

type Response = Envelope[Status]
