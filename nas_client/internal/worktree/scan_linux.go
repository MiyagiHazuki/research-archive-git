package worktree

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"strings"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

// Walk visits all regular files and directories, including hidden entries.
// Discard any partial output on error: a change can be detected after Visit.
func Walk(ctx context.Context, root string, visit Visit) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := openRoot(root)
	if err != nil {
		return err
	}
	defer n.Close()
	if err := n.walk(ctx, ".", 1, visit); err != nil {
		return err
	}
	// A rename of an ancestor may leave the entire open subtree unchanged.
	current, err := openRoot(root)
	if err != nil {
		return err
	}
	defer current.Close()
	if current.mount != n.mount || !same(n.info, current.info) {
		return ErrChanged
	}
	return ctx.Err()
}

func (n *node) walk(ctx context.Context, path string, depth int, visit Visit) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !n.info.IsDir() {
		size := n.info.Size()
		if size < 0 || size > int64(objectfmt.MaxEntries)*objectfmt.MaxBlockBytes {
			return objectfmt.ErrTooLarge
		}
		// Bound reads even if another process appends indefinitely.
		if err := visit(path, n.info, io.LimitReader(n.File, size+1)); err != nil {
			return err
		}
		return n.check()
	}
	if depth > objectfmt.MaxDepth {
		return objectfmt.ErrTooLarge
	}
	before, err := n.list(ctx, func(name string) error {
		child, err := n.child(name)
		if err != nil {
			return fmt.Errorf("%q: %w", name, err)
		}
		defer child.Close()
		rel := name
		if path != "." {
			rel = path + "/" + name
		}
		return child.walk(ctx, rel, depth+1, visit)
	})
	if err != nil {
		return err
	}
	if err := visit(path, n.info, nil); err != nil {
		return err
	}
	// Adding a regular file can leave every stat field unchanged on a
	// coarse clock. Recheck the pinned directory without retaining its names.
	if _, err := n.Seek(0, io.SeekStart); err != nil {
		return err
	}
	after, err := n.list(ctx, nil)
	if err != nil {
		return err
	}
	if before != after {
		return ErrChanged
	}
	return n.check()
}

func (n *node) list(ctx context.Context, each func(string) error) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	h := sha256.New()
	count := 0
	for {
		names, err := n.Readdirnames(128)
		if err == io.EOF {
			h.Sum(digest[:0])
			return digest, nil
		}
		if err != nil {
			return digest, err
		}
		count += len(names)
		if count > objectfmt.MaxEntries {
			return digest, objectfmt.ErrTooLarge
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return digest, err
			}
			h.Write([]byte(name))
			h.Write([]byte{0})
			if each != nil {
				if err := each(name); err != nil {
					return digest, err
				}
			}
		}
	}
}

func openFile(ctx context.Context, root, path string) (*node, error) {
	if len(path) > objectfmt.MaxDepth*(objectfmt.MaxNameBytes+1) {
		return nil, ErrUnsafe
	}
	parts := strings.Split(path, "/")
	if len(parts) > objectfmt.MaxDepth {
		return nil, ErrUnsafe
	}
	for _, name := range parts {
		if !validName(name) {
			return nil, ErrUnsafe
		}
	}
	n, err := openRoot(root)
	if err != nil {
		return nil, err
	}
	for i, name := range parts {
		if err := ctx.Err(); err != nil {
			n.Close()
			return nil, err
		}
		child, err := n.child(name)
		n.Close()
		if err != nil {
			return nil, err
		}
		if child.info.IsDir() != (i < len(parts)-1) {
			child.Close()
			return nil, ErrUnsafe
		}
		n = child
	}
	return n, nil
}

// ReadBlock reopens a recorded relative path and returns one owned, verified
// block. A changed or short range must be rescanned, never uploaded.
func ReadBlock(ctx context.Context, root, path string, offset int64, d protocol.Descriptor) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Kind != objectfmt.Block || len(d.Payload) != 0 || d.Size <= 0 || d.Size > objectfmt.MaxBlockBytes ||
		offset < 0 || offset > math.MaxInt64-d.Size {
		return nil, ErrUnsafe
	}
	f, err := openFile(ctx, root, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset+d.Size > f.info.Size() {
		return nil, ErrChanged
	}
	b := make([]byte, d.Size)
	if _, err := f.ReadAt(b, offset); err == io.EOF {
		return nil, ErrChanged
	} else if err != nil {
		return nil, err
	}
	id, err := objectfmt.PayloadID(objectfmt.Block, b)
	if err != nil {
		return nil, err
	}
	if id != d.ID {
		return nil, ErrChanged
	}
	current, err := openFile(ctx, root, path)
	if err != nil {
		return nil, err
	}
	defer current.Close()
	if current.mount != f.mount || !same(f.info, current.info) {
		return nil, ErrChanged
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return b, nil
}
