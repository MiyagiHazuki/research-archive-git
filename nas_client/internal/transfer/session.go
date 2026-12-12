package transfer

import (
	"context"
	"time"

	"rag.local/client/internal/protocol"
)

// The renewer shares cancellation with its workers and always exits before
// finalize or close. These operations need an exclusive server-side gate.
func (c *Coordinator) withLease(ctx context.Context, s protocol.Session, seconds int, renew func(context.Context) (protocol.Session, error), work func(context.Context) error) error {
	if seconds <= 0 || seconds > 86400 {
		return ErrInvalid
	}
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lease := time.Duration(seconds) * time.Second
		remaining := min(lease, time.Unix(0, s.ExpiresNS).Sub(c.policy.now()))
		for {
			if remaining <= 0 {
				remaining = time.Second
			}
			if err := c.policy.wait(ctx, remaining/2); err != nil {
				return
			}
			next, err := retry(ctx, c.policy, func() (protocol.Session, error) { return renew(ctx) })
			if err != nil {
				cancel(err)
				return
			}
			if next.ID != s.ID || next.RepoID != s.RepoID || next.Operation != s.Operation || next.Target != s.Target || !sameHead(next.BaseHead, s.BaseHead) {
				cancel(ErrInvalid)
				return
			}
			// The renewal starts a full lease on the server. Avoid a busy loop if
			// the local and server wall clocks disagree.
			remaining = lease
		}
	}()
	err := work(ctx)
	cancel(err)
	<-done
	if cause := context.Cause(ctx); cause != context.Canceled || err != nil {
		return cause
	}
	return parent.Err()
}

func (c *Coordinator) Resume(ctx context.Context) (Result, error) {
	op := c.record.Pending
	if op == nil {
		return Result{}, ErrIdle
	}
	switch op.Kind {
	case "clone", "pull", "export":
		return c.runPull(ctx)
	case "restore":
		return c.resumeRestore(ctx)
	case "push":
		return c.runPush(ctx, false)
	default:
		return Result{}, ErrInvalid
	}
}

func (c *Coordinator) Abort(ctx context.Context) (Result, error) {
	op := c.record.Pending
	if op == nil {
		return Result{}, ErrIdle
	}
	switch op.Kind {
	case "clone", "pull", "export":
		return c.abortPull(ctx)
	case "restore":
		return Result{}, ErrRestorePending
	case "push":
		return c.runPush(ctx, true)
	default:
		return Result{}, ErrInvalid
	}
}
