//go:build linux && cgo

package acceptance_test

import (
	"os"
	"testing"
)

func TestHistoryCLI(t *testing.T) {
	f := newCLI(t, true)
	id := f.createRepo(t, "versions")["id"].(string)
	dir := t.TempDir()
	f.rag(t, 0, "init", id, dir)
	check(t, f.rag(t, 0, "log", id), object{"commits": []any{}, "next_cursor": nil})
	writePrivate(t, dir+"/sample", []byte("original"))
	first := f.commit(t, dir, id, "version 1")
	writePrivate(t, dir+"/sample", []byte("replacement"))
	second := f.commit(t, dir, id, "version 2")
	page := f.rag(t, 0, "log", id, "--limit", "1")
	check(t, page, object{"next_cursor": first})
	check(t, page["commits"].([]any)[0].(object), object{"id": second, "parent": first, "message": "version 2", "retained": true})
	older := f.rag(t, 0, "log", id, "--cursor", first)
	check(t, older, object{"next_cursor": nil})
	row := older["commits"].([]any)[0].(object)
	check(t, row, object{"id": first, "parent": nil, "retained": true})
	f.rag(t, 2, "restore", first, dir)
	f.rag(t, 2, "prune", id, first)
	check(t, f.rag(t, 4, "prune", id, second, "--confirm"), object{"code": "conflict"})
	f.checkRemote(t, id, second, len("originalreplacement"))
	f.useToken(t, "alice", "repo:read")
	check(t, f.rag(t, 3, "restore", first, dir, "--confirm"), object{"code": "insufficient_scope"})
	check(t, f.rag(t, 3, "prune", id, first, "--confirm"), object{"code": "insufficient_scope"})
	f.useToken(t, "alice", repoScopes)
	result := f.rag(t, 0, "restore", first, dir, "--confirm")
	restored := result["head"].(string)
	if !commitID.MatchString(restored) || restored == first || restored == second {
		t.Fatal("restore must append a new commit")
	}
	check(t, f.rag(t, 0, "repo", "head", id), object{"head": restored})
	check(t, f.rag(t, 0, "status", dir), object{"head": second, "state": "CLEAN"})
	if b, err := os.ReadFile(dir + "/sample"); err != nil || string(b) != "replacement" {
		t.Fatal("restore modified local files")
	}
	check(t, f.rag(t, 4, "restore", first, dir, "--confirm"), object{"code": "head_conflict"})
	check(t, f.rag(t, 0, "pull", dir), object{"head": restored})
	if b, err := os.ReadFile(dir + "/sample"); err != nil || string(b) != "original" {
		t.Fatal("pull after restore did not recover the original")
	}
	check(t, f.rag(t, 0, "prune", id, second, "--confirm"), object{"id": second, "retained": false})
	f.checkRemote(t, id, restored, len("original"))
	history := f.rag(t, 0, "log", id)["commits"].([]any)
	if len(history) != 3 {
		t.Fatalf("got %d records, want three", len(history))
	}
	check(t, history[0].(object), object{"id": restored, "parent": second, "root": row["root"], "retained": true})
	check(t, history[1].(object), object{"id": second, "parent": first, "retained": false})
	exported := t.TempDir() + "/pruned"
	check(t, f.rag(t, 1, "export", id, second, exported), object{"http_status": 404.0, "code": "not_found"})
	if _, err := os.Lstat(exported); !os.IsNotExist(err) {
		t.Fatal("exported a pruned version")
	}
	check(t, f.rag(t, 4, "restore", second, dir, "--confirm"), object{"http_status": 409.0, "code": "incomplete"})
	check(t, f.rag(t, 0, "status", dir), object{"head": restored, "state": "CLEAN"})
}
