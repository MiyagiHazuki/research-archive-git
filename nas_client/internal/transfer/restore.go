package transfer

import (
	"context"
	"errors"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

var ErrRestorePending = errors.New("restore must be reconciled")

type Restorer interface {
	Restore(context.Context, string, protocol.RestoreRequest) (protocol.Session, error)
}

// Restore appends a remote commit. It never checks out files or changes the
// locally recorded base: that happens only on a subsequent successful pull.
func (c *Coordinator) Restore(ctx context.Context, source objectfmt.ID) (Result, error) {
	if c.record.RepoID == "" {
		return Result{}, ErrUnbound
	}
	if c.record.Pending != nil {
		return Result{}, ErrPending
	}
	repo, err := c.repo(ctx, c.record.RepoID)
	if err != nil {
		return Result{}, err
	}
	if !sameHead(c.record.Head, repo.Head) {
		return Result{}, &HeadConflict{Base: c.record.Head, Head: repo.Head}
	}
	if _, err := c.caps(ctx); err != nil {
		return Result{}, err
	}
	key, err := newKey()
	if err != nil {
		return Result{}, err
	}
	c.record.Pending = &operation{Kind: "restore", Key: key, Target: source}
	if err := c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.replayRestore(ctx, false)
}

func (c *Coordinator) resumeRestore(ctx context.Context) (Result, error) {
	// Revalidate the account, but not HEAD: the lost POST may have moved it.
	if _, err := c.repo(ctx, c.record.RepoID); err != nil {
		return Result{}, err
	}
	if _, err := c.caps(ctx); err != nil {
		return Result{}, err
	}
	return c.replayRestore(ctx, true)
}

func (c *Coordinator) replayRestore(ctx context.Context, uncertain bool) (Result, error) {
	p, ok := c.server.(Restorer)
	if !ok {
		return Result{}, ErrInvalid
	}
	op := c.record.Pending
	req := protocol.RestoreRequest{Commit: op.Target, BaseHead: c.record.Head, IdempotencyKey: op.Key}
	// v1 has no GET or DELETE for a restore. The original POST, including
	// the original base, retrieves its result even when HEAD has moved again.
	s, err := retry(ctx, c.policy, func() (protocol.Session, error) {
		result, err := p.Restore(ctx, c.record.RepoID, req)
		var refusal *protocol.APIError
		if err != nil && (!errors.As(err, &refusal) || refusal.Status >= 500 && refusal.Status != 507) {
			uncertain = true
		}
		return result, err
	})
	if err != nil {
		var api *protocol.APIError
		// A refused credential on replay does not settle the earlier POST.
		if errors.As(err, &api) && !api.Retryable && !(uncertain && (api.Status == 401 || api.Status == 403)) {
			if _, e := c.finish(ctx, "FAILED", false); e != nil {
				return Result{}, e
			}
		}
		return Result{}, err
	}
	if s.Operation != "restore" || s.RepoID != c.record.RepoID || s.State != "COMMITTED" || !sameHead(s.BaseHead, req.BaseHead) || s.Result == nil || *s.Result != s.Target || s.Target == req.Commit {
		return Result{}, ErrInvalid
	}
	result, err := c.finish(ctx, "RESTORED", false)
	result.Head = s.Result
	return result, err
}
