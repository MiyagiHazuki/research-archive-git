package transfer

import (
	"context"
	"errors"
	"sync"
	"time"
	"unicode/utf8"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

type Pushes interface {
	CreatePush(context.Context, string, protocol.CreatePush) (protocol.Session, error)
	GetPush(context.Context, string) (protocol.Session, error)
	AbortPush(context.Context, string) (protocol.Session, error)
	RenewPush(context.Context, string) (protocol.Session, error)
	StagePart(context.Context, string, int, []byte) error
	Reserve(context.Context, string, protocol.Seal) (protocol.Session, error)
	Missing(context.Context, string, string, int) (protocol.MissingPage, error)
	Upload(context.Context, string, objectfmt.ID, []byte) error
	Finalize(context.Context, string) (protocol.Session, error)
}

func (c *Coordinator) Push(ctx context.Context, message string) (Result, error) {
	if c.record.RepoID == "" {
		return Result{}, ErrUnbound
	}
	if c.record.Pending != nil {
		return Result{}, ErrPending
	}
	if !utf8.ValidString(message) || len(message) > objectfmt.MaxMessageBytes {
		return Result{}, remote.ErrArgument
	}
	repo, err := c.repo(ctx, c.record.RepoID)
	if err != nil {
		return Result{}, err
	}
	if !sameHead(repo.Head, c.record.Head) {
		return Result{}, &HeadConflict{c.record.Head, repo.Head}
	}
	caps, err := c.caps(ctx)
	if err != nil {
		return Result{}, err
	}
	root, err := c.scan(ctx)
	if err != nil {
		return Result{}, err
	}
	if c.record.Tree != nil && root == *c.record.Tree {
		return c.result("UNCHANGED"), c.store.Reset(ctx)
	}
	commit, err := snapshot.Commit(root, c.record.Head, c.record.Owner, message, c.policy.now().UnixNano())
	if err != nil {
		return Result{}, err
	}
	if err := c.store.Scan(ctx, func(w state.Writer) error { return w.Put(commit, "", 0) }); err != nil {
		return Result{}, err
	}
	seal, err := snapshot.Manifest(ctx, c.store, caps)
	if err != nil {
		return Result{}, err
	}
	key, err := newKey()
	if err != nil {
		return Result{}, err
	}
	c.record.Pending = &operation{Kind: "push", Target: commit.ID, Tree: root, Seal: seal, Key: key}
	// The exact parts, commit and key are now durable, even if CreatePush
	// succeeds and its response never makes it back to this process.
	if err = c.store.Save(ctx, c.record, false); err != nil {
		return Result{}, err
	}
	return c.sendPush(ctx, caps, false)
}

func (c *Coordinator) runPush(ctx context.Context, abort bool) (Result, error) {
	if _, err := c.repo(ctx, c.record.RepoID); err != nil {
		return Result{}, err
	}
	caps, err := c.caps(ctx)
	if err != nil {
		return Result{}, err
	}
	return c.sendPush(ctx, caps, abort)
}

func (c *Coordinator) checkPush(s protocol.Session) error {
	op := c.record.Pending
	if s.ID == "" || op.SID != "" && s.ID != op.SID || s.Operation != "push" || s.RepoID != c.record.RepoID || s.Target != op.Target || !sameHead(s.BaseHead, c.record.Head) {
		return ErrInvalid
	}
	if s.State == "COMMITTED" && (s.Result == nil || *s.Result != s.Target) {
		return ErrInvalid
	}
	return nil
}

func (c *Coordinator) openPush(ctx context.Context, client Pushes) (protocol.Session, error) {
	op := c.record.Pending
	open := func() (protocol.Session, error) { return client.GetPush(ctx, op.SID) }
	if op.SID == "" {
		req := protocol.CreatePush{BaseHead: c.record.Head, Target: op.Target, IdempotencyKey: op.Key}
		open = func() (protocol.Session, error) { return client.CreatePush(ctx, c.record.RepoID, req) }
	}
	s, err := retry(ctx, c.policy, open)
	if err != nil {
		// An explicit rejection before staging cannot have published anything.
		// Keep the key on an ambiguous transport failure so resume can replay it.
		var refusal *protocol.APIError
		if op.SID == "" && errors.As(err, &refusal) && refusal.Status >= 400 && refusal.Status < 500 && !refusal.Retryable {
			if _, e := c.finish(ctx, "FAILED", false); e != nil {
				return protocol.Session{}, e
			}
		}
		return protocol.Session{}, err
	}
	if err = c.checkPush(s); err != nil {
		return protocol.Session{}, err
	}
	if op.SID == "" {
		op.SID = s.ID
		if err := c.store.Save(ctx, c.record, false); err != nil {
			return protocol.Session{}, err
		}
	}

	return s, nil
}

func (c *Coordinator) sendPush(ctx context.Context, caps protocol.Capabilities, abort bool) (Result, error) {
	client, ok := c.server.(Pushes)
	if !ok {
		return Result{}, ErrInvalid
	}
	s, err := c.openPush(ctx, client)
	if err != nil {
		return Result{}, err
	}
	if abort && (s.State == "CREATED" || s.State == "RESERVED" || s.State == "UPLOADING" || s.State == "VERIFYING") {
		s, err = client.AbortPush(ctx, s.ID)
	}
	sid := c.record.Pending.SID
	for attempts := 0; err == nil; {
		if err = c.checkPush(s); err != nil {
			return Result{}, err
		}
		switch s.State {
		case "COMMITTED":
			return c.finish(ctx, "COMMITTED", true)
		case "ABORTED", "FAILED", "EXPIRED":
			result, err := c.finish(ctx, s.State, false)
			if err == nil && !abort {
				err = ErrTerminal
			}
			return result, err
		case "VERIFYING":
			if abort {
				return Result{}, ErrPending
			}
			s, err = c.pollPush(ctx, client, sid)
		case "CREATED", "RESERVED", "UPLOADING":
			if abort || attempts >= 4 {
				return Result{}, ErrPending
			}
			s, err = c.pushAttempt(ctx, client, caps, s, attempts)
			attempts++
		default:
			return Result{}, ErrInvalid
		}
	}
	return Result{}, err
}

func (c *Coordinator) pushAttempt(ctx context.Context, client Pushes, caps protocol.Capabilities, s protocol.Session, attempt int) (protocol.Session, error) {
	sid := s.ID
	renew := func(ctx context.Context) (protocol.Session, error) { return client.RenewPush(ctx, sid) }
	err := c.withLease(ctx, s, caps.LeaseSeconds, renew, func(ctx context.Context) error {
		if s.State == "CREATED" {
			reserved, e := c.stage(ctx, client)
			if e != nil {
				return e
			}
			s = reserved
			if s.State != "RESERVED" && s.State != "UPLOADING" {
				return nil
			}
		}
		return c.uploadMissing(ctx, client, min(caps.MaxListLimit, protocol.DefaultListLimit))
	})
	if err != nil || (s.State != "RESERVED" && s.State != "UPLOADING") {
		return s, err
	}
	// Finalize takes an exclusive session gate. Once the background renewer
	// has stopped, give verification a full lease, independent of clock skew.
	s, err = retry(ctx, c.policy, func() (protocol.Session, error) { return renew(ctx) })
	if err != nil {
		return s, err
	}
	if err = c.checkPush(s); err != nil || s.State != "RESERVED" && s.State != "UPLOADING" {
		return s, err
	}
	s, err = client.Finalize(ctx, sid)
	if err == nil {
		return s, nil
	}
	var api *protocol.APIError
	if errors.As(err, &api) && api.Code == "head_conflict" {
		if _, e := c.finish(ctx, "FAILED", false); e != nil {
			return s, e
		}
		return s, err
	}
	// HEAD may have advanced again after a lost reply. Reconcile by session,
	// never by a fresh repository HEAD or a second idempotency key.
	if e := c.policy.backoff(ctx, err, attempt); e != nil {
		return s, e
	}
	return retry(ctx, c.policy, func() (protocol.Session, error) { return client.GetPush(ctx, sid) })
}

func (c *Coordinator) pollPush(ctx context.Context, p Pushes, sid string) (protocol.Session, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remote.DefaultTimeout)
		defer cancel()
	}
	lookup := func() (protocol.Session, error) { return p.GetPush(ctx, sid) }
	// VERIFYING is progress, not a failed request. Back off to one poll
	// every five seconds and keep the original command deadline.
	for delay := time.Second; ; delay = min(2*delay, 5*time.Second) {
		if err := c.policy.wait(ctx, delay); err != nil {
			return protocol.Session{}, err
		}
		s, err := retry(ctx, c.policy, lookup)
		if err != nil {
			return s, err
		}
		if err = c.checkPush(s); err != nil || s.State != "VERIFYING" {
			return s, err
		}
	}
}

func (c *Coordinator) stage(ctx context.Context, p Pushes) (protocol.Session, error) {
	op := c.record.Pending
	for op.NextPart < op.Seal.Parts {
		body, err := c.store.Part(ctx, op.NextPart)
		if err != nil {
			return protocol.Session{}, err
		}
		err = repeat(ctx, c.policy, func() error { return p.StagePart(ctx, op.SID, op.NextPart, body) })
		if err != nil {
			return protocol.Session{}, err
		}
		op.NextPart++
		if err = c.store.Save(ctx, c.record, false); err != nil {
			return protocol.Session{}, err
		}
	}
	s, err := retry(ctx, c.policy, func() (protocol.Session, error) { return p.Reserve(ctx, op.SID, op.Seal) })
	if err == nil {
		err = c.checkPush(s)
	}
	return s, err
}

func (c *Coordinator) uploadMissing(ctx context.Context, p Pushes, limit int) error {
	// Overlap hashing and network I/O with durable publication on the NAS,
	// while leaving most of its 16 request slots for renewals and other users.
	const uploadWorkers = 4
	sid := c.record.Pending.SID
	cursor := ""
	for {
		page, err := retry(ctx, c.policy, func() (protocol.MissingPage, error) { return p.Missing(ctx, sid, cursor, limit) })
		if err != nil {
			return err
		}
		err = blocks(ctx, page.Missing, uploadWorkers, func(ctx context.Context, id objectfmt.ID) error {
			d, path, offset, err := c.store.Object(ctx, id)
			if err != nil && !errors.Is(err, state.ErrNotFound) {
				return err
			}
			if err != nil || d.Kind != objectfmt.Block || d.ID != id {
				return ErrInvalid
			}
			raw, err := worktree.ReadBlock(ctx, c.store.Root, path, offset, d)
			if err != nil {
				return err
			}
			return repeat(ctx, c.policy, func() error { return p.Upload(ctx, sid, id, raw) })
		})
		if err != nil {
			return err
		}
		if page.NextCursor == nil {
			return nil
		}
		if *page.NextCursor <= cursor {
			return ErrInvalid
		}
		cursor = *page.NextCursor
	}
}

// A fixed worker count bounds live block buffers and cancels peers on error.
func blocks(ctx context.Context, ids []objectfmt.ID, workers int, fn func(context.Context, objectfmt.ID) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	jobs := make(chan objectfmt.ID)
	for range min(workers, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if err := fn(ctx, id); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
send:
	for _, id := range ids {
		select {
		case jobs <- id:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	return context.Cause(ctx)
}
