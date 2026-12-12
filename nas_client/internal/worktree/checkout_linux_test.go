//go:build linux && cgo

package worktree_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

const checkoutKey = "0123456789abcdef0123456789abcdef"

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newTree(t *testing.T, replace bool) *worktree.Checkout {
	t.Helper()
	root := filepath.Join(t.TempDir(), "workspace")
	if replace {
		check(t, os.Mkdir(root, 0700))
		check(t, os.WriteFile(filepath.Join(root, "prior"), []byte("old"), 0600))
	}
	c, err := worktree.NewCheckout(root, checkoutKey, replace)
	check(t, err)
	return c
}

func restart(t *testing.T, c *worktree.Checkout) *worktree.Checkout {
	t.Helper()
	b, err := json.Marshal(c)
	check(t, err)
	var replay worktree.Checkout
	check(t, json.Unmarshal(b, &replay))
	check(t, replay.Validate(c.Root, checkoutKey))
	return &replay
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s: got %q, %v; want %q", path, got, err, want)
	}
}

func TestCheckoutPreflightAndSpace(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "dst")
	check(t, worktree.Preflight(root, false))
	check(t, worktree.CheckSpace(root, parent, 1024, 1024, 3))
	for _, tc := range [][3]int64{{-1, 0, 0}, {0, -1, 0}, {0, 0, -1}, {math.MaxInt64, math.MaxInt64, 0}, {0, 0, math.MaxInt64}} {
		if err := worktree.CheckSpace(root, parent, tc[0], tc[1], tc[2]); !errors.Is(err, worktree.ErrSpace) {
			t.Fatalf("space %v: %v", tc, err)
		}
	}
	var stat syscall.Statfs_t
	check(t, syscall.Statfs(parent, &stat))
	size := int64(stat.Bavail) * stat.Bsize * 3 / 4
	if err := worktree.CheckSpace(root, parent, size, size, 1); !errors.Is(err, worktree.ErrSpace) {
		t.Fatalf("same filesystem needs both allocations: %v", err)
	}
	for _, key := range []string{"", "bad", strings.ToUpper(checkoutKey), strings.Repeat("/", 32)} {
		if _, err := worktree.NewCheckout(root, key, false); !errors.Is(err, worktree.ErrUnsafe) {
			t.Fatalf("key %q: %v", key, err)
		}
	}
	check(t, os.Mkdir(root, 0700))
	check(t, worktree.Preflight(root, true))
	if err := worktree.Preflight(root, false); !errors.Is(err, worktree.ErrDestination) {
		t.Fatalf("existing destination: %v", err)
	}
	alias := filepath.Join(parent, "alias")
	check(t, os.Symlink(root, alias))
	for _, path := range []string{"", "rel", "/", root + "/.", root + "/../dst", root + "//x", alias, alias + "/x"} {
		if err := worktree.Preflight(path, false); !errors.Is(err, worktree.ErrUnsafe) {
			t.Errorf("unsafe destination %q: %v", path, err)
		}
	}
	check(t, os.Mkdir(filepath.Join(root, "child"), 0700))
	check(t, syscall.Mkfifo(filepath.Join(root, "child", "fifo"), 0600))
	if err := worktree.Preflight(root, true); !errors.Is(err, worktree.ErrUnsafe) {
		t.Fatalf("nested special file: %v", err)
	}
	check(t, os.Remove(filepath.Join(root, "child", "fifo")))
	wd, err := os.Getwd()
	check(t, err)
	check(t, os.Chdir(filepath.Join(root, "child")))
	defer func() { check(t, os.Chdir(wd)) }()
	if err := worktree.Preflight(root, true); !errors.Is(err, worktree.ErrUnsafe) {
		t.Fatalf("inside destination: %v", err)
	}
}

func TestCheckoutMaterializesPostorderAndReplaysClone(t *testing.T) {
	ctx := context.Background()
	c := newTree(t, false)
	info, err := os.Stat(c.Stage)
	check(t, err)
	if filepath.Dir(c.Stage) != filepath.Dir(c.Root) || info.Mode().Perm() != 0700 {
		t.Fatalf("not a private sibling: %s %v", c.Stage, info.Mode())
	}
	file := objectfmt.FileData{Mode: 0640, Mtime: 1700000000123456789}
	data := map[objectfmt.ID][]byte{}
	for _, part := range []string{"one", "two", "one"} {
		b := []byte(part)
		id, err := objectfmt.PayloadID(objectfmt.Block, b)
		check(t, err)
		file.Blocks = append(file.Blocks, objectfmt.BlockRef{ID: id, Length: int64(len(b))})
		file.Size += int64(len(b))
		data[id] = b
	}
	check(t, c.Put(ctx, "dir/.data", file, func(ref objectfmt.BlockRef) ([]byte, error) { return data[ref.ID], nil }))
	check(t, c.Put(ctx, "dir/empty", objectfmt.TreeData{Mode: 0750, Mtime: -1}, nil))
	check(t, c.Put(ctx, "dir", objectfmt.TreeData{Mode: 0555, Mtime: 123456789}, nil))
	check(t, c.Put(ctx, ".", objectfmt.TreeData{Mode: 0751, Mtime: 987654321}, nil))
	c = restart(t, c)
	check(t, c.Publish(c.Root, checkoutKey, nil))
	c = restart(t, c)
	check(t, c.Publish(c.Root, checkoutKey, nil))
	check(t, c.Cleanup(c.Root, checkoutKey, nil))
	check(t, c.Cleanup(c.Root, checkoutKey, nil))
	if err := c.Discard(c.Root, checkoutKey); err == nil {
		t.Fatal("discarded installed checkout")
	}
	expectFile(t, filepath.Join(c.Root, "dir/.data"), "onetwoone")
	for _, tc := range []struct {
		name string
		mode os.FileMode
		ns   int64
	}{{".", 0751, 987654321}, {"dir", 0555, 123456789}, {"dir/.data", 0640, file.Mtime}, {"dir/empty", 0750, -1}} {
		got, err := os.Stat(filepath.Join(c.Root, tc.name))
		check(t, err)
		if got.Mode().Perm() != tc.mode || got.ModTime().UnixNano() != tc.ns {
			t.Errorf("%s: mode %#o time %d", tc.name, got.Mode().Perm(), got.ModTime().UnixNano())
		}
	}
	check(t, os.Chmod(filepath.Join(c.Root, "dir"), 0700))
}

func TestCheckoutRejectsTraversalCollisionsAndLinks(t *testing.T) {
	c := newTree(t, false)
	ctx := context.Background()
	empty := objectfmt.FileData{Mode: 0600}
	for _, rel := range []string{"", ".", "..", "../x", "a//x", "a/./b", "a/../b", "/x", "a/", "a\\x", "\x00", "\xff", strings.Repeat("x/", objectfmt.MaxDepth) + "x"} {
		if err := c.Put(ctx, rel, empty, nil); !errors.Is(err, worktree.ErrUnsafe) {
			t.Fatalf("unsafe path %q: %v", rel, err)
		}
	}
	for _, obj := range []objectfmt.Object{&empty, objectfmt.CommitData{}, nil} {
		if err := c.Put(ctx, "invalid", obj, nil); !errors.Is(err, worktree.ErrUnsafe) {
			t.Fatalf("unexpected object %T: %v", obj, err)
		}
	}
	check(t, c.Put(ctx, "empty", empty, nil))
	check(t, c.Put(ctx, "dir", objectfmt.TreeData{Mode: 0700}, nil))
	outside := t.TempDir()
	check(t, os.Symlink(outside, filepath.Join(c.Stage, "alias")))
	for _, rel := range []string{"empty", "empty/x", "dir/x", "alias", "alias/x"} {
		if err := c.Put(ctx, rel, empty, nil); err == nil {
			t.Fatalf("unsafe collision %q accepted", rel)
		}
	}
	if err := c.Discard(c.Root, checkoutKey); err == nil {
		t.Fatal("removed unexpected symlink")
	}
	entries, err := os.ReadDir(outside)
	check(t, err)
	if len(entries) != 0 {
		t.Fatalf("wrote outside: %v", entries)
	}
}

func TestCheckoutPartialRestartAndInvalidBlock(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		data   string
		cancel bool
	}{{"different", false}, {"x", false}, {"abc", true}, {"abc", false}} {
		c := newTree(t, true)
		journal := restart(t, c) // saved before any Put
		id, err := objectfmt.PayloadID(objectfmt.Block, []byte("abc"))
		check(t, err)
		file := objectfmt.FileData{Mode: 0644, Size: 3, Blocks: []objectfmt.BlockRef{{ID: id, Length: 3}}}
		build, cancel := context.WithCancel(ctx)
		err = c.Put(build, "sub/file", file, func(objectfmt.BlockRef) ([]byte, error) {
			if tc.cancel {
				cancel()
			}
			return []byte(tc.data), nil
		})
		cancel()
		switch {
		case tc.cancel && !errors.Is(err, context.Canceled), tc.data != "abc" && !errors.Is(err, worktree.ErrChanged), !tc.cancel && tc.data == "abc" && err != nil:
			t.Fatalf("%+v: %v", tc, err)
		}
		check(t, journal.Discard(c.Root, checkoutKey))
		check(t, journal.Discard(c.Root, checkoutKey))
		expectFile(t, filepath.Join(c.Root, "prior"), "old")
	}
}
