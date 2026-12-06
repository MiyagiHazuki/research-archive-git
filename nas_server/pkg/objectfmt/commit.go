package objectfmt

import (
	"encoding/binary"
	"fmt"
)

// CommitData is a Commit payload. A Commit has zero or one parent: the
// initial Commit of a history has none, and every later one, including a
// restore, has the previous HEAD as its parent. Author is the NAS username
// and Message is at most MaxMessageBytes of UTF-8 (it may be empty).
type CommitData struct {
	Parents []ID // parent Commits, at most one
	Root    ID   // the root Tree
	Author  string
	Time    int64 // Unix nanoseconds
	Message string
}

func (CommitData) Kind() Kind { return Commit }

// Encode returns the canonical payload: parentCount, parentIDs, rootTreeID,
// author:str, time, message:str.
func (c CommitData) Encode() ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	buf := make([]byte, commitMin+len(c.Parents)*idSize+len(c.Author)+len(c.Message))
	buf[0] = byte(len(c.Parents))
	off := kindSize
	for _, p := range c.Parents {
		copy(buf[off:], p[:])
		off += idSize
	}
	copy(buf[off:], c.Root[:])
	off += idSize
	off += putStr(buf[off:], c.Author)
	binary.BigEndian.PutUint64(buf[off:], uint64(c.Time))
	off += u64Size
	putStr(buf[off:], c.Message)
	return buf, nil
}

func (c CommitData) ID() (ID, error) { return encodedID(Commit, c) }

// References lists the parent Commits first and the root Tree last, in wire
// order.
func (c CommitData) References() []Reference {
	refs := make([]Reference, 0, len(c.Parents)+1)
	for _, p := range c.Parents {
		refs = append(refs, Reference{Commit, p})
	}
	return append(refs, Reference{Tree, c.Root})
}

func (c CommitData) check() error {
	if len(c.Parents) > 1 {
		return fmt.Errorf("%w: commit has %d parents, want zero or one", ErrInvalid, len(c.Parents))
	}
	switch n := len(c.Author); {
	case n == 0:
		return fmt.Errorf("%w: empty commit author", ErrInvalid)
	case n > MaxAuthorBytes:
		return fmt.Errorf("%w: commit author of %d bytes exceeds %d", ErrTooLarge, n, MaxAuthorBytes)
	}
	if err := checkText("commit author", c.Author); err != nil {
		return err
	}
	if n := len(c.Message); n > MaxMessageBytes {
		return fmt.Errorf("%w: commit message of %d bytes exceeds %d", ErrTooLarge, n, MaxMessageBytes)
	}
	return checkText("commit message", c.Message)
}

// DecodeCommit parses a Commit payload. String lengths are checked against
// MaxAuthorBytes and MaxMessageBytes before the strings are built.
func DecodeCommit(payload []byte) (CommitData, error) {
	r := reader{b: payload}
	parentCount, err := r.u8()
	if err != nil {
		return CommitData{}, err
	}
	if parentCount > 1 {
		return CommitData{}, fmt.Errorf("%w: commit has %d parents, want zero or one", ErrInvalid, parentCount)
	}
	c := CommitData{Parents: make([]ID, parentCount)}
	for i := range c.Parents {
		if c.Parents[i], err = r.id(); err != nil {
			return CommitData{}, err
		}
	}
	if c.Root, err = r.id(); err != nil {
		return CommitData{}, err
	}
	if c.Author, err = r.str(MaxAuthorBytes, "commit author"); err != nil {
		return CommitData{}, err
	}
	time, err := r.u64()
	if err != nil {
		return CommitData{}, err
	}
	if c.Message, err = r.str(MaxMessageBytes, "commit message"); err != nil {
		return CommitData{}, err
	}
	if err := r.done(); err != nil {
		return CommitData{}, err
	}
	c.Time = int64(time)
	if err := c.check(); err != nil {
		return CommitData{}, err
	}
	return c, nil
}
