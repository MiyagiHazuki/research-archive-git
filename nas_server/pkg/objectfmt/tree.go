package objectfmt

import (
	"encoding/binary"
	"fmt"
)

// TreeEntry is one named child of a Tree. Kind is File or Tree.
type TreeEntry struct {
	Name string // 1..MaxNameBytes of UTF-8, no NUL, '/' or '\', not "." or ".."
	Kind Kind
	ID   ID
}

// TreeData is a Tree payload. Entries are sorted by Name in unsigned UTF-8
// byte order, which makes names unique. An empty tree has no Entries.
type TreeData struct {
	Mode    uint16 // permission bits 0777 only
	Mtime   int64  // Unix nanoseconds
	Entries []TreeEntry
}

func (TreeData) Kind() Kind { return Tree }

// Encode returns the canonical payload: mode, mtime, count and
// (name:str, kind, childID) per entry in order.
func (t TreeData) Encode() ([]byte, error) {
	if err := t.check(); err != nil {
		return nil, err
	}
	size := treeFixed
	for _, e := range t.Entries {
		size += strLen + len(e.Name) + kindSize + idSize
	}
	if size > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: Tree of %d entries encodes to %d bytes, over %d", ErrTooLarge, len(t.Entries), size, MaxPayloadBytes)
	}
	buf := make([]byte, size)
	putMode(buf, t.Mode)
	binary.BigEndian.PutUint64(buf[2:], uint64(t.Mtime))
	binary.BigEndian.PutUint64(buf[10:], uint64(len(t.Entries)))
	off := treeFixed
	for _, e := range t.Entries {
		off += putStr(buf[off:], e.Name)
		buf[off] = byte(e.Kind)
		off += kindSize
		copy(buf[off:], e.ID[:])
		off += idSize
	}
	return buf, nil
}

func (t TreeData) ID() (ID, error) { return encodedID(Tree, t) }

// References lists the children in entry order, each with its expected Kind.
func (t TreeData) References() []Reference {
	refs := make([]Reference, len(t.Entries))
	for i, e := range t.Entries {
		refs[i] = Reference{e.Kind, e.ID}
	}
	return refs
}

func (t TreeData) check() error {
	if err := checkMode(t.Mode); err != nil {
		return err
	}
	if len(t.Entries) > MaxEntries {
		return fmt.Errorf("%w: %d tree entries exceed %d", ErrTooLarge, len(t.Entries), MaxEntries)
	}
	for i, e := range t.Entries {
		if err := checkName(e.Name); err != nil {
			return err
		}
		if e.Kind != File && e.Kind != Tree {
			return fmt.Errorf("%w: tree entry %q has kind %s, want File or Tree", ErrInvalid, e.Name, e.Kind)
		}
		if i > 0 && e.Name <= t.Entries[i-1].Name {
			return fmt.Errorf("%w: tree entry %q follows %q, names must strictly increase", ErrInvalid, e.Name, t.Entries[i-1].Name)
		}
	}
	return nil
}

// DecodeTree parses a Tree payload. The count is checked against the bytes
// that remain before the slice is allocated, and each name length against
// MaxNameBytes before the string is built.
func DecodeTree(payload []byte) (TreeData, error) {
	r := reader{b: payload}
	mode, err := r.u16()
	if err != nil {
		return TreeData{}, err
	}
	if err := checkMode(mode); err != nil {
		return TreeData{}, err
	}
	mtime, err := r.u64()
	if err != nil {
		return TreeData{}, err
	}
	count, err := r.u64()
	if err != nil {
		return TreeData{}, err
	}
	if count > MaxEntries {
		return TreeData{}, fmt.Errorf("%w: %d tree entries exceed %d", ErrTooLarge, count, MaxEntries)
	}
	if uint64(r.remain()) < count*treeMin {
		return TreeData{}, fmt.Errorf("%w: truncated payload, %d entries need %d bytes but %d remain", ErrInvalid, count, count*treeMin, r.remain())
	}
	t := TreeData{Mode: mode, Mtime: int64(mtime), Entries: make([]TreeEntry, count)}
	for i := range t.Entries {
		name, err := r.str(MaxNameBytes, "tree entry name")
		if err != nil {
			return TreeData{}, err
		}
		kind, err := r.u8()
		if err != nil {
			return TreeData{}, err
		}
		id, err := r.id()
		if err != nil {
			return TreeData{}, err
		}
		t.Entries[i] = TreeEntry{Name: name, Kind: Kind(kind), ID: id}
	}
	if err := r.done(); err != nil {
		return TreeData{}, err
	}
	if err := t.check(); err != nil {
		return TreeData{}, err
	}
	return t, nil
}
