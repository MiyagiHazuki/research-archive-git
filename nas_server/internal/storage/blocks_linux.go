//go:build linux

package storage

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"syscall"

	"rag.local/nas/pkg/objectfmt"
)

// A Block is stored as users/<ownerKey>/blocks/<id[:2]>/<id> below the volume
// root, owned by the daemon and readable by it alone. Writing goes to a
// private temporary in the same directory whose space is reserved up front;
// the final name appears only by a rename after the content has been verified
// and synced, so a reader ever sees a complete Block or nothing.

const (
	// blockMode leaves published Blocks immutable to the daemon's own
	// accidental writes. Temporaries are created with it, because an fd that
	// created the file may write regardless of the mode, so the final name
	// never needs a chmod before its sync.
	blockMode uint32 = 0400
	// copyBuffer bounds the memory of one streaming Block.
	copyBuffer = 64 << 10
	// idleReads bounds consecutive reads that return neither bytes nor an
	// error. Such a reader breaks io.Reader's contract; without a bound it
	// would spin forever.
	idleReads = 16
	// tempPrefix marks a name as an abandoned write rather than an ID.
	tempPrefix = ".tmp-"
)

var (
	// ErrBlockSize reports a length outside 1..4,194,304 bytes.
	ErrBlockSize = errors.New("block size outside 1..4194304 bytes")
	// ErrBlockMismatch reports a body whose length or SHA-256 does not match
	// the ID it was sent under. Nothing was published.
	ErrBlockMismatch = errors.New("block body does not match its id")
	// ErrBlockCorrupt reports data already stored under an ID that is not a
	// complete regular file hashing to that ID. It is never overwritten.
	ErrBlockCorrupt = errors.New("stored block failed verification")
	errNilBody      = errors.New("block body is nil")
	errBadRead      = errors.New("block body reader returned an impossible byte count")
	errBadWrite     = errors.New("block data writer returned an impossible byte count")
)

// PutBlock streams exactly size bytes from body into ownerKey's directory and
// publishes them under id once they hash to id. A valid Block already stored
// under id makes the call idempotent: the body is still checked against id,
// nothing is rewritten and created is false. Any failure publishes nothing and
// leaves no temporary behind; created tells whether this call published.
func (v *Volume) PutBlock(ctx context.Context, ownerKey, id string, size int64, body io.Reader) (created bool, err error) {
	release, err := v.beginWrite(ownerKey, id)
	if err != nil {
		return false, err
	}
	defer release()
	return v.putBlockLocked(ctx, ownerKey, id, size, body)
}

func (v *Volume) putBlockLocked(ctx context.Context, ownerKey, id string, size int64, body io.Reader) (bool, error) {
	if !validHex(ownerKey, 32) || !validHex(id, 64) {
		return false, ErrVolume
	}
	if size < 1 || size > objectfmt.MaxBlockBytes {
		return false, ErrBlockSize
	}
	if body == nil {
		return false, errNilBody
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// create also syncs every ancestor that already exists, so a directory
	// chain left unsynced by an interrupted earlier write is made durable here
	// before anything is published below it.
	dir, err := v.blockDir(ownerKey, id, true)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	existing, err := openRegular(dir, id)
	switch {
	case err == nil:
		defer existing.Close()
		if err := verifyStored(ctx, existing, id); err != nil {
			return false, err
		}
		if err := verifyBody(ctx, id, size, body); err != nil {
			return false, err
		}
		// A previous publish may have stopped between its rename and this sync.
		if err := dir.Sync(); err != nil {
			return false, fmt.Errorf("sync block directory: %w", err)
		}
		return false, nil
	case errors.Is(err, fs.ErrNotExist):
	default:
		return false, err
	}
	name := tempPrefix + id // private exclusive shard; recover exactly this interrupted write
	tmp, err := fileAt(dir, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, blockMode)
	if err != nil {
		return false, fmt.Errorf("create block temporary: %w", err)
	}
	discard := func() error {
		v.capacity.Lock()
		defer v.capacity.Unlock()
		delete(v.allocated, extentKey{ownerKey, id})
		tmp.Close()
		unlink := syscall.Unlinkat(int(dir.Fd()), name)
		return errors.Join(unlink, dir.Sync())
	}
	fail := func(err error) (bool, error) { return false, errors.Join(err, discard()) }
	// Reserve the real extent before the first byte so a full disk fails here,
	// where nothing has been written, instead of half way through a stream.
	// Every refusal, ENOSPC included, fails the write; no sparse fallback.
	if err := v.allocate(tmp, ownerKey, id, size); err != nil {
		return fail(fmt.Errorf("allocate %d bytes for block %s: %w", size, id, err))
	}
	h, err := objectfmt.BeginHash(objectfmt.Block, size)
	if err != nil {
		return fail(err)
	}
	if err := stream(ctx, tmp, h, body, size); err != nil {
		return fail(err)
	}
	if !matches(h, id) {
		return fail(fmt.Errorf("%w: %s", ErrBlockMismatch, id))
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("sync block %s: %w", id, err))
	}
	if err := tmp.Close(); err != nil {
		return fail(fmt.Errorf("close block %s: %w", id, err))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// The gate and the volume lock rule out another writer for id, so this
	// rename never replaces stored data; it only names the verified temporary.
	if err := syscall.Renameat(int(dir.Fd()), name, int(dir.Fd()), id); err != nil {
		return fail(fmt.Errorf("publish block %s: %w", id, err))
	}
	// From here on the Block exists; only its directory entry may still be in
	// doubt, so created stays true even if the sync fails.
	if err := dir.Sync(); err != nil {
		return true, fmt.Errorf("sync block directory: %w", err)
	}
	return true, nil
}

// OpenBlock returns a read-only descriptor to ownerKey's stored Block id, or
// an error wrapping fs.ErrNotExist when no such Block was published. A
// symlink, FIFO or directory at the Block's name is ErrBlockCorrupt. The
// descriptor remains readable after a concurrent RemoveBlock unlinks the name.
func (v *Volume) OpenBlock(ownerKey, id string) (*os.File, error) {
	if !validHex(ownerKey, 32) || !validHex(id, 64) {
		return nil, ErrVolume
	}
	dir, err := v.blockDir(ownerKey, id, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return openRegular(dir, id)
}

// RemoveBlock unlinks ownerKey's Block id and syncs the directory so the
// removal survives a crash. It is idempotent: an absent Block is still a
// success, with the sync settling an earlier unlink that was interrupted
// before its own. A writer holding the Block yields ErrBusyBlock; anything
// but a regular file at its name is left for the administrator.
func (v *Volume) RemoveBlock(ownerKey, id string) error {
	if !validHex(ownerKey, 32) || !validHex(id, 64) {
		return ErrVolume
	}
	release, err := v.beginWrite(ownerKey, id)
	if err != nil {
		return err
	}
	defer release()
	dir, err := v.blockDir(ownerKey, id, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := openRegular(dir, id)
	if errors.Is(err, fs.ErrNotExist) {
		if err := dir.Sync(); err != nil {
			return fmt.Errorf("sync block directory: %w", err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	f.Close()
	if err := syscall.Unlinkat(int(dir.Fd()), id); err != nil {
		return fmt.Errorf("unlink block %s: %w", id, err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync block directory: %w", err)
	}
	return nil
}

// beginWrite takes the writer gate for one owner and ID. PutBlock and
// RemoveBlock hold it for their whole duration, so neither ever meets a
// half-written Block and two writers never race to publish the same name.
func (v *Volume) beginWrite(ownerKey, id string) (release func(), err error) {
	key := ownerKey + "/" + id
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.writing[key] {
		return nil, ErrBusyBlock
	}
	v.writing[key] = true
	return func() {
		v.mu.Lock()
		v.capacity.Lock()
		delete(v.allocated, extentKey{ownerKey, id})
		v.capacity.Unlock()
		delete(v.writing, key)
		v.mu.Unlock()
	}, nil
}

// openRegular opens name below dir for reading and refuses anything but a
// regular file, so a symlink, FIFO or directory placed at a Block's name is
// never handed out as one. A missing name is reported as fs.ErrNotExist;
// every other condition is ErrBlockCorrupt.
func openRegular(dir *os.File, name string) (*os.File, error) {
	f, err := fileAt(dir, name, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, name, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, name, err)
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%w: %s is %s, not a regular file", ErrBlockCorrupt, name, st.Mode().Type())
	}
	return f, nil
}

// verifyStored hashes the whole stored file under its own length; a Block is
// valid only if that digest is its ID, regardless of what a caller claims.
func verifyStored(ctx context.Context, f *os.File, id string) error {
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, id, err)
	}
	h, err := objectfmt.BeginHash(objectfmt.Block, st.Size())
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, id, err)
	}
	if err := stream(ctx, io.Discard, h, f, st.Size()); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, id, err)
	}
	if !matches(h, id) {
		return fmt.Errorf("%w: %s", ErrBlockCorrupt, id)
	}
	return nil
}

// verifyBody checks that body is exactly size bytes hashing to id, without
// storing it. A retry only counts as the same Block if its bytes prove it.
func verifyBody(ctx context.Context, id string, size int64, body io.Reader) error {
	h, err := objectfmt.BeginHash(objectfmt.Block, size)
	if err != nil {
		return err
	}
	if err := stream(ctx, io.Discard, h, body, size); err != nil {
		return err
	}
	if !matches(h, id) {
		return fmt.Errorf("%w: %s", ErrBlockMismatch, id)
	}
	return nil
}

// stream copies exactly size bytes from body into dst and h through a single
// bounded buffer. The body must end cleanly after those bytes: a shorter or
// longer body is ErrBlockMismatch, any other reader or writer error is
// returned, and a reader that keeps returning nothing is io.ErrNoProgress.
// Cancellation is observed between reads.
func stream(ctx context.Context, dst io.Writer, h hash.Hash, body io.Reader, size int64) error {
	buf := make([]byte, copyBuffer)
	remaining := size
	idle := 0
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if idle >= idleReads {
			return io.ErrNoProgress
		}
		p := buf[:min(len(buf), int(remaining))]
		n, rerr := body.Read(p)
		if n < 0 || n > len(p) {
			return errBadRead
		}
		if n > 0 {
			idle = 0
			if err := absorb(dst, h, p[:n]); err != nil {
				return err
			}
			remaining -= int64(n)
		} else if rerr == nil {
			idle++
		}
		if rerr == io.EOF {
			// Data may arrive together with EOF; it is the clean end only
			// when it completed the object.
			if remaining == 0 {
				return nil
			}
			return fmt.Errorf("%w: body ended after %d of %d bytes", ErrBlockMismatch, size-remaining, size)
		}
		if rerr != nil {
			return fmt.Errorf("read block body: %w", rerr)
		}
	}
	// Exactly size bytes arrived without EOF; the body must end here.
	return expectEnd(ctx, body, size)
}

// absorb writes p to dst in full and folds it into h. A short write without an
// error breaks io.Writer's contract and is reported as io.ErrShortWrite.
func absorb(dst io.Writer, h hash.Hash, p []byte) error {
	n, err := dst.Write(p)
	if n < 0 || n > len(p) {
		return errBadWrite
	}
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("write block data: %w", err)
	}
	h.Write(p)
	return nil
}

// expectEnd requires the body to report EOF right here. One more byte is a
// longer body; any other outcome leaves the end of the body in doubt.
func expectEnd(ctx context.Context, body io.Reader, size int64) error {
	var extra [1]byte
	for idle := 0; ; idle++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if idle >= idleReads {
			return io.ErrNoProgress
		}
		n, err := body.Read(extra[:])
		if n < 0 || n > 1 {
			return errBadRead
		}
		switch {
		case n > 0:
			return fmt.Errorf("%w: body longer than %d bytes", ErrBlockMismatch, size)
		case err == io.EOF:
			return nil
		case err != nil:
			return fmt.Errorf("read block body: %w", err)
		}
	}
}

func matches(h hash.Hash, id string) bool {
	var sum [32]byte
	return hex.EncodeToString(h.Sum(sum[:0])) == id
}
