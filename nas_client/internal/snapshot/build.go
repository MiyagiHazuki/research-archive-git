// Package snapshot builds canonical v1 objects and sealed push manifests.
package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/chunking"
	"rag.local/nas/pkg/objectfmt"
)

var ErrLimit = errors.New("snapshot: limit exceeded")

const maxSnapshotUnits = 1 << 20

// Writer may deduplicate Put by ID, but must keep every Path. Only Block
// descriptors need a source path and offset; the others own their payload.
type Writer interface {
	Put(d protocol.Descriptor, path string, offset int64) error
	Path(path string, id objectfmt.ID) error
}

// Scan emits objects bottom up and returns the root Tree. Discard partial
// writes on error; retry with a fresh index so stale objects cannot leak in.
func Scan(ctx context.Context, root string, w Writer) (objectfmt.ID, error) {
	// Active directories are ancestors of each other, hence distinct Trees.
	// Bound their combined entries even for a very wide, deeply nested tree.
	pending := make(map[string][]objectfmt.TreeEntry)
	entries := 0
	var rootID objectfmt.ID
	err := worktree.Walk(ctx, root, func(rel string, info fs.FileInfo, contents io.Reader) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		mode, ns := uint16(info.Mode().Perm()), info.ModTime().UnixNano()
		if !time.Unix(0, ns).Equal(info.ModTime()) {
			return fmt.Errorf("%w: mtime outside Unix nanoseconds", ErrLimit)
		}
		var obj objectfmt.Object
		if info.IsDir() {
			children := pending[rel]
			delete(pending, rel)
			entries -= len(children)
			sort.Slice(children, func(i, j int) bool { return children[i].Name < children[j].Name })
			obj = objectfmt.TreeData{Mode: mode, Mtime: ns, Entries: children}
		} else {
			file := objectfmt.FileData{Mode: mode, Mtime: ns, Size: info.Size()}
			if err := blocks(ctx, w, rel, contents, &file); err != nil {
				return err
			}
			obj = file
		}
		d, err := descriptor(obj)
		if err != nil {
			return err
		}
		if err := w.Put(d, "", 0); err != nil {
			return err
		}
		if err := w.Path(rel, d.ID); err != nil {
			return err
		}
		if rel == "." {
			rootID = d.ID
			return nil
		}
		if entries >= maxSnapshotUnits {
			return ErrLimit
		}
		entries++
		parent := path.Dir(rel)
		// Do not retain the full prefix of a deep path for every sibling.
		child := objectfmt.TreeEntry{Name: strings.Clone(path.Base(rel)), Kind: d.Kind, ID: d.ID}
		pending[parent] = append(pending[parent], child)
		return nil
	})
	if err != nil {
		return objectfmt.ID{}, limitError(err)
	}
	return rootID, nil
}

func blocks(ctx context.Context, w Writer, rel string, contents io.Reader, file *objectfmt.FileData) error {
	var offset int64
	err := chunking.Scan(contents, func(b []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(file.Blocks) == objectfmt.MaxEntries {
			return ErrLimit
		}
		id, err := objectfmt.PayloadID(objectfmt.Block, b)
		if err != nil {
			return err
		}
		size := int64(len(b))
		if err := w.Put(protocol.Descriptor{Kind: objectfmt.Block, ID: id, Size: size}, rel, offset); err != nil {
			return err
		}
		file.Blocks = append(file.Blocks, objectfmt.BlockRef{ID: id, Length: size})
		offset += size
		return nil
	})
	if err != nil {
		return err
	}
	if offset != file.Size {
		return worktree.ErrChanged
	}
	return nil
}

// Commit fixes all history fields in a single descriptor. Only the root,
// never the parent Commit, is a snapshot dependency.
func Commit(root objectfmt.ID, parent *objectfmt.ID, author, message string, timeNS int64) (protocol.Descriptor, error) {
	c := objectfmt.CommitData{Root: root, Author: author, Message: message, Time: timeNS}
	if parent != nil {
		c.Parents = []objectfmt.ID{*parent}
	}
	d, err := descriptor(c)
	return d, limitError(err)
}

func descriptor(obj objectfmt.Object) (protocol.Descriptor, error) {
	payload, err := obj.Encode()
	if err != nil {
		return protocol.Descriptor{}, err
	}
	id, err := objectfmt.PayloadID(obj.Kind(), payload)
	if err != nil {
		return protocol.Descriptor{}, err
	}
	return protocol.Descriptor{ID: id, Kind: obj.Kind(), Size: int64(len(payload)), Payload: payload}, nil
}

func limitError(err error) error {
	if errors.Is(err, objectfmt.ErrTooLarge) {
		return fmt.Errorf("%w: %w", ErrLimit, err)
	}
	return err
}
