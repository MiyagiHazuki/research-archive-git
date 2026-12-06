package objectfmt

import (
	"encoding/binary"
	"fmt"
	"math"
)

// BlockRef is one Block of a File in file order. Length is 1..MaxBlockBytes.
type BlockRef struct {
	ID     ID
	Length int64
}

// FileData is a File payload. Block lengths sum exactly to Size; an empty
// file has Size 0 and no Blocks. Size is an int64 so every SQLite-compatible
// size is representable, although the sum of at most MaxEntries Blocks of at
// most MaxBlockBytes bounds any real file far below that.
type FileData struct {
	Mode   uint16 // permission bits 0777 only
	Mtime  int64  // Unix nanoseconds
	Size   int64
	Blocks []BlockRef
}

func (FileData) Kind() Kind { return File }

// Encode returns the canonical payload: mode, mtime, size, count and
// (blockID, blockLength) per Block in file order.
func (f FileData) Encode() ([]byte, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	buf := make([]byte, fileFixed+fileRef*len(f.Blocks))
	putMode(buf, f.Mode)
	binary.BigEndian.PutUint64(buf[2:], uint64(f.Mtime))
	binary.BigEndian.PutUint64(buf[10:], uint64(f.Size))
	binary.BigEndian.PutUint64(buf[18:], uint64(len(f.Blocks)))
	for i, b := range f.Blocks {
		off := fileFixed + i*fileRef
		copy(buf[off:], b.ID[:])
		binary.BigEndian.PutUint64(buf[off+idSize:], uint64(b.Length))
	}
	return buf, nil
}

func (f FileData) ID() (ID, error) { return encodedID(File, f) }

// References lists the Blocks in file order.
func (f FileData) References() []Reference {
	refs := make([]Reference, len(f.Blocks))
	for i, b := range f.Blocks {
		refs[i] = Reference{Block, b.ID}
	}
	return refs
}

func (f FileData) check() error {
	if err := checkMode(f.Mode); err != nil {
		return err
	}
	if f.Size < 0 {
		return fmt.Errorf("%w: negative file size %d", ErrInvalid, f.Size)
	}
	if len(f.Blocks) > MaxEntries {
		return fmt.Errorf("%w: %d blocks exceed %d entries", ErrTooLarge, len(f.Blocks), MaxEntries)
	}
	if err := checkLengths(f.Size, f.Blocks); err != nil {
		return err
	}
	return nil
}

// checkLengths requires every Block length in 1..MaxBlockBytes and the
// running sum to reach exactly size without ever passing it.
func checkLengths(size int64, blocks []BlockRef) error {
	var sum int64
	for i, b := range blocks {
		switch {
		case b.Length < 1:
			return fmt.Errorf("%w: block %d has length %d", ErrInvalid, i, b.Length)
		case b.Length > MaxBlockBytes:
			return fmt.Errorf("%w: block %d length %d exceeds %d", ErrTooLarge, i, b.Length, MaxBlockBytes)
		case b.Length > size-sum:
			return fmt.Errorf("%w: block %d makes lengths sum past size %d", ErrInvalid, i, size)
		}
		sum += b.Length
	}
	if sum != size {
		return fmt.Errorf("%w: block lengths sum to %d but size is %d", ErrInvalid, sum, size)
	}
	return nil
}

// DecodeFile parses a File payload. The count is checked against the bytes
// that remain before the slice is allocated.
func DecodeFile(payload []byte) (FileData, error) {
	r := reader{b: payload}
	mode, err := r.u16()
	if err != nil {
		return FileData{}, err
	}
	if err := checkMode(mode); err != nil {
		return FileData{}, err
	}
	mtime, err := r.u64()
	if err != nil {
		return FileData{}, err
	}
	size, err := r.u64()
	if err != nil {
		return FileData{}, err
	}
	if size > math.MaxInt64 {
		return FileData{}, fmt.Errorf("%w: file size %d exceeds MaxInt64", ErrInvalid, size)
	}
	count, err := r.u64()
	if err != nil {
		return FileData{}, err
	}
	if count > MaxEntries {
		return FileData{}, fmt.Errorf("%w: %d blocks exceed %d entries", ErrTooLarge, count, MaxEntries)
	}
	if uint64(r.remain()) < count*fileRef {
		return FileData{}, fmt.Errorf("%w: truncated payload, %d blocks need %d bytes but %d remain", ErrInvalid, count, count*fileRef, r.remain())
	}
	f := FileData{Mode: mode, Mtime: int64(mtime), Size: int64(size), Blocks: make([]BlockRef, count)}
	for i := range f.Blocks {
		id, err := r.id()
		if err != nil {
			return FileData{}, err
		}
		length, err := r.u64()
		if err != nil {
			return FileData{}, err
		}
		if length > MaxBlockBytes {
			return FileData{}, fmt.Errorf("%w: block %d length %d exceeds %d", ErrTooLarge, i, length, MaxBlockBytes)
		}
		f.Blocks[i] = BlockRef{ID: id, Length: int64(length)}
	}
	if err := r.done(); err != nil {
		return FileData{}, err
	}
	if err := checkLengths(f.Size, f.Blocks); err != nil {
		return FileData{}, err
	}
	return f, nil
}

// encodedID hashes the canonical encoding of an Object under its own Kind.
func encodedID(k Kind, o Object) (ID, error) {
	payload, err := o.Encode()
	if err != nil {
		return ID{}, err
	}
	return PayloadID(k, payload)
}
