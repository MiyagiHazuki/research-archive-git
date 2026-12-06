package transaction

import (
	"encoding/json"
	"io"
)

// CommitRecord is permanent even after its snapshot's contents are pruned.
type CommitRecord struct {
	ID       string          `json:"id"`
	Parent   *string         `json:"parent"`
	Root     string          `json:"root"`
	Author   string          `json:"author"`
	TimeNS   int64           `json:"time_ns"`
	Message  string          `json:"message"`
	Summary  json.RawMessage `json:"summary"`
	Retained bool            `json:"retained"`
}
type CommitPage struct {
	Commits []CommitRecord `json:"commits"`
	Next    *string        `json:"next_cursor"`
}
type ManifestPage struct {
	Objects []Descriptor `json:"objects"`
	Next    *string      `json:"next_cursor"`
}
type RestoreRequest struct {
	Commit         string  `json:"commit"`
	BaseHead       *string `json:"base_head"`
	IdempotencyKey string  `json:"idempotency_key"`
}
type ReadSeekCloser interface {
	io.Reader
	io.Seeker
	io.Closer
}
