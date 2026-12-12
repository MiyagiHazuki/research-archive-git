//go:build linux && cgo

package state

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"syscall"

	"rag.local/nas/pkg/objectfmt"
)

var operationKey = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (s *Store) cacheDir(key string, create bool) (*os.File, error) {
	if !operationKey.MatchString(key) {
		return nil, ErrUnsafe
	}
	dir, err := childDir(s.lock, "cache-"+key, create, true)
	if !create && errors.Is(err, syscall.ENOENT) {
		return nil, ErrNotFound
	}
	return dir, err
}

// Never truncate at open: first validate the actual descriptor, including
// its link count. Lock each entry independently so other IDs can stream.
func cacheFile(dir *os.File, id objectfmt.ID, flags int) (*os.File, int64, error) {
	flags |= syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK | syscall.O_NOCTTY
	fd, err := syscall.Openat(int(dir.Fd()), id.String(), flags, 0600)
	if errors.Is(err, syscall.ENOENT) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, errors.Join(ErrUnsafe, err)
	}
	f := os.NewFile(uintptr(fd), "cached block")
	mode := syscall.LOCK_SH
	if flags&syscall.O_RDWR != 0 {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(fd, mode|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, 0, ErrLocked
		}
		return nil, 0, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		f.Close()
		return nil, 0, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0777 != 0600 || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
		f.Close()
		return nil, 0, ErrUnsafe
	}
	return f, st.Size, nil
}

// Block returns a full, freshly verified block or ErrNotFound. Incomplete
// entries are kept for resumption, corrupt ones are discarded.
func (s *Store) Block(ctx context.Context, key string, ref objectfmt.BlockRef) ([]byte, error) {
	data, _, err := s.inspectBlock(ctx, key, ref)
	if data == nil && err == nil {
		err = ErrNotFound
	}
	return data, err
}

// Partial returns the resume offset. A full length means the hash matched.
func (s *Store) Partial(ctx context.Context, key string, ref objectfmt.BlockRef) (int64, error) {
	_, n, err := s.inspectBlock(ctx, key, ref)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	return n, err
}

func (s *Store) inspectBlock(ctx context.Context, key string, ref objectfmt.BlockRef) ([]byte, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if ref.Length < 1 || ref.Length > objectfmt.MaxBlockBytes {
		return nil, 0, ErrUnsafe
	}
	dir, err := s.cacheDir(key, false)
	if err != nil {
		return nil, 0, err
	}
	defer dir.Close()
	f, size, err := cacheFile(dir, ref.ID, syscall.O_RDONLY)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if size < ref.Length {
		return nil, size, nil
	}
	data, err := verifiedBlock(f, ref)
	if errors.Is(err, ErrCorrupt) {
		return nil, 0, removeBlock(dir, ref.ID)
	}
	if err != nil {
		return nil, 0, err
	}
	return data, ref.Length, nil
}

func verifiedBlock(f *os.File, ref objectfmt.BlockRef) ([]byte, error) {
	// One extra byte detects a longer file without trusting its reported size.
	buf := make([]byte, ref.Length+1)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if int64(n) != ref.Length {
		return nil, ErrCorrupt
	}
	id, err := objectfmt.PayloadID(objectfmt.Block, buf[:n])
	if err != nil || id != ref.ID {
		return nil, ErrCorrupt
	}
	return buf[:n], nil
}

// AppendBlock resumes at exactly start, or restarts from zero. The caller
// closes src. A short response leaves a durable prefix for the next request.
func (s *Store) AppendBlock(ctx context.Context, key string, ref objectfmt.BlockRef, start int64, src io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ref.Length < 1 || ref.Length > objectfmt.MaxBlockBytes || start < 0 || start > ref.Length || src == nil {
		return ErrUnsafe
	}
	dir, err := s.cacheDir(key, start == 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	flags := syscall.O_RDWR
	if start == 0 {
		flags |= syscall.O_CREAT
	}
	f, size, err := cacheFile(dir, ref.ID, flags)
	if err != nil {
		return err
	}
	defer f.Close()
	if start == 0 {
		if err := f.Truncate(0); err != nil {
			return err
		}
	} else if size != start {
		return ErrUnsafe
	}
	readErr := receiveBlock(ctx, f, src, start, ref.Length)
	if readErr == nil {
		_, readErr = verifiedBlock(f, ref)
	}
	if errors.Is(readErr, ErrCorrupt) {
		if err := removeBlock(dir, ref.ID); err != nil {
			return errors.Join(ErrCorrupt, err)
		}
		return ErrCorrupt
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if start == 0 {
		if err := dir.Sync(); err != nil {
			return err
		}
	}
	return readErr
}

func receiveBlock(ctx context.Context, f *os.File, src io.Reader, offset, length int64) error {
	buf := make([]byte, 32<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining := length - offset
		n, err := src.Read(buf[:min(int64(len(buf)), remaining+1)])
		if int64(n) > remaining {
			return ErrCorrupt
		}
		if n > 0 {
			if _, writeErr := f.WriteAt(buf[:n], offset); writeErr != nil {
				return writeErr
			}
			offset += int64(n)
		}
		if err == io.EOF {
			if offset != length {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			if offset != length && err != io.ErrUnexpectedEOF {
				return errors.Join(io.ErrUnexpectedEOF, err)
			}
			return err
		}
	}
}

func removeBlock(dir *os.File, id objectfmt.ID) error {
	err := syscall.Unlinkat(int(dir.Fd()), id.String())
	if errors.Is(err, syscall.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	return dir.Sync()
}

// DropBlock forgets one partial or complete block, if present.
func (s *Store) DropBlock(key string, id objectfmt.ID) error {
	dir, err := s.cacheDir(key, false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	return removeBlock(dir, id)
}

// DropCache removes only this operation's block names. Stop its workers
// first. Never descend through directory entries or follow a replaced link.
func (s *Store) DropCache(key string) error {
	dir, err := s.cacheDir(key, false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(64)
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if _, err := objectfmt.ParseID(name); err != nil {
				return ErrUnsafe
			}
			if err := syscall.Unlinkat(int(dir.Fd()), name); err != nil && !errors.Is(err, syscall.ENOENT) {
				return err
			}
		}
	}
	if err := dir.Sync(); err != nil {
		return err
	}
	if err := syscall.Rmdir(fdPath(s.lock) + "/cache-" + key); err != nil && !errors.Is(err, syscall.ENOENT) {
		return err
	}
	return s.lock.Sync()
}
