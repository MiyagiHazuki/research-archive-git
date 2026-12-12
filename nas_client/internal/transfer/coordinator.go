// Package transfer coordinates one locked workspace. A pending operation and
// its immutable inputs outlive the CLI invocation that started it.
package transfer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

var (
	ErrUnbound  = errors.New("workspace not initialized")
	ErrBound    = errors.New("workspace already bound")
	ErrOrigin   = errors.New("workspace source changed")
	ErrPending  = errors.New("unfinished operation")
	ErrIdle     = errors.New("no pending operation")
	ErrTerminal = errors.New("session has ended")
	ErrDisabled = errors.New("transfers disabled")
	ErrLocal    = errors.New("local operation failed")
	ErrInvalid  = errors.New("invalid transfer state or data")
	ErrDirty    = errors.New("local changes")
)

type HeadConflict struct{ Base, Head *objectfmt.ID }

func (*HeadConflict) Error() string { return "head conflict" }

type Metadata interface {
	GetRepo(context.Context, string) (protocol.Repo, error)
	Capabilities(context.Context) (protocol.Capabilities, error)
}

type Coordinator struct {
	store  *state.Store
	server Metadata
	origin string
	record record
	policy policy
}

type record struct {
	Origin, Owner, RepoID string
	Head, Tree            *objectfmt.ID
	Pending               *operation
}

type operation struct {
	Kind, Key, SID string
	Target, Tree   objectfmt.ID
	Seal           protocol.Seal
	NextPart       int
	Pull           *download `json:",omitempty"`
}

type Result struct {
	RepoID         string         `json:"repo_id"`
	Head           *objectfmt.ID  `json:"head"`
	State          string         `json:"state"`
	Operation      string         `json:"operation,omitempty"`
	Changes        *state.Changes `json:"changes,omitempty"`
	CleanupPending bool           `json:"cleanup_pending,omitempty"`
}

// Open acquires the lock before reading any binding or operation. Supplying
// no server is valid for a purely local status query.
func Open(ctx context.Context, dir, origin string, server Metadata, protected []string) (*Coordinator, error) {
	s, err := state.OpenChecked(ctx, dir, func(root string) error {
		return checkProtected(root, protected)
	})
	if err != nil {
		return nil, err
	}
	c := &Coordinator{store: s, server: server, origin: origin, policy: policy{time.Now, pause}}
	if err := c.load(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return c, nil
}

// Protect both the configured name and its target, including paths for
// currently inactive remotes. Neither may be part of a workspace.
func checkProtected(root string, paths []string) error {
	overlaps := func(name string) bool {
		sep := string(filepath.Separator)
		return name == root || strings.HasPrefix(name, root+sep) || strings.HasPrefix(root, name+sep)
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		name, err := filepath.Abs(path)
		if err != nil || overlaps(name) {
			return worktree.ErrUnsafe
		}
		if !filepath.IsAbs(path) {
			path = name
		}
		resolved, err := resolveProtected(path)
		if err != nil || overlaps(resolved) {
			return worktree.ErrUnsafe
		}
	}
	return nil
}

// A missing token (or a future clone directory) can still have a symlinked
// parent. Resolve the longest existing prefix and retain the missing suffix.
func resolveProtected(path string) (string, error) {
	var suffix string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, os.ErrNotExist) || parent == path {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(path), suffix)
		path = parent
	}
}

func (c *Coordinator) load(ctx context.Context) error {
	err := c.store.Load(ctx, &c.record)
	if errors.Is(err, state.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	r := c.record
	if !protocol.ValidRepoID(r.RepoID) || !protocol.ValidName(r.Owner) || !protocol.ValidOrigin(r.Origin) {
		return ErrInvalid
	}
	if (r.Head == nil) != (r.Tree == nil) {
		return ErrInvalid
	}
	if op := r.Pending; op != nil && !op.valid() {
		return ErrInvalid
	}
	if c.server != nil && c.origin != r.Origin {
		return ErrOrigin
	}
	return nil
}

// Verify the journal before using persisted values in paths or requests.
func (op *operation) valid() bool {
	if op.SID != "" && !protocol.ValidRepoID(op.SID) {
		return false
	}
	key, err := hex.DecodeString(op.Key)
	if err != nil || len(key) != 16 {
		return false
	}
	switch op.Kind {
	case "clone", "pull", "export":
		return op.Pull != nil && op.Pull.valid()
	case "restore":
		return op.SID == "" && op.Pull == nil
	case "push":
		_, err := objectfmt.ParseID(op.Seal.ManifestHash)
		return err == nil && op.Seal.Parts >= 1 && op.Seal.Parts <= 4096 && op.NextPart >= 0 && op.NextPart <= op.Seal.Parts
	default:
		return false
	}
}

func (c *Coordinator) Close() error { return c.store.Close() }

func newKey() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

func (c *Coordinator) result(status string) Result {
	r := Result{RepoID: c.record.RepoID, Head: c.record.Head, State: status}
	if op := c.record.Pending; op != nil {
		r.Operation = op.Kind
	}
	return r
}

func (c *Coordinator) repo(ctx context.Context, id string) (protocol.Repo, error) {
	r, err := retry(ctx, c.policy, func() (protocol.Repo, error) { return c.server.GetRepo(ctx, id) })
	if err != nil {
		return r, err
	}
	if r.ID != id || (c.record.Owner != "" && r.Owner != c.record.Owner) {
		return r, ErrOrigin
	}
	return r, nil
}

func (c *Coordinator) caps(ctx context.Context) (protocol.Capabilities, error) {
	caps, err := retry(ctx, c.policy, func() (protocol.Capabilities, error) { return c.server.Capabilities(ctx) })
	if err == nil && !caps.TransfersEnabled {
		err = ErrDisabled
	}
	return caps, err
}

func (c *Coordinator) Init(ctx context.Context, repoID string) (Result, error) {
	if c.record.RepoID != "" {
		return Result{}, ErrBound
	}
	if info, err := os.Lstat(c.store.Root); err != nil || !info.IsDir() {
		return Result{}, worktree.ErrUnsafe
	}
	r, err := c.repo(ctx, repoID)
	if err != nil {
		return Result{}, err
	}
	if r.Head != nil {
		return Result{}, &HeadConflict{Head: r.Head}
	}
	c.record = record{Origin: c.origin, RepoID: r.ID, Owner: r.Owner}
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.result("INITIALIZED"), nil
}

func (c *Coordinator) scan(ctx context.Context) (objectfmt.ID, error) {
	if err := c.store.Reset(ctx); err != nil {
		return objectfmt.ID{}, err
	}
	var root objectfmt.ID
	err := c.store.Scan(ctx, func(w state.Writer) error {
		var err error
		root, err = snapshot.Scan(ctx, c.store.Root, w)
		return err
	})
	return root, err
}

func (c *Coordinator) Status(ctx context.Context) (Result, error) {
	if c.record.RepoID == "" {
		return Result{}, ErrUnbound
	}
	// Never replace an interrupted transfer's index with a fresh scan.
	if c.record.Pending != nil {
		return c.result("PENDING"), nil
	}
	root, err := c.scan(ctx)
	if err != nil {
		return Result{}, err
	}
	diff, err := c.store.Changes(ctx)
	if err != nil {
		return Result{}, err
	}
	r := c.result("CLEAN")
	if c.record.Tree == nil && len(diff.Added) > 0 || c.record.Tree != nil && *c.record.Tree != root {
		r.State = "MODIFIED"
	}
	r.Changes = &diff
	return r, c.store.Reset(ctx)
}

func sameHead(a, b *objectfmt.ID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// finish persists the known outcome and the matching index in one transaction.
// A crash before this boundary leaves the old journal available for replay.
func (c *Coordinator) finish(ctx context.Context, status string, promote bool) (Result, error) {
	next := c.record
	if promote {
		next.Head = &next.Pending.Target
		next.Tree = &next.Pending.Tree
	}
	next.Pending = nil
	if err := c.store.Save(ctx, next, promote); err != nil {
		return Result{}, err
	}
	c.record = next
	return c.result(status), c.store.Reset(ctx)
}
