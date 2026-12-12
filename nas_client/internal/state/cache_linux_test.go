//go:build linux && cgo

package state

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"rag.local/nas/pkg/objectfmt"
)

const cacheKey = "0123456789abcdef0123456789abcdef"

func blockRef(t *testing.T, data string) objectfmt.BlockRef {
	t.Helper()
	id, err := objectfmt.PayloadID(objectfmt.Block, []byte(data))
	must(t, err)
	return objectfmt.BlockRef{ID: id, Length: int64(len(data))}
}

func TestCacheResumeAndRestart(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(isolated(t), "tree")
	s := openTest(t, root)
	const body = "part-one/part-two"
	ref := blockRef(t, body)
	if n, err := s.Partial(ctx, cacheKey, ref); n != 0 || err != nil {
		t.Fatalf("initial offset: %d, %v", n, err)
	}
	if err := s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader(body[:5])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated download: %v", err)
	}
	if _, err := s.Block(ctx, cacheKey, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("incomplete block: %v", err)
	}
	must(t, s.Close())
	s = openTest(t, root)
	if err := s.AppendBlock(ctx, cacheKey, ref, 3, strings.NewReader(body[3:])); err == nil {
		t.Fatal("accepted mismatched offset")
	}
	n, err := s.Partial(ctx, cacheKey, ref)
	must(t, err)
	if n != 5 {
		t.Fatalf("resumed at %d", n)
	}
	must(t, s.AppendBlock(ctx, cacheKey, ref, n, strings.NewReader(body[n:])))
	must(t, s.Close())
	s = openTest(t, root)
	got, err := s.Block(ctx, cacheKey, ref)
	must(t, err)
	if !bytes.Equal(got, []byte(body)) {
		t.Fatal("incorrect resumed data")
	}
	if err := s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader(body[:2])); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("restarted download: %v", err)
	}
	if n, err := s.Partial(ctx, cacheKey, ref); n != 2 || err != nil {
		t.Fatalf("restart failed to truncate: %d, %v", n, err)
	}
}

func TestCacheIntegrityAndBounds(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(isolated(t), "tree"))
	const body = "a block"
	ref := blockRef(t, body)
	file := filepath.Join(s.Dir, "cache-"+cacheKey, ref.ID.String())
	for _, bad := range []string{"a blOck", body + strings.Repeat("!", 100)} {
		src := strings.NewReader(bad)
		if err := s.AppendBlock(ctx, cacheKey, ref, 0, src); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("bad download: %v", err)
		}
		if len(bad)-src.Len() > len(body)+1 {
			t.Fatal("read past the first extra byte")
		}
		if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("bad download was retained")
		}
	}
	broken := errors.New("interrupted")
	src := io.MultiReader(strings.NewReader("x"), iotest.ErrReader(broken))
	err := s.AppendBlock(ctx, cacheKey, ref, 0, src)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, broken) {
		t.Fatalf("interrupted download: %v", err)
	}
	if err := s.AppendBlock(ctx, cacheKey, ref, 1, strings.NewReader(body[1:])); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("did not hash resumed prefix: %v", err)
	}
	must(t, s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader(body)))
	if n, err := s.Partial(ctx, cacheKey, ref); n != ref.Length || err != nil {
		t.Fatalf("verified offset: %d, %v", n, err)
	}
	must(t, os.WriteFile(file, []byte("a blOck"), 0600))
	if _, err := s.Block(ctx, cacheKey, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tampered cache: %v", err)
	}
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("corrupt cache entry was retained")
	}
	for _, n := range []int64{0, -1, objectfmt.MaxBlockBytes + 1} {
		ref.Length = n
		if err := s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader(body)); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("invalid length: %v", err)
		}
	}
}

func TestConcurrentBlocksAndScopedCleanup(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, filepath.Join(isolated(t), "tree"))
	const other = "00000000000000000000000000000000"
	data := []string{strings.Repeat("a", 65537), "second"}
	refs := []objectfmt.BlockRef{blockRef(t, data[0]), blockRef(t, data[1])}
	done := make(chan error, 2)
	for i := range refs {
		go func() { done <- s.AppendBlock(ctx, cacheKey, refs[i], 0, strings.NewReader(data[i])) }()
	}
	must(t, errors.Join(<-done, <-done))
	must(t, s.AppendBlock(ctx, other, refs[0], 0, strings.NewReader(data[0])))
	must(t, s.DropBlock(cacheKey, refs[0].ID))
	must(t, s.DropBlock(cacheKey, refs[0].ID))
	if _, err := s.Block(ctx, cacheKey, refs[0]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped block: %v", err)
	}
	_, err := s.Block(ctx, cacheKey, refs[1])
	must(t, err)
	must(t, s.DropCache(cacheKey))
	must(t, s.DropCache(cacheKey))
	if _, err := s.Block(ctx, cacheKey, refs[1]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped cache: %v", err)
	}
	_, err = s.Block(ctx, other, refs[0])
	must(t, err)
}

func TestCachePathProtection(t *testing.T) {
	ctx := context.Background()
	base := isolated(t)
	s := openTest(t, filepath.Join(base, "tree"))
	ref := blockRef(t, "good")
	for _, key := range []string{"", "../", strings.ToUpper(cacheKey), cacheKey[1:], cacheKey + "0", cacheKey + "/.."} {
		if err := s.AppendBlock(ctx, key, ref, 0, strings.NewReader("good")); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("invalid key for append: %v", err)
		}
		if err := s.DropCache(key); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("invalid key for cleanup: %v", err)
		}
	}
	moved := filepath.Join(base, "moved")
	outside := filepath.Join(base, "outside")
	must(t, os.Mkdir(outside, 0700))
	must(t, os.Rename(s.Dir, moved))
	must(t, os.Symlink(outside, s.Dir))
	must(t, s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader("good")))
	dir := filepath.Join(moved, "cache-"+cacheKey)
	leaf := filepath.Join(dir, ref.ID.String())
	victim := filepath.Join(outside, ref.ID.String())
	must(t, os.WriteFile(victim, []byte("safe"), 0600))
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		must(t, os.Remove(leaf))
		must(t, link(victim, leaf))
		if err := s.AppendBlock(ctx, cacheKey, ref, 0, strings.NewReader("good")); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("unsafe block path: %v", err)
		}
	}
	must(t, s.DropCache(cacheKey))
	must(t, os.Symlink(outside, dir))
	if err := s.DropCache(cacheKey); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("unsafe operation directory: %v", err)
	}
	got, err := os.ReadFile(victim)
	must(t, err)
	if string(got) != "safe" {
		t.Fatal("cache write escaped the pinned directory")
	}
}

func TestClearUnbindsAtomically(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(isolated(t), "tree")
	must(t, os.Mkdir(root, 0700))
	s := openTest(t, root)
	stage(t, s, block(1), "base")
	must(t, s.Save(ctx, "bound", true))
	must(t, s.Reset(ctx))
	stage(t, s, block(2), "pending")
	must(t, s.SavePart(ctx, 0, []byte("[]")))
	_, err := s.db.Exec(`CREATE TRIGGER fail_clear BEFORE DELETE ON base_blocks
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	must(t, err)
	if err := s.Clear(ctx); err == nil {
		t.Fatal("clear unexpectedly succeeded")
	}
	var record string
	must(t, s.Load(ctx, &record))
	_, err = s.Part(ctx, 0)
	must(t, err)
	_, _, err = s.BaseBlock(ctx, block(1).ID)
	must(t, err)
	_, err = s.db.Exec("DROP TRIGGER fail_clear")
	must(t, err)
	must(t, s.Clear(ctx))
	refused(t, root, ErrLocked)
	must(t, s.Close())
	s = openTest(t, root)
	if err := s.Load(ctx, &record); !errors.Is(err, ErrNotFound) {
		t.Fatalf("record after clear: %v", err)
	}
	if _, _, err := s.BaseBlock(ctx, block(1).ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("baseline after clear: %v", err)
	}
	if _, _, _, err := s.Object(ctx, block(2).ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("staging after clear: %v", err)
	}
	if _, err := s.Part(ctx, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("part after clear: %v", err)
	}
	changes, err := s.Changes(ctx)
	must(t, err)
	if len(changes.Added)+len(changes.Deleted)+len(changes.Modified) != 0 {
		t.Fatal("clear left indexed paths")
	}
	must(t, s.Close())
	openTest(t, filepath.Join(root, "child"))
}
