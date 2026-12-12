//go:build linux

package acceptance_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type treeEntry struct {
	mode  os.FileMode
	mtime int64
	data  []byte
}

// Record the actual source before each push, including the root and empty
// directories. The comparison is independent of the client's snapshot index.
func readTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	tree := make(map[string]treeEntry)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := treeEntry{mode: info.Mode(), mtime: info.ModTime().UnixNano()}
		if info.Mode().IsRegular() {
			entry.data, err = os.ReadFile(path)
		} else if !info.IsDir() {
			t.Fatalf("unexpected file type at %s", path)
		}
		tree[name] = entry
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func checkTree(t *testing.T, root string, want map[string]treeEntry) {
	t.Helper()
	got := readTree(t, root)
	for name, expected := range want {
		actual, ok := got[name]
		if !ok {
			t.Fatalf("%s: missing %s", root, name)
		}
		if actual.mode != expected.mode || actual.mtime != expected.mtime {
			t.Fatalf("%s/%s: mode %v mtime %d, want %v and %d", root, name, actual.mode, actual.mtime, expected.mode, expected.mtime)
		}
		if !bytes.Equal(actual.data, expected.data) {
			t.Fatalf("%s/%s: file contents differ", root, name)
		}
		delete(got, name)
	}
	for name := range got {
		t.Fatalf("%s: unexpected entry %s", root, name)
	}
}

func TestRoundTripCLI(t *testing.T) {
	f := newCLI(t, true)
	id := f.createRepo(t, "roundtrip")["id"].(string)
	base := t.TempDir()
	source, mirror := base+"/source", base+"/mirror"
	dirty, exported := base+"/dirty", base+"/exported"
	version := func(head any) object { return object{"repo_id": id, "head": head} }
	clean := func(dir, head string) {
		t.Helper()
		status := f.rag(t, 0, "status", dir)
		check(t, status, object{"repo_id": id, "head": head, "state": "CLEAN"})
		changes, _ := status["changes"].(object)
		check(t, changes, object{"added": []any{}, "modified": []any{}, "deleted": []any{}})
	}
	noOp := func(head string) {
		t.Helper()
		check(t, f.rag(t, 0, "push", mirror, "-m", "no local edits"), version(head))
		check(t, f.rag(t, 0, "repo", "head", id), object{"head": head})
		clean(mirror, head)
	}

	check(t, f.rag(t, 4, "clone", id, t.TempDir()), object{"code": "destination_exists"})
	check(t, f.rag(t, 0, "clone", id, source), version(nil))
	if entries, err := os.ReadDir(source); err != nil || len(entries) != 0 {
		t.Fatalf("empty clone: got %d entries, err %v", len(entries), err)
	}
	if err := os.MkdirAll(source+"/nested/empty", 0700); err != nil {
		t.Fatal(err)
	}
	// Exceed the 4 MiB maximum chunk size with position-dependent binary data.
	payload := make([]byte, (4<<20)+12345)
	for i := range payload {
		payload[i] = byte(i ^ (i >> 8) ^ (i >> 16))
	}
	writePrivate(t, source+"/nested/data.bin", payload)
	writePrivate(t, source+"/nested/note", []byte("first version"))
	writePrivate(t, source+"/zero", nil)
	writePrivate(t, source+"/obsolete", []byte("only in the first version"))
	for name, mode := range map[string]os.FileMode{"nested/data.bin": 0640, "nested": 0750} {
		path := source + "/" + name
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000, 123456789)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	firstTree := readTree(t, source)
	first := f.commit(t, source, id, "first push from empty clone")
	for _, dir := range []string{mirror, dirty} {
		check(t, f.rag(t, 0, "clone", id, dir), version(first))
		checkTree(t, dir, firstTree)
		clean(dir, first)
	}
	noOp(first)

	writePrivate(t, dirty+"/nested/note", []byte("unpublished edit"))
	if err := os.Remove(dirty + "/zero"); err != nil {
		t.Fatal(err)
	}
	localTree := readTree(t, dirty)
	payload[len(payload)-1] ^= 0xff
	writePrivate(t, source+"/nested/data.bin", payload)
	writePrivate(t, source+"/nested/note", []byte("second version"))
	writePrivate(t, source+"/new", []byte("added remotely"))
	if err := os.Remove(source + "/obsolete"); err != nil {
		t.Fatal(err)
	}
	secondTree := readTree(t, source)
	second := f.commit(t, source, id, "edit, add and delete")
	if first == second {
		t.Fatal("updated snapshot did not advance HEAD")
	}

	f.useToken(t, "alice", "repo:read")
	check(t, f.rag(t, 4, "pull", dirty), object{"code": "local_changes"})
	checkTree(t, dirty, localTree)
	check(t, f.rag(t, 0, "status", dirty), object{"repo_id": id, "head": first, "state": "MODIFIED"})
	check(t, f.rag(t, 0, "pull", mirror), version(second))
	checkTree(t, mirror, secondTree)
	clean(mirror, second)

	check(t, f.rag(t, 0, "export", id, first, exported), version(first))
	check(t, f.rag(t, 0, "repo", "head", id), object{"head": second})
	checkTree(t, exported, firstTree)
	check(t, f.rag(t, 4, "status", exported), object{"code": "not_initialized"})
	check(t, f.rag(t, 4, "export", id, second, exported), object{"code": "destination_exists"})
	checkTree(t, exported, firstTree)
	clean(mirror, second)
	f.useToken(t, "alice", repoScopes)
	noOp(second)
}
