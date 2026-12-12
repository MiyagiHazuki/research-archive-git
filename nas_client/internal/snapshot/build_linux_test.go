package snapshot_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/chunking"
	"rag.local/nas/pkg/objectfmt"
)

type recorder struct {
	objects []protocol.Descriptor
	paths   map[string]objectfmt.ID
	onBlock func(protocol.Descriptor, string, int64) error
}

func (w *recorder) Put(d protocol.Descriptor, path string, offset int64) error {
	w.objects = append(w.objects, d)
	if d.Kind == objectfmt.Block && w.onBlock != nil {
		return w.onBlock(d, path, offset)
	}
	return nil
}

func (w *recorder) Path(path string, id objectfmt.ID) error {
	if w.paths == nil {
		w.paths = make(map[string]objectfmt.ID)
	}
	w.paths[path] = id
	return nil
}

func TestScanCanonicalFixture(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "照片"), 0750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"z", "照片/x", "a", ".hidden"} {
		data := []byte("abc")
		if name == ".hidden" {
			data = nil
		}
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	stamp := time.Unix(0, 1234567890)
	for name, mode := range map[string]os.FileMode{".": 0700, "照片": 0750, "z": 0640, "a": 0640, "照片/x": 0640, ".hidden": 0600} {
		p := filepath.Join(root, name)
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	var w recorder
	tree, err := snapshot.Scan(context.Background(), root, &w)
	if err != nil {
		t.Fatal(err)
	}
	// Fixed SHA-256 vectors from the v1 wire fields, independent of the Go encoder.
	const fileID = "d306d3c017c296079c6dbb9214794f0722d5e734edc24288a4b338c8d38c1c74"
	want := map[string]string{
		".":       "50b7a09fd5901737727bab05431af025419b309826ad84ef0e514682368699bb",
		"照片":      "ea743871e870d4d0f07dac13953f86e85a0a9f5c0a1928def2f75a218c7b18f0",
		".hidden": "e86a6b7f2640ebb1ac691eeac0aab7413e5b0173d35b8e567670ec80bdcd9381",
		"a":       fileID, "z": fileID, "照片/x": fileID,
	}
	if len(w.paths) != len(want) || tree != w.paths["."] || len(w.objects) != 9 {
		t.Fatalf("root=%s, paths=%v, descriptors=%d", tree, w.paths, len(w.objects))
	}
	for path, id := range want {
		if got := w.paths[path].String(); got != id {
			t.Errorf("%q: got %s, want %s", path, got, id)
		}
	}
	commit, err := snapshot.Commit(tree, nil, "alice", "備份", -5)
	if err != nil || commit.ID.String() != "12975f860f80a0e78dc5d101000b818c2907920e2abe822bcef9854ecf3a736b" {
		t.Fatalf("initial commit: %s, %v", commit.ID, err)
	}
	next, err := snapshot.Commit(tree, &commit.ID, "alice", "again", 3)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := objectfmt.DecodeCommit(next.Payload)
	if err != nil || len(decoded.Parents) != 1 || decoded.Parents[0] != commit.ID || decoded.Root != tree {
		t.Fatalf("next commit: %+v, %v", decoded, err)
	}
}

func TestScanRepeatedBlocksKeepOffsetsAndFinalRemainder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := make([]byte, chunking.MaxBytes*2+1)
	data[len(data)-1] = 42
	if err := os.WriteFile(filepath.Join(root, "data"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var pos int64
	w := recorder{onBlock: func(d protocol.Descriptor, path string, offset int64) error {
		if path != "data" || pos != offset || len(d.Payload) != 0 {
			t.Fatalf("unexpected block location: %q at %d (want %d)", path, offset, pos)
		}
		got, err := worktree.ReadBlock(ctx, root, path, offset, d)
		if err != nil || !bytes.Equal(got, data[pos:pos+d.Size]) {
			t.Fatalf("reread at %d: %v", pos, err)
		}
		pos += d.Size
		return nil
	}}
	if _, err := snapshot.Scan(ctx, root, &w); err != nil {
		t.Fatal(err)
	}
	if pos != int64(len(data)) || len(w.objects) != 5 || w.objects[0].ID != w.objects[1].ID || w.objects[2].Size != 1 {
		t.Fatalf("unexpected chunk boundaries: %d bytes, %d objects", pos, len(w.objects))
	}
	file, err := objectfmt.DecodeFile(w.objects[3].Payload)
	if err != nil || len(file.Blocks) != 3 || file.Blocks[0] != file.Blocks[1] || file.Blocks[2].ID != w.objects[2].ID {
		t.Fatalf("file: %+v, %v", file, err)
	}
}

func TestScanRejectsUnsafeEntries(t *testing.T) {
	for name, create := range map[string]func(string) error{
		"symlink":   func(p string) error { return os.Symlink(".", p) },
		"fifo":      func(p string) error { return syscall.Mkfifo(p, 0600) },
		"bad\\name": func(p string) error { return os.WriteFile(p, nil, 0600) },
		"\xff":      func(p string) error { return os.WriteFile(p, nil, 0600) },
	} {
		root := t.TempDir()
		if err := create(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshot.Scan(context.Background(), root, &recorder{}); !errors.Is(err, worktree.ErrUnsafe) {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestScanChangesAndWriterErrors(t *testing.T) {
	writeErr := errors.New("index write failed")
	for _, tc := range []struct {
		name   string
		change func(string) error
		want   error
	}{
		{"file mode", func(p string) error { return os.Chmod(p, 0700) }, worktree.ErrChanged},
		{"directory", func(p string) error { return os.Mkdir(p+".new", 0700) }, worktree.ErrChanged},
		{"new sibling", func(p string) error { return os.WriteFile(p+".new", nil, 0600) }, worktree.ErrChanged},
		{"sink", func(string) error { return writeErr }, writeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, "data")
			if err := os.WriteFile(file, []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			w := recorder{onBlock: func(protocol.Descriptor, string, int64) error { return tc.change(file) }}
			if id, err := snapshot.Scan(context.Background(), root, &w); !errors.Is(err, tc.want) || id != (objectfmt.ID{}) {
				t.Fatalf("got %s, %v", id, err)
			}
		})
	}
}

func TestTreeDepthIncludesRoot(t *testing.T) {
	root := t.TempDir()
	deepest := filepath.Join(root, strings.Repeat("d/", objectfmt.MaxDepth-1))
	if err := os.MkdirAll(deepest, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Scan(context.Background(), root, &recorder{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(deepest, "extra"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.Scan(context.Background(), root, &recorder{}); !errors.Is(err, snapshot.ErrLimit) {
		t.Fatalf("too deep: %v", err)
	}
}
