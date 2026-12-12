package worktree_test

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

func TestReadBlockVerifiesRangeAndConfinesReopens(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "dir")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "data")
	if err := os.WriteFile(file, []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := objectfmt.PayloadID(objectfmt.Block, []byte("cde"))
	if err != nil {
		t.Fatal(err)
	}
	d := protocol.Descriptor{ID: id, Kind: objectfmt.Block, Size: 3}
	got, err := worktree.ReadBlock(ctx, root, "dir/data", 2, d)
	if err != nil || string(got) != "cde" {
		t.Fatalf("range: got %q, %v", got, err)
	}
	if err := os.Symlink("dir", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", ".", "..", "dir/../dir/data", "dir/./data", "dir//data", file, "dir/data/", "dir\\data", "\x00", "\xff", "link/data", "dir/alias", "dir", "fifo"} {
		if got, err := worktree.ReadBlock(ctx, root, path, 2, d); got != nil || !errors.Is(err, worktree.ErrUnsafe) {
			t.Errorf("unsafe path %q: got %q, %v", path, got, err)
		}
	}
	for _, contents := range []string{"abXdef", "ab"} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := worktree.ReadBlock(ctx, root, "dir/data", 2, d); got != nil || !errors.Is(err, worktree.ErrChanged) {
			t.Errorf("changed %q: got %q, %v", contents, got, err)
		}
	}
}

func TestReadBlockRejectsInvalidDescriptorsAndCancellation(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		offset int64
		d      protocol.Descriptor
	}{
		{-1, protocol.Descriptor{Kind: objectfmt.Block, Size: 1}},
		{math.MaxInt64, protocol.Descriptor{Kind: objectfmt.Block, Size: 1}},
		{0, protocol.Descriptor{Kind: objectfmt.Block, Size: -1}},
		{0, protocol.Descriptor{Kind: objectfmt.Block}},
		{0, protocol.Descriptor{Kind: objectfmt.Block, Size: objectfmt.MaxBlockBytes + 1}},
		{0, protocol.Descriptor{Kind: objectfmt.File, Size: 1}},
		{0, protocol.Descriptor{Kind: objectfmt.Block, Size: 1, Payload: []byte{1}}},
	} {
		if got, err := worktree.ReadBlock(context.Background(), root, "data", tc.offset, tc.d); got != nil || !errors.Is(err, worktree.ErrUnsafe) {
			t.Fatalf("invalid range %+v: got %q, %v", tc, got, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := worktree.ReadBlock(ctx, root, "data", 0, protocol.Descriptor{Kind: objectfmt.Block, Size: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestRootAncestorLinkAndSwappedDirectory(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "original", "root")
	if err := os.MkdirAll(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("original", filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dir", "data"), []byte{0}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "dir"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("moved", filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	id, err := objectfmt.PayloadID(objectfmt.Block, []byte{0})
	if err != nil {
		t.Fatal(err)
	}
	d := protocol.Descriptor{ID: id, Kind: objectfmt.Block, Size: 1}
	for dir, path := range map[string]string{root: "dir/data", filepath.Join(base, "alias", "root"): "moved/data"} {
		if got, err := worktree.ReadBlock(context.Background(), dir, path, 0, d); got != nil || !errors.Is(err, worktree.ErrUnsafe) {
			t.Errorf("link in %q/%q: got %q, %v", dir, path, got, err)
		}
	}
}
