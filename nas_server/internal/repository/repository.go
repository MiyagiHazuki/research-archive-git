// Package repository holds the repository metadata and quota view shared by
// the remote API and storage: owner-scoped names, opaque identifiers and the
// per-user ledger summary.
package repository

import (
	"errors"
	"regexp"
)

var (
	ErrInvalid  = errors.New("invalid repository request")
	ErrExists   = errors.New("repository already exists")
	ErrNotFound = errors.New("repository not found")
)

// Page sizes of the remote API's repository listing. A handler asks storage
// for MaxPageSize+1 rows to learn whether a following page exists.
const (
	DefaultPageSize = 100
	MaxPageSize     = 256
)

var (
	idPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// ValidID reports whether id is an opaque repository identifier: exactly
// 32 lowercase hexadecimal digits carrying no name or owner information.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidName reports whether name is a repository name: 1 to 64 ASCII
// characters beginning with a letter or digit, then letters, digits, "_",
// "." or "-". Matching is case-sensitive, so "Data" and "data" differ.
func ValidName(name string) bool { return namePattern.MatchString(name) }

// Repo is one repository's metadata. Head stays nil until the first commit.
type Repo struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Owner string  `json:"owner"`
	Head  *string `json:"head"`
}

// Quota is a user's ledger. AvailableBytes is the limit minus the used and
// reserved bytes; MaxObjects is nil when the account has no object limit.
type Quota struct {
	LimitBytes      int64  `json:"limit_bytes"`
	UsedBytes       int64  `json:"used_bytes"`
	ReservedBytes   int64  `json:"reserved_bytes"`
	AvailableBytes  int64  `json:"available_bytes"`
	MaxObjects      *int64 `json:"max_objects"`
	UsedObjects     int64  `json:"used_objects"`
	ReservedObjects int64  `json:"reserved_objects"`
}
