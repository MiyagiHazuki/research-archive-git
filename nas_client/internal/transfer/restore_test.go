//go:build linux && cgo

package transfer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

type restoreServer struct {
	*pushServer
	first     protocol.RestoreRequest
	committed objectfmt.ID
	calls     int
	denied    bool
}

func (p *restoreServer) Restore(_ context.Context, repo string, in protocol.RestoreRequest) (protocol.Session, error) {
	if p.denied {
		return protocol.Session{}, &protocol.APIError{Status: 403, Code: "insufficient_scope"}
	}
	p.calls++
	if p.calls == 1 {
		p.first = in
		p.repo.Head = &p.committed
		return protocol.Session{}, context.Canceled // remote transaction committed, local reply lost
	}
	if in.IdempotencyKey == "" || in.IdempotencyKey != p.first.IdempotencyKey || in.Commit != p.first.Commit || !sameHead(in.BaseHead, p.first.BaseHead) {
		return protocol.Session{}, errors.New("changed restore input on replay")
	}
	return protocol.Session{RepoID: repo, Operation: "restore", BaseHead: in.BaseHead, Target: p.committed, State: "COMMITTED", Result: &p.committed}, nil
}

func TestRestoreReplayDoesNotRebaseLocalFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	ctx := context.Background()
	old, source := objectfmt.ID{1}, objectfmt.ID{2}
	p := &restoreServer{pushServer: &pushServer{repo: protocol.Repo{ID: strings.Repeat("a", 32), Name: "Data", Owner: "alice", Head: &old}}, committed: objectfmt.ID{3}}
	const origin = "https://localhost"
	co, err := Open(ctx, root, origin, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	co.record = record{Origin: origin, Owner: p.repo.Owner, RepoID: p.repo.ID, Head: &old, Tree: &objectfmt.ID{5}}
	if _, err := co.Restore(ctx, source); !errors.Is(err, context.Canceled) {
		t.Fatalf("first restore: %v", err)
	}
	if err := co.Close(); err != nil {
		t.Fatal(err)
	}
	p.repo.Head = &objectfmt.ID{4} // a third party has already pushed again
	reopened, err := Open(ctx, root, origin, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := reopened.Abort(ctx); !errors.Is(err, ErrRestorePending) || p.calls != 1 {
		t.Fatal("abort attempted to dispatch restore")
	}
	p.denied = true
	if _, err := reopened.Resume(ctx); err == nil || reopened.record.Pending == nil {
		t.Fatal("a rejected credential erased an unresolved restore key")
	}
	p.denied = false
	result, err := reopened.Resume(ctx)
	if err != nil || p.calls != 2 || !sameHead(result.Head, &p.committed) || !sameHead(reopened.record.Head, &old) || reopened.record.Pending != nil {
		t.Fatalf("wrong restore replay: %+v %v", result, err)
	}
	if _, err := reopened.Resume(ctx); !errors.Is(err, ErrIdle) {
		t.Fatal("restore not settled")
	}
}
