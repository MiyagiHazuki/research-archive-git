// Package protocol defines the JSON contract for the v1 remote API.
package protocol

import (
	"regexp"

	"rag.local/nas/pkg/objectfmt"
)

const (
	DefaultListLimit = 100
	MaxListLimit     = 256
)

var (
	repoIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	namePattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// ValidRepoID also validates repository list cursors.
func ValidRepoID(id string) bool { return repoIDPattern.MatchString(id) }

// ValidName reports whether name is a v1 repository or account name.
func ValidName(name string) bool { return namePattern.MatchString(name) }

type Chunking struct {
	Profile        string `json:"profile"`
	WholeFileBytes int64  `json:"whole_file_bytes"`
	MinBytes       int64  `json:"min_bytes"`
	TargetBytes    int64  `json:"target_bytes"`
	MaxBytes       int64  `json:"max_bytes"`
}

type Capabilities struct {
	ProtocolVersion        int      `json:"protocol_version"`
	ObjectFormatVersion    int      `json:"object_format_version"`
	TransfersEnabled       bool     `json:"transfers_enabled"`
	MaxRequestBodyBytes    int      `json:"max_request_body_bytes"`
	MaxManifestPartBytes   int      `json:"max_manifest_part_bytes"`
	MaxManifestDescriptors int      `json:"max_manifest_descriptors"`
	MaxManifestParts       int      `json:"max_manifest_parts"`
	MaxBlockBytes          int      `json:"max_block_bytes"`
	MaxSnapshotObjects     int      `json:"max_snapshot_objects"`
	MaxStagedBytes         int      `json:"max_staged_bytes"`
	MaxSessions            int      `json:"max_sessions"`
	LeaseSeconds           int      `json:"lease_seconds"`
	MaxMetadataObjectBytes int64    `json:"max_metadata_object_bytes"`
	DefaultListLimit       int      `json:"default_list_limit"`
	MaxListLimit           int      `json:"max_list_limit"`
	Chunking               Chunking `json:"chunking"`
}

type Quota struct {
	LimitBytes      int64  `json:"limit_bytes"`
	UsedBytes       int64  `json:"used_bytes"`
	ReservedBytes   int64  `json:"reserved_bytes"`
	AvailableBytes  int64  `json:"available_bytes"`
	MaxObjects      *int64 `json:"max_objects"`
	UsedObjects     int64  `json:"used_objects"`
	ReservedObjects int64  `json:"reserved_objects"`
}

// Language is both the profile response and the update body. A null value
// clears the account preference; the key must always be present.
type Language struct {
	Language *string `json:"language"`
}

type Repo struct {
	ID    string        `json:"id"`
	Name  string        `json:"name"`
	Owner string        `json:"owner"`
	Head  *objectfmt.ID `json:"head"`
}

type RepoList struct {
	Repos      []Repo  `json:"repos"`
	NextCursor *string `json:"next_cursor"`
}

type Head struct {
	Head *objectfmt.ID `json:"head"`
}

type CreateRepo struct {
	Name string `json:"name"`
}

// Impact.Repo is the deleted repository's name, not its opaque ID.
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
