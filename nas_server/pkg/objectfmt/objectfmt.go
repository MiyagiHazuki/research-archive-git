// Package objectfmt implements RAG object format 1, the canonical wire and
// identity encoding of immutable objects specified in api/object-format-v1.md.
//
// # Identity
//
// The ID of a payload of kind k and exactly n bytes is SHA-256 over
// ASCII("rag-object") || 00 || 01 || k || n:u64be || payload. BeginHash seeds
// that hash for a payload of known length that arrives as a stream; PayloadID
// and the ID methods cover payloads already in memory. In text an ID is 64
// lowercase hexadecimal digits. The kind is part of the digest, so a hash
// computed for one kind never satisfies a reference that expects another.
//
// # Validation
//
// DecodeFile, DecodeTree and DecodeCommit enforce every rule of the format
// that can be checked on one payload alone: field order and big-endian widths,
// mode bits, UTF-8, counts checked against the bytes that remain before any
// allocation, Block length bounds and their sum, tree name rules and strict
// ordering, parent count, message length and trailing bytes. Every error
// wraps ErrInvalid for malformed input or ErrTooLarge when a limit of the
// format is exceeded. A Block carries no structure: its payload is
// 1..MaxBlockBytes of raw bytes and PayloadID(Block, b) checks that bound.
//
// # Graph validation
//
// References lists the objects a payload points to, each with the Kind the
// target must have, in wire order. To validate a snapshot, decode its Commit,
// then walk the References breadth-first: load each target by its Kind,
// check PayloadID against the reference, and decode it. Count at most
// MaxDepth Tree objects from the root Tree down (the root is depth 1). A Tree
// entry of kind Tree leads to a subtree and one of kind File to a File whose
// Blocks are the leaves. Every referenced object of the chosen snapshot must be
// present; the prunable contents of ancestor Commits are not part of the check.
package objectfmt

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
)

const (
	// FormatVersion is the format byte of every domain header.
	FormatVersion = 1
	// HeaderSize is the length of the domain header written by BeginHash.
	HeaderSize = 10 + 1 + 1 + 1 + 8 // "rag-object", 00, 01, kind, length
	// MaxBlockBytes is the largest Block payload: 4 MiB.
	MaxBlockBytes = 4 << 20
	// MaxPayloadBytes is the largest File, Tree or Commit payload: 4 MiB.
	MaxPayloadBytes = 4 << 20
	// MaxEntries is the largest count in one File or Tree payload.
	MaxEntries = 1 << 16
	// MaxNameBytes is the longest Tree entry name in UTF-8 bytes.
	MaxNameBytes = 255
	// MaxAuthorBytes is the longest Commit author in UTF-8 bytes.
	MaxAuthorBytes = 255
	// MaxMessageBytes is the longest Commit message in UTF-8 bytes.
	MaxMessageBytes = 4096
	// MaxDepth is the largest number of Tree objects from the root Tree down;
	// the root is depth 1.
	MaxDepth = 256
)

var (
	// ErrInvalid marks malformed input: unknown kinds, truncated or trailing
	// bytes, mode bits outside 0777, invalid UTF-8, names out of order, Block
	// lengths that do not sum to the size, more than one parent.
	ErrInvalid = errors.New("objectfmt: invalid object")
	// ErrTooLarge marks input beyond a limit of the format: payloads over
	// 4 MiB, counts over 65,536, Blocks over 4 MiB, over-long names or messages.
	ErrTooLarge = errors.New("objectfmt: object exceeds format limits")
)

// Kind is an object type tag.
type Kind byte

const (
	Block  Kind = 1
	File   Kind = 2
	Tree   Kind = 3
	Commit Kind = 4
)

// Valid reports whether k is one of the four defined tags.
func (k Kind) Valid() bool { return Block <= k && k <= Commit }

func (k Kind) String() string {
	switch k {
	case Block:
		return "Block"
	case File:
		return "File"
	case Tree:
		return "Tree"
	case Commit:
		return "Commit"
	}
	return "Kind(" + strconv.Itoa(int(k)) + ")"
}

// ID is the 32-byte SHA-256 digest of an object.
type ID [32]byte

// ParseID decodes exactly 64 lowercase hexadecimal digits.
func ParseID(s string) (ID, error) {
	var id ID
	if len(s) != 2*len(id) {
		return ID{}, fmt.Errorf("%w: ID of %d characters, want 64", ErrInvalid, len(s))
	}
	for i := range id {
		hi, ok := nibble(s[2*i])
		if !ok {
			return ID{}, fmt.Errorf("%w: ID character %d is %q", ErrInvalid, 2*i, s[2*i])
		}
		lo, ok := nibble(s[2*i+1])
		if !ok {
			return ID{}, fmt.Errorf("%w: ID character %d is %q", ErrInvalid, 2*i+1, s[2*i+1])
		}
		id[i] = hi<<4 | lo
	}
	return id, nil
}

func nibble(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

func (id ID) String() string { return hex.EncodeToString(id[:]) }

// MarshalText encodes the ID as 64 lowercase hexadecimal digits so that
// encoding/json carries it as the format's string form.
func (id ID) MarshalText() ([]byte, error) {
	buf := make([]byte, 2*len(id))
	hex.Encode(buf, id[:])
	return buf, nil
}

func (id *ID) UnmarshalText(b []byte) error {
	parsed, err := ParseID(string(b))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

// BeginHash returns a SHA-256 hash already fed the domain header for an
// object of kind k whose payload is exactly n bytes. Write the payload, then
// read the digest in place with Sum(id[:0]). The kind and length are bound
// into the digest, and (kind, n) pairs the format forbids are rejected before
// any byte is hashed.
func BeginHash(k Kind, n int64) (hash.Hash, error) {
	if !k.Valid() {
		return nil, fmt.Errorf("%w: unknown kind %d", ErrInvalid, byte(k))
	}
	if n < 0 || (k == Block && n == 0) {
		return nil, fmt.Errorf("%w: %s payload length %d", ErrInvalid, k, n)
	}
	if n > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: %s payload of %d bytes exceeds %d", ErrTooLarge, k, n, MaxPayloadBytes)
	}
	h := sha256.New()
	var hdr [HeaderSize]byte
	copy(hdr[:], "rag-object")
	hdr[10] = 0
	hdr[11] = FormatVersion
	hdr[12] = byte(k)
	binary.BigEndian.PutUint64(hdr[13:], uint64(n))
	h.Write(hdr[:])
	return h, nil
}

// PayloadID returns the ID of an in-memory payload of kind k.
func PayloadID(k Kind, payload []byte) (ID, error) {
	h, err := BeginHash(k, int64(len(payload)))
	if err != nil {
		return ID{}, err
	}
	h.Write(payload)
	var id ID
	h.Sum(id[:0])
	return id, nil
}

// Reference is an outgoing reference from one object to another. Kind is the
// type the target must have; a digest of any other type never satisfies it.
type Reference struct {
	Kind Kind
	ID   ID
}

// Object is a structured payload. Encode returns the canonical bytes, ID is
// the digest of those bytes under the object's Kind, and References lists
// every object the payload points to, in wire order.
type Object interface {
	Kind() Kind
	Encode() ([]byte, error)
	ID() (ID, error)
	References() []Reference
}

var (
	_ Object = FileData{}
	_ Object = TreeData{}
	_ Object = CommitData{}
)
