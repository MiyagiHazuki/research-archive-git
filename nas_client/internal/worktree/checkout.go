package worktree

import (
	"errors"

	"rag.local/nas/pkg/objectfmt"
)

var (
	ErrDestination = errors.New("worktree: destination already exists")
	ErrSpace       = errors.New("worktree: insufficient checkout space")
)

type identity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// Checkout is the local switch record. Save it again after Put(".") and
// before Publish. Replay Publish until the baseline is durable, then Cleanup.
// No open descriptors or per-file lists are needed across calls.
type Checkout struct {
	Root     string   `json:"root"`
	Key      string   `json:"key"`
	Stage    string   `json:"stage"`
	Backup   string   `json:"backup"`
	Replace  bool     `json:"replace"`
	ParentID identity `json:"parent_id"`
	StageID  identity `json:"stage_id"`
	GuardID  identity `json:"guard_id"`
	OldID    identity `json:"old_id"`
	Ready    bool     `json:"ready"`
	NewTree  treeMark `json:"new_tree"`
	OldTree  treeMark `json:"old_tree"`

	// Only ancestors awaiting their postorder Put; never resume a partial
	// materialization by appending to directories found on disk.
	pending map[string]identity
	owned   treeMark
	failed  bool
}

type treeMark struct {
	Count int64        `json:"count"`
	Sum   objectfmt.ID `json:"sum"`
}
