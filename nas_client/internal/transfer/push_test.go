package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

// The fake models one server session; its state survives reopening the client.
type pushServer struct {
	repo                     protocol.Repo
	session                  protocol.Session
	opened                   int
	request                  protocol.CreatePush
	part                     []byte
	missing                  []objectfmt.ID
	mode                     string
	finalizes, gets, uploads int
}

func (p *pushServer) GetRepo(context.Context, string) (protocol.Repo, error) { return p.repo, nil }
func (p *pushServer) Capabilities(context.Context) (protocol.Capabilities, error) {
	return protocol.Capabilities{ProtocolVersion: 1, ObjectFormatVersion: 1, TransfersEnabled: true, LeaseSeconds: 1800, MaxManifestParts: 4096, MaxManifestDescriptors: 8192, MaxManifestPartBytes: 8 << 20, MaxSnapshotObjects: 1 << 20, MaxStagedBytes: 256 << 20, MaxBlockBytes: 4 << 20, MaxMetadataObjectBytes: 4 << 20, MaxListLimit: 256}, nil
}
func (p *pushServer) CreatePush(_ context.Context, id string, in protocol.CreatePush) (protocol.Session, error) {
	p.opened++
	if p.session.ID != "" {
		if in != p.request {
			return protocol.Session{}, errors.New("changed the original request")
		}
		return p.session, nil
	}
	p.request = in
	p.session = protocol.Session{Operation: "push", ID: strings.Repeat("b", 32), RepoID: id, Target: in.Target, BaseHead: in.BaseHead, State: "CREATED", ExpiresNS: time.Now().Add(30 * time.Minute).UnixNano()}
	if p.mode == "lost create" {
		return protocol.Session{}, remote.ErrUnavailable
	}
	return p.session, nil
}
func (p *pushServer) GetPush(context.Context, string) (protocol.Session, error) {
	p.gets++
	if p.session.State == "VERIFYING" && (p.mode != "async" || p.gets > 30) {
		p.commit()
	}
	return p.session, nil
}
func (p *pushServer) RenewPush(context.Context, string) (protocol.Session, error) {
	p.session.ExpiresNS = time.Now().Add(30 * time.Minute).UnixNano()
	return p.session, nil
}
func (p *pushServer) AbortPush(context.Context, string) (protocol.Session, error) {
	p.session.State = "ABORTED"
	return p.session, nil
}
func (p *pushServer) StagePart(_ context.Context, _ string, n int, raw []byte) error {
	if n != 0 || p.part != nil && !bytes.Equal(raw, p.part) {
		return errors.New("manifest not replayed byte for byte")
	}
	p.part = bytes.Clone(raw)
	if p.mode == "interrupted" {
		return context.Canceled
	}
	var objects []protocol.Descriptor
	if err := json.Unmarshal(raw, &objects); err != nil {
		return err
	}
	for _, d := range objects {
		if d.Kind == objectfmt.Block {
			p.missing = append(p.missing, d.ID)
		}
	}
	return nil
}
func (p *pushServer) Reserve(context.Context, string, protocol.Seal) (protocol.Session, error) {
	if p.mode == "quota" {
		return protocol.Session{}, &protocol.APIError{Status: 507, Code: "quota_exceeded"}
	}
	p.session.State = "RESERVED"
	if p.mode == "near expiry" {
		p.session.ExpiresNS = time.Now().Add(time.Minute).UnixNano()
	}
	return p.session, nil
}
func (p *pushServer) Missing(context.Context, string, string, int) (protocol.MissingPage, error) {
	return protocol.MissingPage{Missing: p.missing}, nil
}
func (p *pushServer) Upload(_ context.Context, _ string, id objectfmt.ID, raw []byte) error {
	if string(raw) != "hello" || len(p.missing) != 1 || id != p.missing[0] {
		return errors.New("unexpected block")
	}
	p.missing = nil
	p.uploads++
	return nil
}
func (p *pushServer) commit() {
	p.session.State = "COMMITTED"
	p.session.Result = &p.session.Target
	p.repo.Head = &p.session.Target
}
func (p *pushServer) Finalize(context.Context, string) (protocol.Session, error) {
	p.finalizes++
	if p.mode == "near expiry" && time.Until(time.Unix(0, p.session.ExpiresNS)) < 15*time.Minute {
		return protocol.Session{}, errors.New("verification started without a fresh lease")
	}
	if len(p.missing) != 0 {
		return protocol.Session{}, errors.New("premature finalize")
	}
	switch p.mode {
	case "conflict":
		p.session.State = "FAILED"
		return protocol.Session{}, &protocol.APIError{Code: "head_conflict", Status: 409}
	case "async":
		p.session.State = "VERIFYING"
		return p.session, nil
	case "lost finalize":
		p.commit()
		return protocol.Session{}, remote.ErrUnavailable
	case "crash after commit":
		p.commit()
		return protocol.Session{}, context.Canceled
	case "wrong result":
		p.commit()
		p.session.Result = &objectfmt.ID{1}
		return p.session, nil
	}
	p.commit()
	return p.session, nil
}

func TestPushReconciliation(t *testing.T) {
	for _, mode := range []string{"lost create", "interrupted", "async", "near expiry", "lost finalize", "crash after commit", "conflict", "quota", "wrong result"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "data"), []byte("hello"), 0600); err != nil {
				t.Fatal(err)
			}
			server := &pushServer{repo: protocol.Repo{ID: strings.Repeat("a", 32), Name: "test", Owner: "alice"}, mode: mode}
			open := func() *Coordinator {
				c, err := Open(ctx, dir, "https://localhost", server, nil)
				if err != nil {
					t.Fatal(err)
				}
				c.policy.wait = func(ctx context.Context, d time.Duration) error {
					if d > time.Minute {
						<-ctx.Done()
					}
					return ctx.Err()
				}
				return c
			}
			c := open()
			defer func() { c.Close() }()
			if _, err := c.Init(ctx, server.repo.ID); err != nil {
				t.Fatal(err)
			}
			result, err := c.Push(ctx, "one")
			switch mode {
			case "quota":
				var api *protocol.APIError
				if !errors.As(err, &api) || api.Status != 507 || server.uploads != 0 || server.finalizes != 0 {
					t.Fatalf("quota: %v", err)
				}
				result, err = c.Abort(ctx)
				if err != nil || result.State != "ABORTED" || result.Head != nil {
					t.Fatalf("abort: %+v %v", result, err)
				}
				return
			case "conflict", "wrong result":
				if err == nil || c.record.Head != nil || server.finalizes != 1 {
					t.Fatal("accepted missing or inconsistent result")
				}
				return
			case "interrupted", "crash after commit":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("not interrupted: %v", err)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				server.mode = ""
				c = open()
				status, e := c.Status(ctx)
				if e != nil || status.State != "PENDING" {
					t.Fatalf("lost journal: %v %v", status, e)
				}
				result, err = c.Resume(ctx)
			}
			if err != nil || result.State != "COMMITTED" || !sameHead(result.Head, server.repo.Head) || server.uploads != 1 || server.finalizes != 1 || server.request.IdempotencyKey == "" {
				t.Fatalf("%+v %v (%d uploads %d finalizes)", result, err, server.uploads, server.finalizes)
			}
			if mode == "lost create" && server.opened != 2 {
				t.Fatal("did not replay create")
			}
			if mode == "async" && server.gets != 31 {
				t.Fatal("verification did not continue past the former 30-poll cutoff")
			}
			if mode == "lost finalize" && server.gets != 1 {
				t.Fatal("did not reconcile using original session")
			}
		})
	}
}

func TestResumeRefusesChangedBlockAndProtectedDirectory(t *testing.T) {
	ctx := context.Background()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "private")
	if err := os.WriteFile(path, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	server := &pushServer{repo: protocol.Repo{ID: strings.Repeat("a", 32), Name: "test", Owner: "alice"}, mode: "interrupted"}
	if _, err := Open(ctx, dir, "https://localhost", server, []string{path}); !errors.Is(err, worktree.ErrUnsafe) {
		t.Fatalf("accepted credential path: %v", err)
	}
	co, err := Open(ctx, dir, "https://localhost", server, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	if _, err := co.Init(ctx, server.repo.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := co.Push(ctx, "one"); !errors.Is(err, context.Canceled) {
		t.Fatalf("push: %v", err)
	}
	if err := os.WriteFile(path, []byte("world"), 0600); err != nil {
		t.Fatal(err)
	}
	server.mode = ""
	if _, err := co.Resume(ctx); !errors.Is(err, worktree.ErrChanged) || server.uploads != 0 || server.finalizes != 0 {
		t.Fatalf("changed input reached server: %v", err)
	}
}

func TestRenewalFailureCancelsWork(t *testing.T) {
	c := Coordinator{policy: policy{time.Now, func(context.Context, time.Duration) error { return nil }}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	refused := &protocol.APIError{Status: 403, Code: "permission_denied"}
	err := c.withLease(ctx, protocol.Session{}, 1800, func(context.Context) (protocol.Session, error) { return protocol.Session{}, refused }, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	if !errors.Is(err, refused) {
		t.Fatalf("lost reason: %v", err)
	}
}
