package snapshot_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/nas/pkg/objectfmt"
)

type pullIndex struct{ source }

func (s *pullIndex) Object(_ context.Context, id objectfmt.ID) (protocol.Descriptor, string, int64, error) {
	for _, d := range s.objects {
		if d.ID == id {
			return d, "", 0, nil
		}
	}
	return protocol.Descriptor{}, "", 0, errors.New("missing object")
}

func pullObjects(objects ...protocol.Descriptor) *pullIndex {
	return &pullIndex{source{objects: objects}}
}

func child(name string, d protocol.Descriptor) objectfmt.TreeEntry {
	return objectfmt.TreeEntry{Name: name, ID: d.ID, Kind: d.Kind}
}

func pullTree(t *testing.T, entries ...objectfmt.TreeEntry) protocol.Descriptor {
	t.Helper()
	return structured(t, objectfmt.TreeData{Entries: entries})
}

func pullCommit(t *testing.T, root protocol.Descriptor) protocol.Descriptor {
	t.Helper()
	return structured(t, objectfmt.CommitData{Author: "alice", Root: root.ID, Parents: []objectfmt.ID{{42}}})
}

func sharedIndex(t *testing.T) *pullIndex {
	t.Helper()
	id, err := objectfmt.PayloadID(objectfmt.Block, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	block := protocol.Descriptor{ID: id, Kind: objectfmt.Block, Size: 3}
	ref := objectfmt.BlockRef{ID: id, Length: block.Size}
	file := structured(t, objectfmt.FileData{Size: 6, Blocks: []objectfmt.BlockRef{ref, ref}})
	dir := pullTree(t, child("資料", file))
	root := pullTree(t, child("a", dir), child("b", dir), child("c", file))
	return pullObjects(pullCommit(t, root), root, dir, file, block)
}

func TestVerifyAndWalkSharedPaths(t *testing.T) {
	ctx := context.Background()
	index := sharedIndex(t)
	objects := index.objects
	for _, order := range [][]protocol.Descriptor{objects, {objects[4], objects[3], objects[2], objects[1], objects[0]}} {
		index.objects = order
		plan, err := snapshot.Verify(ctx, index, objects[0].ID, "alice", caps())
		want := snapshot.Plan{Root: objects[1].ID, Entries: 6, Bytes: 18, BlockBytes: 3}
		if err != nil || plan != want {
			t.Fatalf("plan: %+v, %v; want %+v", plan, err, want)
		}
	}
	var paths []string
	err := snapshot.Walk(ctx, index, objects[1].ID, func(path string, id objectfmt.ID, obj objectfmt.Object) error {
		paths = append(paths, path)
		got, err := obj.ID()
		if err != nil || got != id {
			t.Fatalf("%s: %s, %v; expected %s", path, got, err, id)
		}
		switch obj.(type) {
		case objectfmt.TreeData, objectfmt.FileData:
		default:
			t.Fatalf("%s: unexpected %T", path, obj)
		}
		return nil
	})
	if want := []string{"a/資料", "a", "b/資料", "b", "c", "."}; err != nil || !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths: %v, %v; want %v", paths, err, want)
	}
}

func TestVerifyRejectsInvalidClosure(t *testing.T) {
	for name, corrupt := range map[string]func(*pullIndex){
		"missing commit":  func(i *pullIndex) { i.objects = i.objects[1:] },
		"missing root":    func(i *pullIndex) { i.objects = append(i.objects[:1], i.objects[2:]...) },
		"missing block":   func(i *pullIndex) { i.objects = i.objects[:4] },
		"duplicate":       func(i *pullIndex) { i.objects = append(i.objects, i.objects[3]) },
		"orphan":          func(i *pullIndex) { i.objects = append(i.objects, pullTree(t)) },
		"extra commit":    func(i *pullIndex) { i.objects = append(i.objects, emptySnapshot(t)[1]) },
		"block length":    func(i *pullIndex) { i.objects[4].Size++ },
		"inline block":    func(i *pullIndex) { i.objects[4].Payload = []byte("abc") },
		"metadata length": func(i *pullIndex) { i.objects[2].Size-- },
		"metadata digest": func(i *pullIndex) { i.objects[3].Payload[0] ^= 1 },
		"typed edge": func(i *pullIndex) {
			wrong := child("f", i.objects[3])
			wrong.Kind = objectfmt.Tree
			i.objects[1] = pullTree(t, wrong)
			i.objects[0] = pullCommit(t, i.objects[1])
			i.objects = append(i.objects[:2], i.objects[3:]...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			i := sharedIndex(t)
			corrupt(i)
			if _, err := snapshot.Verify(context.Background(), i, i.objects[0].ID, "alice", caps()); !errors.Is(err, snapshot.ErrInvalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
	i := sharedIndex(t)
	if _, err := snapshot.Verify(context.Background(), i, i.objects[0].ID, "bob", caps()); !errors.Is(err, snapshot.ErrInvalid) {
		t.Fatalf("wrong owner: %v", err)
	}
	if _, err := snapshot.Verify(context.Background(), i, i.objects[1].ID, "alice", caps()); !errors.Is(err, snapshot.ErrInvalid) {
		t.Fatalf("wrong target: %v", err)
	}
}

func TestRejectTraversalEvenWithMatchingDigest(t *testing.T) {
	ctx := context.Background()
	file := structured(t, objectfmt.FileData{})
	for _, bad := range []string{"..", "/x", "x\\", "\x00x", "\xffx"} {
		tree := pullTree(t, child("ok", file))
		tree.Payload = bytes.Replace(tree.Payload, []byte("ok"), []byte(bad), 1)
		id, err := objectfmt.PayloadID(objectfmt.Tree, tree.Payload)
		if err != nil {
			t.Fatal(err)
		}
		tree.ID = id
		commit := pullCommit(t, tree)
		i := pullObjects(commit, tree, file)
		if _, err := snapshot.Verify(ctx, i, commit.ID, "alice", caps()); !errors.Is(err, snapshot.ErrInvalid) {
			t.Fatalf("Verify %q: %v", bad, err)
		}
		err = snapshot.Walk(ctx, i, tree.ID, func(path string, _ objectfmt.ID, _ objectfmt.Object) error {
			t.Fatalf("unsafe visit: %q", path)
			return nil
		})
		if !errors.Is(err, snapshot.ErrInvalid) {
			t.Fatalf("Walk %q: %v", bad, err)
		}
	}
}

func TestVerifyUsesAdvertisedLimits(t *testing.T) {
	i := sharedIndex(t)
	c := caps()
	c.MaxSnapshotObjects = 9 // five descriptors plus four Tree entries
	c.MaxBlockBytes, c.MaxStagedBytes, c.MaxMetadataObjectBytes = 3, 0, 0
	for _, d := range i.objects[:4] {
		c.MaxStagedBytes += len(d.Payload)
		c.MaxMetadataObjectBytes = max(c.MaxMetadataObjectBytes, d.Size)
	}
	verify := func(c protocol.Capabilities) error {
		_, err := snapshot.Verify(context.Background(), i, i.objects[0].ID, "alice", c)
		return err
	}
	if err := verify(c); err != nil {
		t.Fatal(err)
	}
	for _, lower := range []func(*protocol.Capabilities){
		func(c *protocol.Capabilities) { c.MaxSnapshotObjects-- },
		func(c *protocol.Capabilities) { c.MaxBlockBytes-- },
		func(c *protocol.Capabilities) { c.MaxStagedBytes-- },
		func(c *protocol.Capabilities) { c.MaxMetadataObjectBytes-- },
	} {
		less := c
		lower(&less)
		if err := verify(less); !errors.Is(err, snapshot.ErrLimit) {
			t.Fatalf("limits %+v: %v", less, err)
		}
	}
}

func TestVerifyDeepSharedSuffix(t *testing.T) {
	// The first edge caches a two-level subtree. Its second use is reached
	// through a chain whose last Tree still fits, but the suffix may not.
	leaf := pullTree(t)
	shared := pullTree(t, child("tail", leaf))
	objects := []protocol.Descriptor{leaf, shared}
	chain := shared
	for depth := 3; depth <= objectfmt.MaxDepth+1; depth++ {
		if depth >= objectfmt.MaxDepth {
			root := pullTree(t, child("a", shared), child("b", chain))
			commit := pullCommit(t, root)
			index := pullObjects(append(objects, root, commit)...)
			_, err := snapshot.Verify(context.Background(), index, commit.ID, "alice", caps())
			if (depth == objectfmt.MaxDepth && err != nil) || (depth > objectfmt.MaxDepth && !errors.Is(err, snapshot.ErrLimit)) {
				t.Fatalf("depth %d: %v", depth, err)
			}
		}
		chain = pullTree(t, child("next", chain))
		objects = append(objects, chain)
	}
}

func TestVerifyRejectsExpansionBeforeWalking(t *testing.T) {
	// A DAG of 21 Trees represents over two million materialized paths.
	root := pullTree(t)
	objects := []protocol.Descriptor{root}
	for level := 1; level <= 20; level++ {
		root = pullTree(t, child("a", root), child("b", root))
		objects = append(objects, root)
		if level < 19 {
			continue
		}
		commit := pullCommit(t, root)
		index := pullObjects(append(objects, commit)...)
		plan, err := snapshot.Verify(context.Background(), index, commit.ID, "alice", caps())
		if level == 19 && (err != nil || plan.Entries != (1<<20)-1) {
			t.Fatalf("below limit: %+v, %v", plan, err)
		}
		if level == 20 && !errors.Is(err, snapshot.ErrLimit) {
			t.Fatalf("above limit: %v", err)
		}
	}
}

func TestVerifyBoundsOutputIndependentlyOfPaths(t *testing.T) {
	// Each graph has only 131071 paths, with one repeated File at the leaves.
	for _, tc := range []struct {
		name  string
		size  int64
		count int
	}{
		{"8 TiB", objectfmt.MaxBlockBytes, 32},
		{"32 million tiny block reads", 1, 512},
	} {
		block := protocol.Descriptor{Kind: objectfmt.Block, ID: objectfmt.ID{9}, Size: tc.size}
		refs := make([]objectfmt.BlockRef, tc.count)
		for i := range refs {
			refs[i] = objectfmt.BlockRef{ID: block.ID, Length: block.Size}
		}
		root := structured(t, objectfmt.FileData{Blocks: refs, Size: int64(len(refs)) * block.Size})
		objects := []protocol.Descriptor{block, root}
		for range 16 {
			root = pullTree(t, child("a", root), child("b", root))
			objects = append(objects, root)
		}
		commit := pullCommit(t, root)
		index := pullObjects(append(objects, commit)...)
		if _, err := snapshot.Verify(context.Background(), index, commit.ID, "alice", caps()); !errors.Is(err, snapshot.ErrLimit) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}

func TestWalkRechecksIndexAndPropagatesErrors(t *testing.T) {
	i := sharedIndex(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	plan, err := snapshot.Verify(ctx, i, i.objects[0].ID, "alice", caps())
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("checkout failed")
	called := 0
	visit := func(string, objectfmt.ID, objectfmt.Object) error { called++; return stop }
	if err := snapshot.Walk(ctx, i, plan.Root, visit); !errors.Is(err, stop) || called != 1 {
		t.Fatalf("visitor: %v, called %d", err, called)
	}
	i.objects[1].Payload[0] ^= 1
	if err := snapshot.Walk(ctx, i, plan.Root, visit); !errors.Is(err, snapshot.ErrInvalid) || called != 1 {
		t.Fatalf("changed index: %v, called %d", err, called)
	}
	cancel()
	if err := snapshot.Walk(ctx, i, plan.Root, visit); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled walk: %v", err)
	}
	if _, err := snapshot.Verify(ctx, i, i.objects[0].ID, "alice", caps()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled verify: %v", err)
	}
}

func TestFingerprintDetectsContentChanges(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("worktree scanning requires Linux")
	}
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "data")
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := snapshot.Fingerprint(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := snapshot.Fingerprint(ctx, root); err != nil || again != before {
		t.Fatalf("unchanged: %v, %s vs %s", err, again, before)
	}
	if err := os.WriteFile(path, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if after, err := snapshot.Fingerprint(ctx, root); err != nil || after == before {
		t.Fatalf("changed: %v, %s vs %s", err, after, before)
	}
}
