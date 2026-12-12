package transfer

import (
	"context"
	"errors"
	"net/http"
	"os"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

// A partial build can always be regenerated from verified, privately held
// blocks. Only a complete, locally rescanned tree can reach publication.
func (c *Coordinator) materialize(ctx context.Context) (Result, error) {
	op := c.record.Pending
	d := op.Pull
	root := c.store.Root
	if err := worktree.Preflight(root, op.Kind == "pull"); err != nil {
		return Result{}, err
	}
	if d.Phase == "building" {
		if err := d.Checkout.Discard(root, op.Key); err != nil {
			return Result{}, err
		}
		d.Checkout = nil
		d.Phase = "ready"
		if err := c.store.Save(ctx, c.record, false); err != nil {
			return Result{}, err
		}
	}
	swap, err := worktree.NewCheckout(root, op.Key, op.Kind == "pull")
	if err != nil {
		return Result{}, err
	}
	d.Phase, d.Checkout = "building", swap
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, errors.Join(err, swap.Discard(root, op.Key))
	}
	if d.Empty {
		err = swap.Put(ctx, ".", objectfmt.TreeData{Mode: 0700, Mtime: c.policy.now().UnixNano()}, nil)
	} else {
		err = c.buildTree(ctx, op)
	}
	if err != nil {
		if errors.Is(err, state.ErrNotFound) || errors.Is(err, state.ErrCorrupt) {
			// A previously verified cache entry disappeared before assembly.
			// Re-acquire only the missing blocks on the next explicit resume.
			if e := swap.Discard(root, op.Key); e != nil {
				return Result{}, errors.Join(err, e)
			}
			d.Checkout = nil
			d.Phase = "blocks"
			err = errors.Join(err, c.store.Save(ctx, c.record, false))
		}
		return Result{}, err
	}
	d.Phase = "publishing"
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.publish(ctx)
}

func (c *Coordinator) buildTree(ctx context.Context, op *operation) error {
	tree := op.Pull.Checkout
	read := func(ref objectfmt.BlockRef) ([]byte, error) { return c.store.Block(ctx, op.Key, ref) }
	err := snapshot.Walk(ctx, c.store, op.Tree, func(path string, _ objectfmt.ID, obj objectfmt.Object) error {
		return tree.Put(ctx, path, obj, read)
	})
	if err != nil {
		return err
	}
	// Index actual checkout paths for the next status and incremental pull.
	// Recomputing the root covers permissions, ordering, dates and file bytes.
	return c.store.Scan(ctx, func(w state.Writer) error {
		id, err := snapshot.Scan(ctx, tree.Stage, w)
		if err != nil {
			return err
		}
		if id != op.Tree {
			return ErrInvalid
		}
		return nil
	})
}

func (c *Coordinator) publish(ctx context.Context) (Result, error) {
	op := c.record.Pending
	d := op.Pull
	verifyOld := func(path string) error { return verifyOriginal(ctx, path, d.OldTree) }
	if d.Phase == "publishing" {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if err := d.Checkout.Publish(c.store.Root, op.Key, verifyOld); err != nil {
			return Result{}, err
		}
		// A crash between renaming and this transaction replays Publish by inode,
		// not by recreating the destination or trusting a path alone.
		if !d.Empty {
			c.record.Head = &op.Target
			c.record.Tree = &op.Tree
		}
		d.Phase = "cleanup"
		if err := c.store.Save(ctx, c.record, !d.Empty && op.Kind != "export"); err != nil {
			return Result{}, err
		}
	}
	status := map[string]string{"clone": "CLONED", "pull": "PULLED", "export": "EXPORTED"}[op.Kind]
	if d.Phase == "cleanup" {
		if err := d.Checkout.Cleanup(c.store.Root, op.Key, verifyOld); err != nil {
			return Result{}, err
		}
		if err := c.store.DropCache(op.Key); err != nil {
			return Result{}, err
		}
		// Cleanup retries must not inspect or replace the published directory.
		// The user can start editing it as soon as the local switch completes.
		d.Phase = "closing"
		if err := c.store.Save(ctx, c.record, false); err != nil {
			return Result{}, err
		}
	}
	if err := c.releasePull(ctx); err != nil {
		// Local publication succeeded. The lease is the sole outstanding work.
		result := c.result(status)
		result.CleanupPending = true
		return result, nil
	}
	return c.forgetPull(ctx, status)
}

func (c *Coordinator) releasePull(ctx context.Context) error {
	op := c.record.Pending
	if op.SID == "" {
		return nil
	}
	p, ok := c.server.(Pulls)
	if !ok {
		return ErrInvalid
	}
	s, err := p.ClosePull(ctx, op.SID)
	if err != nil {
		var api *protocol.APIError
		if errors.As(err, &api) {
			if api.Status == http.StatusNotFound {
				return nil
			}
			if api.Status == http.StatusConflict && api.Code == "conflict" {
				current, e := p.GetPull(ctx, op.SID)
				if e == nil && c.checkPull(current) == nil && (current.State == "ABORTED" || current.State == "EXPIRED") {
					return nil
				}
			}
		}
		return err
	}
	if c.checkPull(s) != nil || s.State != "ABORTED" {
		return ErrInvalid
	}
	return nil
}

func (c *Coordinator) forgetPull(ctx context.Context, status string) (Result, error) {
	op := c.record.Pending
	if op.Pull.Phase != "closing" {
		if err := c.store.DropCache(op.Key); err != nil {
			return Result{}, err
		}
	}
	if op.Kind == "export" || (op.Kind == "clone" && status == "ABORTED") {
		result := c.result(status)
		if err := c.store.Clear(ctx); err != nil {
			return Result{}, err
		}
		c.record = record{}
		result.Operation = ""
		return result, nil
	}
	return c.finish(ctx, status, false)
}

func (c *Coordinator) abortPull(ctx context.Context) (Result, error) {
	op := c.record.Pending
	switch op.Pull.Phase {
	case "cleanup", "closing":
		return c.publish(ctx)
	case "publishing", "building":
		if err := op.Pull.Checkout.Discard(c.store.Root, op.Key); err != nil {
			return Result{}, err
		}
	}
	if err := c.releasePull(ctx); err != nil {
		return Result{}, err
	}
	return c.forgetPull(ctx, "ABORTED")
}

// A pending publish may have been interrupted with the old tree already in
// its backup slot. Check the staged bytes before proceeding after a restart.
func (c *Coordinator) recoverCheckout(ctx context.Context) (Result, error) {
	op := c.record.Pending
	if op.Pull.Phase == "publishing" {
		if err := op.Pull.Checkout.Validate(c.store.Root, op.Key); err != nil {
			return Result{}, err
		}
		stage := op.Pull.Checkout.Stage
		if _, err := os.Lstat(stage); err == nil {
			var want *objectfmt.ID
			if !op.Pull.Empty {
				want = &op.Tree
			}
			if err := verifyOriginal(ctx, stage, want); err != nil {
				return Result{}, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, err
		}
	}
	return c.publish(ctx)
}
