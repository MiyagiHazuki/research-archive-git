// Package transaction defines the versioned Push/session contract and its limits.
package transaction

import (
	"errors"
	"time"
)

const (
	LeaseTime              = 30 * time.Minute
	MaxPartBytes           = 8 << 20
	MaxPartObjects         = 8192
	MaxParts               = 4096
	MaxStagedBytesPerOwner = 256 << 20
	MaxOwnerSessions       = 16
	MaxSnapshotObjects     = 1 << 20
)

var (
	ErrInvalid    = errors.New("invalid transaction request")
	ErrNotFound   = errors.New("session or repository not found")
	ErrConflict   = errors.New("session state conflict")
	ErrBusy       = errors.New("concurrent operation in progress")
	ErrIncomplete = errors.New("missing or invalid snapshot dependencies")
)

type Error struct {
	Code    string
	Details map[string]any
}

func (e *Error) Error() string { return e.Code }

type Session struct {
	ID         string  `json:"id"`
	RepoID     string  `json:"repo_id"`
	Operation  string  `json:"operation"`
	BaseHead   *string `json:"base_head"`
	Target     string  `json:"target"`
	State      string  `json:"state"`
	CreatedNS  int64   `json:"created_ns"`
	ExpiresNS  int64   `json:"expires_ns"`
	Result     *string `json:"result"`
	Failure    *string `json:"failure"`
	StorageKey string  `json:"-"`
}
type Create struct {
	BaseHead       *string `json:"base_head"`
	Target         string  `json:"target"`
	IdempotencyKey string  `json:"idempotency_key"`
}
type Seal struct {
	Parts        int    `json:"parts"`
	ManifestHash string `json:"manifest_hash"`
}
type Descriptor struct {
	ID      string `json:"id"`
	Kind    int    `json:"kind"`
	Size    int64  `json:"size"`
	Payload []byte `json:"payload,omitempty"`
}

// AllocatedExtent is backed by a successful fallocate on an open daemon writer.
type AllocatedExtent struct {
	Namespace, ID string
	Bytes         int64
}

type DiskBudget struct {
	SystemAvailable, DataAvailable uint64
	SystemMargin, DataMargin       uint64
	SameDevice                     bool
	Extents                        *[]AllocatedExtent
}
