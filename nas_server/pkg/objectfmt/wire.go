package objectfmt

import (
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	idSize    = 32
	u64Size   = 8
	modeSize  = 2
	kindSize  = 1
	strLen    = u64Size
	fileFixed = modeSize + u64Size + u64Size + u64Size        // mode, mtime, size, count
	fileRef   = idSize + u64Size                              // blockID, blockLength
	treeFixed = modeSize + u64Size + u64Size                  // mode, mtime, count
	treeMin   = strLen + 1 + kindSize + idSize                // shortest str, kind, childID
	commitMin = kindSize + idSize + strLen + u64Size + strLen // parentCount, rootTreeID, author:str, time, message:str
)

func checkMode(mode uint16) error {
	if mode&^0o777 != 0 {
		return fmt.Errorf("%w: mode %#o has bits outside 0777", ErrInvalid, mode)
	}
	return nil
}

func checkText(field, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s %q is not valid UTF-8", ErrInvalid, field, s)
	}
	return nil
}

func putMode(buf []byte, mode uint16) {
	binary.BigEndian.PutUint16(buf, mode)
}

func putStr(buf []byte, s string) int {
	binary.BigEndian.PutUint64(buf, uint64(len(s)))
	return strLen + copy(buf[strLen:], s)
}

// reader walks a payload. Every read fails rather than run past the end.
type reader struct {
	b   []byte
	off int
}

func (r *reader) remain() int { return len(r.b) - r.off }

func (r *reader) take(n int) ([]byte, error) {
	if r.remain() < n {
		return nil, fmt.Errorf("%w: truncated payload, %d bytes remain, need %d", ErrInvalid, r.remain(), n)
	}
	b := r.b[r.off : r.off+n]
	r.off += n
	return b, nil
}

func (r *reader) u8() (byte, error) {
	b, err := r.take(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *reader) u16() (uint16, error) {
	b, err := r.take(modeSize)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b), nil
}

func (r *reader) u64() (uint64, error) {
	b, err := r.take(u64Size)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

func (r *reader) id() (ID, error) {
	b, err := r.take(idSize)
	if err != nil {
		return ID{}, err
	}
	var id ID
	copy(id[:], b)
	return id, nil
}

// str reads a length-prefixed UTF-8 string, refusing a length over max or
// beyond the remaining bytes before any allocation.
func (r *reader) str(max int, field string) (string, error) {
	n, err := r.u64()
	if err != nil {
		return "", err
	}
	if n > uint64(max) {
		return "", fmt.Errorf("%w: %s of %d bytes exceeds %d", ErrTooLarge, field, n, max)
	}
	if uint64(r.remain()) < n {
		return "", fmt.Errorf("%w: truncated payload, %s of %d bytes but %d remain", ErrInvalid, field, n, r.remain())
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	if err := checkText(field, s); err != nil {
		return "", err
	}
	return s, nil
}

func (r *reader) done() error {
	if n := r.remain(); n != 0 {
		return fmt.Errorf("%w: %d trailing bytes", ErrInvalid, n)
	}
	return nil
}

// checkName enforces the Tree entry name rules: 1..MaxNameBytes of UTF-8
// without NUL, '/' or '\', and neither "." nor "..".
func checkName(name string) error {
	switch n := len(name); {
	case n == 0:
		return fmt.Errorf("%w: empty tree entry name", ErrInvalid)
	case n > MaxNameBytes:
		return fmt.Errorf("%w: tree entry name of %d bytes exceeds %d", ErrTooLarge, n, MaxNameBytes)
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("%w: tree entry name %q is not valid UTF-8", ErrInvalid, name)
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "\x00/\\") {
		return fmt.Errorf("%w: tree entry name %q is . or .. or contains NUL, / or \\", ErrInvalid, name)
	}
	return nil
}
