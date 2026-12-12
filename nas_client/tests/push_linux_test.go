//go:build linux

package acceptance_test

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"
)

var commitID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (f *cliFixture) changes(t *testing.T, dir, id string, head any) object {
	t.Helper()
	status := f.rag(t, 0, "status", dir)
	check(t, status, object{"repo_id": id, "head": head})
	changes, _ := status["changes"].(object)
	for _, key := range []string{"added", "modified", "deleted"} {
		if _, ok := changes[key].([]any); !ok {
			t.Fatalf("status: changes.%s must be an array", key)
		}
	}
	return changes
}

func (f *cliFixture) commit(t *testing.T, dir, id, message string) string {
	t.Helper()
	result := f.rag(t, 0, "push", dir, "-m", message)
	check(t, result, object{"repo_id": id, "state": "COMMITTED"})
	head, _ := result["head"].(string)
	if !commitID.MatchString(head) {
		t.Fatal("committed push lacks a valid HEAD")
	}
	return head
}

// Query ragd independently of the workspace's recorded base and push result.
func (f *cliFixture) checkRemote(t *testing.T, id string, head any, used int) {
	t.Helper()
	check(t, f.rag(t, 0, "repo", "head", id), object{"head": head})
	check(t, f.rag(t, 0, "quota"), object{"used_bytes": float64(used), "reserved_bytes": 0.0})
}

func TestPushCLI(t *testing.T) {
	f := newCLI(t, true)
	check(t, f.rag(t, 0, "capabilities"), object{"transfers_enabled": true})
	id := f.createRepo(t, "archive")["id"].(string)
	dir, stale := t.TempDir(), t.TempDir()
	const shared = "shared block\n"
	if err := os.Mkdir(dir+"/nested", 0700); err != nil {
		t.Fatal(err)
	}
	writePrivate(t, dir+"/nested/data", []byte(shared))
	writePrivate(t, dir+"/copy", []byte(shared))
	writePrivate(t, dir+"/empty", nil)
	writePrivate(t, stale+"/other", []byte("independent changes"))
	// Both worktrees start from the same null HEAD, before either publishes.
	for _, root := range []string{dir, stale} {
		check(t, f.rag(t, 0, "init", id, root), object{"repo_id": id, "head": nil})
	}
	initial := f.changes(t, dir, id, nil)
	check(t, initial, object{"modified": []any{}, "deleted": []any{}})
	for _, path := range []string{"nested/data", "copy", "empty"} {
		if !slices.Contains(initial["added"].([]any), any(path)) {
			t.Fatalf("status omitted added file %q", path)
		}
	}

	t.Run("changed origin", func(t *testing.T) {
		// Even if the profile name stays the same, reject its new origin before dialing.
		other, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		f.setProfile(t, "local", other.Addr().String())
		defer f.setProfile(t, "local", f.addr)
		check(t, f.rag(t, 4, "push", dir, "-m", "wrong origin"), object{"code": "origin_mismatch"})
		if err := other.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if conn, err := other.Accept(); err == nil {
			conn.Close()
			t.Fatal("push contacted the wrong origin")
		} else if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	})
	f.checkRemote(t, id, nil, 0)

	t.Run("read only cannot create a push", func(t *testing.T) {
		f.useToken(t, "alice", "repo:read")
		defer f.useToken(t, "alice", repoScopes)
		check(t, f.rag(t, 3, "push", dir, "-m", "unauthorized"), object{"code": "insufficient_scope"})
		check(t, f.rag(t, 0, "status", dir), object{"state": "MODIFIED", "head": nil})
	})

	clean := object{"added": []any{}, "modified": []any{}, "deleted": []any{}}
	first := f.commit(t, dir, id, "initial snapshot")
	f.checkRemote(t, id, first, len(shared)) // Two copies, one charged Block; no bytes for the empty file.
	check(t, f.changes(t, dir, id, first), clean)
	check(t, f.rag(t, 0, "push", dir, "-m", "no edits"), object{"repo_id": id, "state": "UNCHANGED", "head": first})
	f.checkRemote(t, id, first, len(shared))

	t.Run("stale base", func(t *testing.T) {
		check(t, f.rag(t, 4, "push", stale, "-m", "stale"), object{"code": "head_conflict"})
		f.checkRemote(t, id, first, len(shared))
		check(t, f.changes(t, stale, id, nil), object{"added": []any{"other"}})
	})

	const edited = "new content in the second version\n"
	writePrivate(t, dir+"/copy", []byte(edited))
	if err := os.Remove(dir + "/empty"); err != nil {
		t.Fatal(err)
	}
	check(t, f.changes(t, dir, id, first), object{"added": []any{}, "modified": []any{"copy"}, "deleted": []any{"empty"}})
	second := f.commit(t, dir, id, "edit copy and remove empty file")
	if second == first {
		t.Fatal("repush did not advance HEAD")
	}
	f.checkRemote(t, id, second, len(shared)+len(edited))
	check(t, f.changes(t, dir, id, second), clean)

	t.Run("missing list shrinks while pages are uploaded", func(t *testing.T) {
		// More unique blocks than one 100-item page, with no overlap with the first two snapshots.
		many := f.createRepo(t, "pages")["id"].(string)
		root := t.TempDir()
		used := len(shared) + len(edited)
		for i := 0; i < 103; i++ {
			name := fmt.Sprintf("data-%03d", i)
			writePrivate(t, root+"/"+name, []byte(name))
			used += len(name)
		}
		f.rag(t, 0, "init", many, root)
		head := f.commit(t, root, many, "paged missing blocks")
		f.checkRemote(t, many, head, used)
	})

	t.Run("reserve denied", func(t *testing.T) {
		f.run(t, "ragctl", 0, "user", "create", "limited", "--quota", "1B")
		f.useToken(t, "limited", repoScopes)
		limited := f.createRepo(t, "small")["id"].(string)
		root := t.TempDir()
		writePrivate(t, root+"/large", []byte("too large"))
		check(t, f.rag(t, 0, "init", limited, root), object{"repo_id": limited, "head": nil})
		denied := object{"code": "quota_exceeded"}
		check(t, f.rag(t, 4, "push", root, "-m", "over quota"), denied)
		f.checkRemote(t, limited, nil, 0)
		check(t, f.rag(t, 4, "resume", root), denied)
		check(t, f.rag(t, 0, "abort", root), object{"repo_id": limited, "head": nil})
		f.checkRemote(t, limited, nil, 0)
		check(t, f.changes(t, root, limited, nil), object{"added": []any{"large"}})
	})

	// A fresh CLI process must discover new edits without a listener or token.
	f.stop()
	if err := os.Remove(f.dir + "/token"); err != nil {
		t.Fatal(err)
	}
	writePrivate(t, dir+"/offline", []byte("offline"))
	check(t, f.changes(t, dir, id, second), object{"added": []any{"offline"}, "deleted": []any{}})
}
