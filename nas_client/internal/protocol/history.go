package protocol

import (
	"encoding/json"

	"rag.local/nas/pkg/objectfmt"
)

// ManifestPage is ordered by object ID; a page may be shortened by the
// server's metadata byte budget even if there is a continuation cursor.
type ManifestPage struct {
	Objects    []Descriptor `json:"objects"`
	NextCursor *string      `json:"next_cursor"`
}

// CommitRecord remains in history after its snapshot has been pruned.
type CommitRecord struct {
	ID       objectfmt.ID    `json:"id"`
	Parent   *objectfmt.ID   `json:"parent"`
	Root     objectfmt.ID    `json:"root"`
	Author   string          `json:"author"`
	TimeNS   int64           `json:"time_ns"`
	Message  string          `json:"message"`
	Summary  json.RawMessage `json:"summary"`
	Retained bool            `json:"retained"`
}

type CommitPage struct {
	Commits    []CommitRecord `json:"commits"`
	NextCursor *objectfmt.ID  `json:"next_cursor"`
}

type RestoreRequest struct {
	Commit         objectfmt.ID  `json:"commit"`
	BaseHead       *objectfmt.ID `json:"base_head"`
	IdempotencyKey string        `json:"idempotency_key"`
}
