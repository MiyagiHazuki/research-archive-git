package snapshot

import (
	"context"
	"errors"
	"fmt"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/chunking"
	"rag.local/nas/pkg/objectfmt"
)

var ErrInvalid = errors.New("snapshot: invalid snapshot graph")

// Index provides a stable snapshot of the downloaded descriptor set. Payloads
// passed to Each need only remain valid for the duration of the callback.
type Index interface {
	Each(context.Context, func(protocol.Descriptor) error) error
	Object(context.Context, objectfmt.ID) (protocol.Descriptor, string, int64, error)
}

// Plan counts every materialized path (including the root), every file byte
// at each such path, and separately the bytes of distinct Blocks to download.
type Plan struct {
	Root       objectfmt.ID
	Entries    int64
	Bytes      int64
	BlockBytes int64
}

// Local checkout limits: 2^20 paths, 4 TiB of output, and at most one short
// final chunk per path beyond the number of minimum-size FastCDC chunks.
// The last bound also limits work for a hostile File of tiny repeated Blocks.
const (
	maxPaths        = maxSnapshotUnits
	maxOutputBytes  = int64(maxSnapshotUnits) * objectfmt.MaxBlockBytes
	maxOutputBlocks = maxOutputBytes/chunking.MinBytes + maxPaths
)

type totals struct{ paths, bytes, blocks int64 }

func (t *totals) add(child totals) error {
	if child.paths > maxPaths-t.paths || child.bytes > maxOutputBytes-t.bytes || child.blocks > maxOutputBlocks-t.blocks {
		return fmt.Errorf("%w: expanded snapshot", ErrLimit)
	}
	t.paths += child.paths
	t.bytes += child.bytes
	t.blocks += child.blocks
	return nil
}

// Retain one node per unique ID and one pointer per Tree edge. File edges
// only need matching Block lengths; every File must itself be reachable.
type node struct {
	kind     objectfmt.Kind
	declared bool
	reached  bool
	active   bool
	height   int // longest path of Trees including this node, zero for Files
	size     totals
	children []*node
}

type graph struct {
	nodes map[objectfmt.ID]*node
	units int // remaining descriptors and Tree entries, including forward references
}

func (g *graph) expect(id objectfmt.ID, kind objectfmt.Kind) (*node, error) {
	if n := g.nodes[id]; n != nil {
		if n.kind != kind {
			return nil, fmt.Errorf("%w: conflicting object kinds", ErrInvalid)
		}
		return n, nil
	}
	if g.units <= 0 {
		return nil, fmt.Errorf("%w: snapshot units", ErrLimit)
	}
	g.units--
	n := &node{kind: kind}
	g.nodes[id] = n
	return n, nil
}

func (n *node) blockLength(length int64) error {
	if n.size.bytes != 0 && n.size.bytes != length {
		return fmt.Errorf("%w: conflicting block lengths", ErrInvalid)
	}
	n.size.bytes = length
	return nil
}

func (g *graph) linkTree(n *node, tree objectfmt.TreeData) error {
	if len(tree.Entries) > g.units {
		return ErrLimit
	}
	g.units -= len(tree.Entries)
	n.height = 1
	n.children = make([]*node, len(tree.Entries))
	for i, entry := range tree.Entries {
		child, err := g.expect(entry.ID, entry.Kind)
		if err != nil {
			return err
		}
		n.children[i] = child
	}
	return nil
}

func (g *graph) linkFile(n *node, file objectfmt.FileData) error {
	n.size.bytes, n.size.blocks = file.Size, int64(len(file.Blocks))
	for _, ref := range file.Blocks {
		block, err := g.expect(ref.ID, objectfmt.Block)
		if err != nil {
			return err
		}
		if err := block.blockLength(ref.Length); err != nil {
			return err
		}
		block.reached = true
	}
	return nil
}

// Verify validates the exact target closure before checkout. The parent is
// history, never a dependency. Block bytes are verified separately on download.
func Verify(ctx context.Context, index Index, target objectfmt.ID, owner string, caps protocol.Capabilities) (Plan, error) {
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	g := graph{nodes: make(map[objectfmt.ID]*node), units: min(caps.MaxSnapshotObjects, maxSnapshotUnits)}
	staged := min(caps.MaxStagedBytes, 256<<20)
	blockLimit := min(caps.MaxBlockBytes, objectfmt.MaxBlockBytes)
	metadataLimit := min(caps.MaxMetadataObjectBytes, objectfmt.MaxPayloadBytes)
	if g.units <= 0 || staged <= 0 || blockLimit <= 0 || metadataLimit <= 0 {
		return Plan{}, ErrLimit
	}
	var plan Plan
	var root *node
	err := index.Each(ctx, func(d protocol.Descriptor) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := g.expect(d.ID, d.Kind)
		if err != nil {
			return err
		}
		if n.declared {
			return fmt.Errorf("%w: duplicate descriptor", ErrInvalid)
		}
		n.declared = true
		if d.Kind == objectfmt.Block {
			if d.Size <= 0 || len(d.Payload) != 0 {
				return fmt.Errorf("%w: block descriptor", ErrInvalid)
			}
			if d.Size > int64(blockLimit) {
				return ErrLimit
			}
			// At most maxSnapshotUnits Blocks of at most 4 MiB each.
			plan.BlockBytes += d.Size
			return n.blockLength(d.Size)
		}
		if d.Size > metadataLimit || len(d.Payload) > staged {
			return ErrLimit
		}
		staged -= len(d.Payload)
		obj, err := decode(d)
		if err != nil {
			return err
		}
		switch v := obj.(type) {
		case objectfmt.CommitData:
			if d.ID != target || v.Author != owner {
				return fmt.Errorf("%w: unexpected commit or owner", ErrInvalid)
			}
			n.reached = true
			plan.Root = v.Root
			root, err = g.expect(v.Root, objectfmt.Tree)
			return err
		case objectfmt.TreeData:
			return g.linkTree(n, v)
		case objectfmt.FileData:
			return g.linkFile(n, v)
		}
		return ErrInvalid
	})
	if err != nil {
		return Plan{}, err
	}
	if root == nil {
		return Plan{}, fmt.Errorf("%w: missing target commit", ErrInvalid)
	}
	if err := root.expand(ctx, 0); err != nil {
		return Plan{}, err
	}
	for _, n := range g.nodes {
		if !n.declared || !n.reached {
			return Plan{}, fmt.Errorf("%w: missing or unreachable object", ErrInvalid)
		}
	}
	if err := ctx.Err(); err != nil {
		return Plan{}, err
	}
	plan.Entries, plan.Bytes = root.size.paths, root.size.bytes
	return plan, nil
}

// Memoize totals, but check the longest suffix even when a shared subtree
// was first reached by a shorter path. depth counts ancestor Trees only.
func (n *node) expand(ctx context.Context, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n.active || !n.declared {
		return fmt.Errorf("%w: cycle or missing child", ErrInvalid)
	}
	if depth+n.height > objectfmt.MaxDepth {
		return fmt.Errorf("%w: tree depth", ErrLimit)
	}
	if n.reached {
		return nil
	}
	n.active = true
	n.size.paths = 1
	for _, child := range n.children {
		if err := child.expand(ctx, depth+1); err != nil {
			return err
		}
		n.height = max(n.height, 1+child.height)
		if err := n.size.add(child.size); err != nil {
			return err
		}
	}
	n.active, n.reached = false, true
	return nil
}

// decode is also used at materialization time: never trust mutable index
// contents or concatenate path components before the v1 name checks pass.
func decode(d protocol.Descriptor) (objectfmt.Object, error) {
	if d.Size != int64(len(d.Payload)) || d.Size <= 0 {
		return nil, fmt.Errorf("%w: payload length", ErrInvalid)
	}
	id, err := objectfmt.PayloadID(d.Kind, d.Payload)
	if err != nil || id != d.ID {
		return nil, fmt.Errorf("%w: object digest", ErrInvalid)
	}
	var obj objectfmt.Object
	switch d.Kind {
	case objectfmt.Commit:
		obj, err = objectfmt.DecodeCommit(d.Payload)
	case objectfmt.Tree:
		obj, err = objectfmt.DecodeTree(d.Payload)
	case objectfmt.File:
		obj, err = objectfmt.DecodeFile(d.Payload)
	default:
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, limitError(err))
	}
	return obj, nil
}

// Walk visits a verified root in postorder, materializing shared subtrees
// once per path. It rechecks every loaded payload before exposing it.
func Walk(ctx context.Context, index Index, root objectfmt.ID, visit func(path string, id objectfmt.ID, obj objectfmt.Object) error) error {
	var spent totals
	var walk func(string, objectfmt.ID, objectfmt.Kind, int) error
	walk = func(path string, id objectfmt.ID, kind objectfmt.Kind, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if kind == objectfmt.Tree && depth >= objectfmt.MaxDepth {
			return ErrLimit
		}
		d, _, _, err := index.Object(ctx, id)
		if err != nil {
			return err
		}
		if d.ID != id || d.Kind != kind {
			return ErrInvalid
		}
		obj, err := decode(d)
		if err != nil {
			return err
		}
		cost := totals{paths: 1}
		if f, ok := obj.(objectfmt.FileData); ok {
			cost.bytes, cost.blocks = f.Size, int64(len(f.Blocks))
		}
		if err := spent.add(cost); err != nil {
			return err
		}
		if tree, ok := obj.(objectfmt.TreeData); ok {
			for _, e := range tree.Entries {
				child := e.Name
				if path != "." {
					child = path + "/" + e.Name
				}
				if err := walk(child, e.ID, e.Kind, depth+1); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return visit(path, id, obj)
	}
	return walk(".", root, objectfmt.Tree, 0)
}

type discardWriter struct{}

func (discardWriter) Put(protocol.Descriptor, string, int64) error { return nil }
func (discardWriter) Path(string, objectfmt.ID) error              { return nil }

// Fingerprint hashes the current local worktree without updating its index.
func Fingerprint(ctx context.Context, root string) (objectfmt.ID, error) {
	return Scan(ctx, root, discardWriter{})
}
