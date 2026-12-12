package protocol

import "rag.local/nas/pkg/objectfmt"

// Session contains public v1 fields only. A nil base denotes an empty repository.
type Session struct {
	ID        string        `json:"id"`
	RepoID    string        `json:"repo_id"`
	Operation string        `json:"operation"`
	BaseHead  *objectfmt.ID `json:"base_head"`
	Target    objectfmt.ID  `json:"target"`
	State     string        `json:"state"`
	CreatedNS int64         `json:"created_ns"`
	ExpiresNS int64         `json:"expires_ns"`
	Result    *objectfmt.ID `json:"result"`
	Failure   *string       `json:"failure"`
}

type CreatePush struct {
	BaseHead       *objectfmt.ID `json:"base_head"`
	Target         objectfmt.ID  `json:"target"`
	IdempotencyKey string        `json:"idempotency_key"`
}

type Seal struct {
	Parts        int    `json:"parts"`
	ManifestHash string `json:"manifest_hash"`
}

// Descriptor carries canonical bytes only for structured objects. The bytes
// of a Block travel separately on the binary endpoint.
type Descriptor struct {
	ID      objectfmt.ID   `json:"id"`
	Kind    objectfmt.Kind `json:"kind"`
	Size    int64          `json:"size"`
	Payload []byte         `json:"payload,omitempty"`
}

type MissingPage struct {
	Missing    []objectfmt.ID `json:"missing"`
	NextCursor *string        `json:"next_cursor"`
}
