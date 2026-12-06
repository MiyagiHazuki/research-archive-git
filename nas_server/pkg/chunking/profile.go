// Package chunking implements the versioned content-defined chunk profile
// fastcdc-rag-v1 that api/object-format-v1.md publishes to clients. Every
// parameter is fixed so that independent implementations agree on Block
// boundaries; Scan is the reference streaming implementation.
package chunking

import (
	"crypto/sha256"
	"encoding/binary"
)

// Profile is the name under which the server publishes this chunk profile.
const Profile = "fastcdc-rag-v1"

const (
	// WholeFileBytes is the largest file size stored as a single whole-file Block.
	WholeFileBytes = 262144
	// MinBytes is the number of leading bytes of every chunk that are included
	// without updating the hash.
	MinBytes = 262144
	// TargetBytes is the chunk length from which the cut mask changes from
	// maskBelowTarget to maskFromTarget, making a cut more likely.
	TargetBytes = 1048576
	// MaxBytes is the chunk length at which a chunk is cut unconditionally.
	MaxBytes = 4194304
)

// Normalized FastCDC cut masks. The 21-bit mask applies while the candidate
// chunk is shorter than TargetBytes and the 19-bit mask from then on.
const (
	maskBelowTarget = 0x1fffff
	maskFromTarget  = 0x7ffff
)

var gear = gearTable()

// gearTable derives the profile's table: gear[i] is the first eight bytes of
// SHA-256("rag-fastcdc-v1" || 00 || i) as an unsigned big-endian integer.
func gearTable() [256]uint64 {
	input := []byte("rag-fastcdc-v1\x00\x00")
	var table [256]uint64
	for i := range table {
		input[len(input)-1] = byte(i)
		sum := sha256.Sum256(input)
		table[i] = binary.BigEndian.Uint64(sum[:8])
	}
	return table
}

// GearTable returns a copy of the profile's gear table.
func GearTable() [256]uint64 {
	return gear
}
