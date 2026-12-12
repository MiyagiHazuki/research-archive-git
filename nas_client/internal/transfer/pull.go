package transfer

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

type Pulls interface {
	CreatePull(context.Context, string, *objectfmt.ID) (protocol.Session, error)
	GetPull(context.Context, string) (protocol.Session, error)
	RenewPull(context.Context, string) (protocol.Session, error)
	ClosePull(context.Context, string) (protocol.Session, error)
	PullManifest(context.Context, string, string, int) (protocol.ManifestPage, error)
	Download(context.Context, string, objectfmt.ID, int64, int64) (io.ReadCloser, int64, error)
}

// The journal distinguishes a resumable network read from a local cutover.
// After publication begins, recovery never needs to resolve HEAD again.
type download struct {
	Phase                string
	Cursor               string
	Count, MetadataBytes int64
	Empty                bool
	OldTree              *objectfmt.ID
	Checkout             *worktree.Checkout
}

func (d *download) valid() bool {
	if d.Count < 0 || d.Count > 1<<20 || d.MetadataBytes < 0 || d.MetadataBytes > 256<<20 {
		return false
	}
	if d.Cursor != "" {
		if _, err := objectfmt.ParseID(d.Cursor); err != nil {
			return false
		}
	}
	switch d.Phase {
	case "manifest", "blocks", "ready":
		return d.Checkout == nil
	case "building", "publishing", "cleanup", "closing":
		return d.Checkout != nil
	default:
		return false
	}
}

func (c *Coordinator) Clone(ctx context.Context, repoID string) (Result, error) {
	return c.startPull(ctx, "clone", repoID, nil)
}

// Export materializes a retained snapshot without creating a binding.
func (c *Coordinator) Export(ctx context.Context, repoID string, commit objectfmt.ID) (Result, error) {
	return c.startPull(ctx, "export", repoID, &commit)
}

// Pull replaces only a worktree that still matches its recorded baseline.
func (c *Coordinator) Pull(ctx context.Context) (Result, error) {
	if c.record.RepoID == "" {
		return Result{}, ErrUnbound
	}
	return c.startPull(ctx, "pull", c.record.RepoID, nil)
}

func (c *Coordinator) startPull(ctx context.Context, kind, repoID string, target *objectfmt.ID) (Result, error) {
	if c.record.Pending != nil {
		return Result{}, ErrPending
	}
	if kind != "pull" && c.record.RepoID != "" {
		return Result{}, worktree.ErrDestination
	}
	if err := worktree.Preflight(c.store.Root, kind == "pull"); err != nil {
		return Result{}, err
	}
	if kind == "pull" {
		if err := verifyOriginal(ctx, c.store.Root, c.record.Tree); err != nil {
			return Result{}, err
		}
	}
	repo, err := c.repo(ctx, repoID)
	if err != nil {
		return Result{}, err
	}
	if target == nil {
		target = repo.Head
	}
	if kind == "pull" && sameHead(target, c.record.Head) {
		return c.result("UNCHANGED"), nil
	}
	// Never convert a missing or reset remote HEAD into a local deletion.
	if target == nil && kind != "clone" {
		return Result{}, &HeadConflict{Base: c.record.Head}
	}
	caps, err := c.caps(ctx)
	if err != nil {
		return Result{}, err
	}
	key, err := newKey()
	if err != nil {
		return Result{}, err
	}
	if err := c.store.Reset(ctx); err != nil {
		return Result{}, err
	}
	op := &operation{Kind: kind, Key: key, Pull: &download{Phase: "manifest", OldTree: c.record.Tree}}
	if target == nil {
		op.Pull.Empty = true
		op.Pull.Phase = "ready"
	} else {
		op.Target = *target
	}
	c.record.Origin, c.record.RepoID, c.record.Owner = c.origin, repo.ID, repo.Owner
	c.record.Pending = op
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.receive(ctx, caps)
}

func (c *Coordinator) runPull(ctx context.Context) (Result, error) {
	op := c.record.Pending
	switch op.Pull.Phase {
	case "publishing", "cleanup", "closing":
		return c.recoverCheckout(ctx)
	case "ready", "building":
		return c.materialize(ctx)
	}
	if err := worktree.Preflight(c.store.Root, op.Kind == "pull"); err != nil {
		return Result{}, err
	}
	if op.Kind == "pull" {
		if err := verifyOriginal(ctx, c.store.Root, op.Pull.OldTree); err != nil {
			return Result{}, err
		}
	}
	if _, err := c.repo(ctx, c.record.RepoID); err != nil {
		return Result{}, err
	}
	caps, err := c.caps(ctx)
	if err != nil {
		return Result{}, err
	}
	return c.receive(ctx, caps)
}

func (c *Coordinator) checkPull(s protocol.Session) error {
	op := c.record.Pending
	if s.Operation != "pull" || s.RepoID != c.record.RepoID || s.Target != op.Target || s.ID == "" || (op.SID != "" && s.ID != op.SID) {
		return ErrInvalid
	}
	return nil
}

func (c *Coordinator) pin(ctx context.Context, p Pulls) (protocol.Session, error) {
	op := c.record.Pending
	if op.SID != "" {
		s, err := retry(ctx, c.policy, func() (protocol.Session, error) { return p.GetPull(ctx, op.SID) })
		if err != nil {
			return s, err
		}
		if err = c.checkPull(s); err != nil {
			return s, err
		}
		switch s.State {
		case "RESERVED":
			if s.ExpiresNS > c.policy.now().UnixNano() {
				return s, nil
			}
			// Confirm expiry with the server before replacing a lease: device
			// and server clocks can differ and every new pin consumes a session.
			renewed, err := p.RenewPull(ctx, op.SID)
			if err == nil {
				return renewed, c.checkPull(renewed)
			}
			var refusal *protocol.APIError
			if !errors.As(err, &refusal) || refusal.Code != "conflict" {
				return s, err
			}
		case "EXPIRED":
		default:
			return s, ErrTerminal
		}
		op.SID = ""
	}
	// Pull creation has no idempotency key. A lost reply is left for explicit
	// resume; a replacement lease always pins the original immutable commit.
	s, err := p.CreatePull(ctx, c.record.RepoID, &op.Target)
	if err != nil {
		return s, err
	}
	if err = c.checkPull(s); err != nil || s.State != "RESERVED" {
		return s, ErrInvalid
	}
	op.SID = s.ID
	return s, c.store.Save(ctx, c.record, false)
}

func (c *Coordinator) receive(ctx context.Context, caps protocol.Capabilities) (Result, error) {
	op := c.record.Pending
	if op.Pull.Empty {
		return c.materialize(ctx)
	}
	p, ok := c.server.(Pulls)
	if !ok {
		return Result{}, ErrInvalid
	}
	s, err := c.pin(ctx, p)
	if err != nil {
		var api *protocol.APIError
		if op.SID == "" && errors.As(err, &api) && !api.Retryable && (api.Status == http.StatusNotFound || api.Status == http.StatusConflict) {
			if _, e := c.forgetPull(ctx, "ABORTED"); e != nil {
				return Result{}, e
			}
		}
		return Result{}, err
	}
	err = c.withLease(ctx, s, caps.LeaseSeconds, func(ctx context.Context) (protocol.Session, error) { return p.RenewPull(ctx, s.ID) }, func(ctx context.Context) error {
		if err := c.manifest(ctx, p, caps); err != nil {
			return err
		}
		plan, err := snapshot.Verify(ctx, c.store, op.Target, c.record.Owner, caps)
		if err != nil {
			return err
		}
		op.Tree = plan.Root
		remaining, err := c.remainingBytes(ctx, plan.BlockBytes)
		if err != nil {
			return err
		}
		if err := worktree.CheckSpace(c.store.Root, c.store.Dir, plan.Bytes, remaining, plan.Entries); err != nil {
			return err
		}
		return c.downloadBlocks(ctx, p)
	})
	if err != nil {
		return Result{}, err
	}
	op.Pull.Phase = "ready"
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.materialize(ctx)
}

func (c *Coordinator) manifest(ctx context.Context, p Pulls, caps protocol.Capabilities) error {
	op := c.record.Pending
	d := op.Pull
	for d.Phase == "manifest" {
		page, err := retry(ctx, c.policy, func() (protocol.ManifestPage, error) {
			return p.PullManifest(ctx, op.SID, d.Cursor, min(caps.MaxListLimit, protocol.DefaultListLimit))
		})
		if err != nil {
			return err
		}
		if len(page.Objects) == 0 {
			return ErrInvalid
		}
		cursor := d.Cursor
		err = c.store.Scan(ctx, func(w state.Writer) error {
			for _, obj := range page.Objects {
				id := obj.ID.String()
				if id <= cursor {
					return ErrInvalid
				}
				cursor = id
				d.Count++
				d.MetadataBytes += int64(len(obj.Payload))
				if d.Count > int64(min(caps.MaxSnapshotObjects, 1<<20)) || d.MetadataBytes > int64(min(caps.MaxStagedBytes, 256<<20)) {
					return snapshot.ErrLimit
				}
				if err := w.Put(obj, "", 0); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if page.NextCursor == nil {
			d.Phase = "blocks"
		} else if *page.NextCursor != cursor {
			return ErrInvalid
		}
		d.Cursor = cursor
		if err := c.store.Save(ctx, c.record, false); err != nil {
			return err
		}
	}
	return nil
}

// verifyOriginal is run before download and immediately before replacement.
// In a newly initialized, headless workspace only an empty tree is clean.
func verifyOriginal(ctx context.Context, path string, tree *objectfmt.ID) error {
	if tree == nil {
		return worktree.Walk(ctx, path, func(rel string, _ fs.FileInfo, _ io.Reader) error {
			if rel != "." {
				return ErrDirty
			}
			return nil
		})
	}
	current, err := snapshot.Fingerprint(ctx, path)
	if err != nil {
		return err
	}
	if current != *tree {
		return ErrDirty
	}
	return nil
}
