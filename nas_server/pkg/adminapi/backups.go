package adminapi

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidBackupDestination checks the syntax of an explicit Linux destination.
// Only ragd can check the directory's owner, permissions and identity.
func ValidBackupDestination(dest string) bool {
	return dest != "/" && len(dest) <= 4096 && path.IsAbs(dest) && path.Clean(dest) == dest &&
		utf8.ValidString(dest) && strings.IndexFunc(dest, unicode.IsControl) < 0
}

// BackupInfo is the public identity of a completed image on the verified
// volume or at a private custom destination. A host path is not an identifier.
type BackupInfo struct {
	ID        string `json:"id"`
	CreatedNS int64  `json:"created_ns"`
	Bytes     int64  `json:"bytes"`
	State     string `json:"state"`
}

type BackupPage struct {
	Backups []BackupInfo `json:"backups"`
	Next    string       `json:"next,omitempty"`
}
