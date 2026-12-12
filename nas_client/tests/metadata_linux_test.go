//go:build linux

package acceptance_test

import "testing"

func TestMetadataCLI(t *testing.T) {
	f := newCLI(t, false)
	check(t, f.rag(t, 0, "capabilities"), object{"protocol_version": 1.0, "transfers_enabled": false})
	const quota = float64(1 << 30)
	check(t, f.rag(t, 0, "quota"), object{"limit_bytes": quota, "available_bytes": quota, "used_bytes": 0.0, "reserved_bytes": 0.0})

	first, second := f.createRepo(t, "alpha"), f.createRepo(t, "beta")
	check(t, f.rag(t, 4, "repo", "create", "alpha"), object{"code": "repo_exists", "retryable": false})
	if first["id"].(string) > second["id"].(string) {
		first, second = second, first
	}
	id := first["id"].(string)
	page := f.rag(t, 0, "repo", "list", "--limit", "1")
	check(t, page, object{"repos": []any{first}, "next_cursor": id})
	last := object{"repos": []any{second}, "next_cursor": nil}
	check(t, f.rag(t, 0, "repo", "list", "--limit", "1", "--cursor", id), last)
	check(t, f.rag(t, 0, "repo", "get", id), first)
	check(t, f.rag(t, 0, "repo", "head", id), object{"head": nil})
	check(t, f.rag(t, 2, "repo", "delete", id), object{"code": "confirmation_required"})
	check(t, f.rag(t, 0, "repo", "get", id), first)
	impact := f.rag(t, 0, "repo", "delete", id, "--confirm")
	check(t, impact, object{"action": "repo.delete", "repo": first["name"], "repositories": 1.0, "dry_run": false})
	check(t, f.rag(t, 0, "repo", "list", "--limit", "1"), last)
	check(t, f.rag(t, 1, "repo", "get", id), object{"code": "not_found"})

	denied := f.rag(t, 3, "language", "get")
	check(t, denied, object{"code": "insufficient_scope"})
	if msg, _ := denied["message"].(string); msg == "" {
		t.Fatal("permission denial lacks a message")
	}
	f.useToken(t, "alice", "repo:write")
	check(t, f.rag(t, 3, "repo", "list"), object{"code": "insufficient_scope"})
	check(t, f.rag(t, 3, "repo", "get", second["id"].(string)), object{"code": "insufficient_scope"})
	f.useToken(t, "alice", "repo:read")
	check(t, f.rag(t, 3, "repo", "delete", second["id"].(string), "--confirm"), object{"code": "insufficient_scope"})
	check(t, f.rag(t, 0, "repo", "get", second["id"].(string)), second)

	f.run(t, "ragctl", 0, "user", "create", "bob", "--quota", "1GiB")
	f.useToken(t, "bob", repoScopes)
	check(t, f.rag(t, 0, "repo", "list"), object{"repos": []any{}})
	check(t, f.rag(t, 1, "repo", "get", second["id"].(string)), object{"code": "not_found"})

	f.useToken(t, "alice", "profile:language")
	check(t, f.rag(t, 3, "capabilities"), object{"code": "insufficient_scope"})
	check(t, f.rag(t, 0, "language", "get"), object{"language": nil})
	check(t, f.rag(t, 0, "language", "set", "zh-Hant"), object{"language": "zh-Hant"})
	check(t, f.rag(t, 0, "language", "get"), object{"language": "zh-Hant"})
	check(t, f.rag(t, 0, "language", "reset"), object{"language": nil})
	check(t, f.rag(t, 0, "language", "get"), object{"language": nil})
}
