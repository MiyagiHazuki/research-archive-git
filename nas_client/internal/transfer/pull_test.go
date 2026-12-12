//go:build linux && cgo

package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/nas/pkg/objectfmt"
)

// The server can move HEAD independently of the leased commit. A single
// block keeps the partial offsets and request transcript deterministic.
type pullServer struct {
	*pushServer
	data        []byte
	descriptors []protocol.Descriptor
	requested   []objectfmt.ID
	offsets     []int64
	mode        string
	closes      int
	beforeRead  func() error
}

func pullFixture(t *testing.T, mode string) *pullServer {
	t.Helper()
	p := &pullServer{mode: mode, data: []byte("partial download"), pushServer: &pushServer{repo: protocol.Repo{ID: strings.Repeat("a", 32), Name: "test", Owner: "alice"}}}
	id, err := objectfmt.PayloadID(objectfmt.Block, p.data)
	if err != nil {
		t.Fatal(err)
	}
	p.descriptors = append(p.descriptors, protocol.Descriptor{ID: id, Kind: objectfmt.Block, Size: int64(len(p.data))})
	add := func(obj objectfmt.Object) objectfmt.ID {
		b, err := obj.Encode()
		if err != nil {
			t.Fatal(err)
		}
		id, err := obj.ID()
		if err != nil {
			t.Fatal(err)
		}
		p.descriptors = append(p.descriptors, protocol.Descriptor{ID: id, Kind: obj.Kind(), Size: int64(len(b)), Payload: b})
		return id
	}
	n := int64(len(p.data))
	file := add(objectfmt.FileData{Mode: 0640, Mtime: 123456789, Size: n, Blocks: []objectfmt.BlockRef{{ID: id, Length: n}}})
	root := add(objectfmt.TreeData{Mode: 0700, Mtime: 987654321, Entries: []objectfmt.TreeEntry{{Kind: objectfmt.File, Name: "data", ID: file}}})
	commit := add(objectfmt.CommitData{Root: root, Author: "alice", Time: 11111111, Message: "fixture"})
	p.repo.Head = &commit
	slices.SortFunc(p.descriptors, func(a, b protocol.Descriptor) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	return p
}

func (p *pullServer) CreatePull(_ context.Context, repo string, id *objectfmt.ID) (protocol.Session, error) {
	if id == nil {
		id = p.repo.Head
	}
	p.requested = append(p.requested, *id)
	p.session = protocol.Session{ID: strings.Repeat("c", 32), RepoID: repo, Operation: "pull", State: "RESERVED", Target: *id, ExpiresNS: time.Now().Add(time.Minute * 30).UnixNano()}
	return p.session, nil
}
func (p *pullServer) GetPull(context.Context, string) (protocol.Session, error) {
	return p.session, nil
}
func (p *pullServer) RenewPull(context.Context, string) (protocol.Session, error) {
	return p.session, nil
}
func (p *pullServer) ClosePull(context.Context, string) (protocol.Session, error) {
	p.closes++
	if p.session.State == "ABORTED" {
		return protocol.Session{}, &protocol.APIError{Status: 409, Code: "conflict"}
	}
	p.session.State = "ABORTED"
	if p.mode == "lost close" {
		return protocol.Session{}, remote.ErrUnavailable
	}
	return p.session, nil
}
func (p *pullServer) PullManifest(_ context.Context, _ string, cursor string, _ int) (protocol.ManifestPage, error) {
	for i, d := range p.descriptors {
		if d.ID.String() <= cursor {
			continue
		}
		page := protocol.ManifestPage{Objects: []protocol.Descriptor{d}}
		if i+1 < len(p.descriptors) {
			last := d.ID.String()
			page.NextCursor = &last
		}
		return page, nil
	}
	return protocol.ManifestPage{}, errors.New("invalid cursor")
}
func (p *pullServer) Download(_ context.Context, _ string, _ objectfmt.ID, _ int64, offset int64) (io.ReadCloser, int64, error) {
	if p.beforeRead != nil {
		if err := p.beforeRead(); err != nil {
			return nil, 0, err
		}
		p.beforeRead = nil
	}
	p.offsets = append(p.offsets, offset)
	data := p.data
	if len(p.offsets) == 1 && p.mode != "lost close" {
		data = data[:4]
	} else {
		switch p.mode {
		case "interrupt":
			return nil, 0, context.Canceled
		case "restart":
			offset = 0
		case "range denied":
			if offset > 0 {
				return nil, 0, &protocol.APIError{Status: 416, Code: "invalid_range"}
			}
		case "corrupt":
			data = bytes.Repeat([]byte("X"), len(data))
		}
	}
	return io.NopCloser(bytes.NewReader(data[offset:])), offset, nil
}

func TestPullGuardsEditsMadeDuringDownload(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx, dir := context.Background(), t.TempDir()
	p := pullFixture(t, "restart")
	co, err := Open(ctx, dir, "https://localhost", p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer co.Close()
	newHead := p.repo.Head
	p.repo.Head = nil
	if _, err := co.Init(ctx, p.repo.ID); err != nil {
		t.Fatal(err)
	}
	p.repo.Head = newHead
	path := filepath.Join(dir, "data")
	p.beforeRead = func() error { return os.WriteFile(path, []byte("new local work"), 0600) }
	if _, err := co.Pull(ctx); !errors.Is(err, ErrDirty) {
		t.Fatalf("dirty switch: %v", err)
	}
	if _, err := co.Abort(ctx); err != nil {
		t.Fatalf("cancel unpublished tree: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new local work" || co.record.Head != nil {
		t.Fatalf("local file or baseline lost: %q %v", data, err)
	}
}

func TestPullResumeAndVerification(t *testing.T) {
	for _, mode := range []string{"interrupt", "restart", "range denied", "corrupt", "lost close"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "clone")
			p := pullFixture(t, mode)
			want := *p.repo.Head
			open := func() *Coordinator {
				c, err := Open(ctx, dir, "https://localhost", p, nil)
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
			result, err := c.Clone(ctx, p.repo.ID)
			switch mode {
			case "interrupt", "corrupt":
				if err == nil {
					t.Fatal("published incomplete or corrupt content")
				}
				if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("premature publication")
				}
				if mode == "corrupt" {
					if !errors.Is(err, state.ErrCorrupt) {
						t.Fatalf("got %v", err)
					}
					if _, err := c.Abort(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := c.Status(ctx); !errors.Is(err, ErrUnbound) {
						t.Fatalf("kept failed binding: %v", err)
					}
					return
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				p.session.State = "EXPIRED"
				p.repo.Head = &objectfmt.ID{42}
				p.mode = ""
				c = open()
				result, err = c.Resume(ctx)
				if !slices.Equal(p.requested, []objectfmt.ID{want, want}) || !slices.Equal(p.offsets, []int64{0, 4, 4}) {
					t.Fatalf("lost pinned target or offsets: %v %v", p.requested, p.offsets)
				}
			case "range denied":
				if !slices.Equal(p.offsets, []int64{0, 4, 0}) {
					t.Fatalf("expected restart after invalid range: %v / %v", p.offsets, err)
				}
			case "restart":
				if !slices.Equal(p.offsets, []int64{0, 4}) {
					t.Fatalf("unexpected offsets %v", p.offsets)
				}
			case "lost close":
				if err != nil || !result.CleanupPending {
					t.Fatalf("lost local success: %+v %v", result, err)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				c = open()
				result, err = c.Resume(ctx)
				if p.closes != 2 || len(p.offsets) != 1 || result.CleanupPending {
					t.Fatal("did not reconcile close independently")
				}
			}
			if err != nil || result.Head == nil || *result.Head != want {
				t.Fatalf("%+v %v", result, err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "data"))
			if err != nil || !bytes.Equal(got, p.data) {
				t.Fatalf("file: %q %v", got, err)
			}
			status, err := c.Status(ctx)
			if err != nil || status.State != "CLEAN" {
				t.Fatalf("not clean: %+v %v", status, err)
			}
			// A newer Commit with the same root can reuse the entire local file.
			original := p.session.Target
			for i, d := range p.descriptors {
				if d.Kind == objectfmt.Commit {
					old, err := objectfmt.DecodeCommit(d.Payload)
					if err != nil {
						t.Fatal(err)
					}
					newCommit, err := snapshot.Commit(old.Root, &original, "alice", "again", 22222222)
					if err != nil {
						t.Fatal(err)
					}
					p.descriptors[i] = newCommit
					p.repo.Head = &newCommit.ID
					break
				}
			}
			slices.SortFunc(p.descriptors, func(a, b protocol.Descriptor) int { return bytes.Compare(a.ID[:], b.ID[:]) })
			calls := len(p.offsets)
			p.mode = ""
			if _, err := c.Pull(ctx); err != nil || len(p.offsets) != calls {
				t.Fatalf("pull reuse: %v, called %d more times", err, len(p.offsets)-calls)
			}
		})
	}
}
