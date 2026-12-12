package storage

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
	"rag.local/nas/pkg/objectfmt"
)

// A small valid File followed by a corrupt full-sized Tree. Its actual
// payload length determines whether the Tree belongs on the current page.
func verificationFixture(t testing.TB) (s *Store, key, sid, file, tree string) {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "verification.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO users(username,quota_bytes) VALUES('alice',1)")
	key, err = s.Namespace(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	sid, tree = strings.Repeat("a", 32), strings.Repeat("f", 64)
	payload, err := (objectfmt.FileData{}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := objectfmt.PayloadID(objectfmt.File, payload)
	if err != nil {
		t.Fatal(err)
	}
	file = digest.String()
	exec("INSERT INTO repositories(id,owner,name) VALUES(?,'alice','repo')", sid)
	exec(`INSERT INTO sessions(id,storage_key,repo_id,operation,target,state,created_ns,expires_ns)
		VALUES(?,?,?,'pull',?,'RESERVED',1,?)`, sid, key, sid, tree, time.Now().Add(time.Hour).UnixNano())
	exec(`INSERT INTO objects(storage_key,id,kind,size_bytes,payload,stored_ns)
		VALUES(?,?,2,?,?,1),(?,?,3,?,zeroblob(?),1)`, key, file, len(payload), payload, key, tree, objectfmt.MaxPayloadBytes, objectfmt.MaxPayloadBytes)
	exec(`INSERT INTO leases(session,storage_key,id,kind,size_bytes,units)
		SELECT ?,storage_key,id,kind,size_bytes,1 FROM objects`, sid)
	return s, key, sid, file, tree
}

func TestPullManifestCorruptLookahead(t *testing.T) {
	s, _, sid, file, tree := verificationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, limit := range []int{1, 2} {
		p, err := s.PullManifest(ctx, "alice", sid, "", limit)
		if err != nil || len(p.Objects) != 1 || p.Objects[0].ID != file || p.Next == nil || *p.Next != file {
			t.Fatalf("limit %d: %d objects, cursor %v, error %v", limit, len(p.Objects), p.Next, err)
		}
	}
	refused := func(after string) {
		t.Helper()
		_, err := s.PullManifest(ctx, "alice", sid, after, 2)
		var e *transaction.Error
		if !errors.Is(err, transaction.ErrIncomplete) || !errors.As(err, &e) || e.Details["object"] != tree {
			t.Fatalf("after %q: expected incomplete for %s, got %v", after, tree, err)
		}
	}
	refused(file)
	if _, err := s.db.ExecContext(ctx, "DELETE FROM objects WHERE id=?", tree); err != nil {
		t.Fatal(err)
	}
	// A missing payload takes no space. Its large lease must not defer the error.
	refused("")
}

func TestRestoreStructuredEdges(t *testing.T) {
	s, key, _, file, tree := verificationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := restoreRun{report: func(adminapi.MaintenanceProgress) error {
		// Progress must run after every row has released the only connection.
		return s.db.PingContext(ctx)
	}}
	if err := r.structured(ctx, s, key, file); err != nil || r.p.Scanned != 1 {
		t.Fatalf("valid File: %d scanned, %v", r.p.Scanned, err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO object_edges(storage_key,source,ordinal,target,kind,expected_length)
		VALUES(?,?,0,?,1,5)`, key, file, tree); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{file, tree, strings.Repeat("0", 64)} {
		err := r.structured(ctx, s, key, id)
		if !errors.Is(err, ErrBackupInvalid) || r.p.Scanned != 1 {
			t.Fatalf("invalid %s: %d scanned, %v", id, r.p.Scanned, err)
		}
	}
	five, six := int64(5), int64(6)
	for _, tc := range []struct {
		want  Edge
		match bool
	}{
		{Edge{tree, 1, &five}, true}, {Edge{tree, 1, &six}, false}, {Edge{tree, 1, nil}, false},
		{Edge{tree, 2, &five}, false}, {Edge{file, 1, &five}, false},
	} {
		if ok, err := s.matchObjectEdges(ctx, key, file, []Edge{tc.want}); err != nil || ok != tc.match {
			t.Fatalf("edge %+v: match %t, %v", tc.want, ok, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE object_edges SET ordinal=1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.matchObjectEdges(ctx, key, file, []Edge{{tree, 1, &five}}); err != nil || ok {
		t.Fatalf("wrong ordinal: match %t, %v", ok, err)
	}
}

func BenchmarkPullManifestLookahead(b *testing.B) {
	s, _, sid, file, _ := verificationFixture(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, err := s.PullManifest(context.Background(), "alice", sid, "", 2)
		if err != nil || p.Next == nil || *p.Next != file {
			b.Fatalf("cursor %v, error %v", p.Next, err)
		}
	}
}

func BenchmarkVerifyUnexpectedEdges(b *testing.B) {
	s, key, _, file, _ := verificationFixture(b)
	_, err := s.db.Exec(`WITH RECURSIVE ord(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM ord WHERE i+1<?)
		INSERT INTO object_edges(storage_key,source,ordinal,target,kind,expected_length)
		SELECT ?,?,i,?,1,1 FROM ord`, objectfmt.MaxEntries, key, file, file)
	if err != nil {
		b.Fatal(err)
	}
	session := transaction.Session{StorageKey: key}
	lease := leaseInfo{id: file, kind: int(objectfmt.File)}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.verifyIndexed(context.Background(), session, lease); !errors.Is(err, transaction.ErrIncomplete) {
			b.Fatalf("unexpected edges: %v", err)
		}
	}
}
