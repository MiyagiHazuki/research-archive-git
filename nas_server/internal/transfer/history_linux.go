//go:build linux

package transfer

import (
	"context"
	"io"

	t "rag.local/nas/internal/transaction"
)

// Operation is immutable. Check it before any action shared by multiple
// endpoints: a read grant on /pulls must never renew or cancel a push.
func (c *Coordinator) sessionOf(ctx context.Context, owner, sid, op string) (t.Session, error) {
	s, err := c.Store.GetSession(ctx, owner, sid)
	if err != nil {
		return t.Session{}, err
	}
	if s.Operation != op {
		return t.Session{}, t.ErrNotFound
	}
	return s, nil
}
func (c *Coordinator) GetSession(ctx context.Context, owner, sid string) (t.Session, error) {
	return c.sessionOf(ctx, owner, sid, "push")
}
func (c *Coordinator) CreatePull(ctx context.Context, owner, repo string, commit *string) (t.Session, error) {
	return c.catalog.CreatePull(ctx, owner, repo, commit)
}
func (c *Coordinator) GetPull(ctx context.Context, owner, sid string) (t.Session, error) {
	return c.sessionOf(ctx, owner, sid, "pull")
}
func (c *Coordinator) RenewPull(ctx context.Context, owner, sid string) (t.Session, error) {
	return c.renew(ctx, owner, sid, "pull")
}
func (c *Coordinator) ClosePull(ctx context.Context, owner, sid string) (t.Session, error) {
	if _, err := c.GetPull(ctx, owner, sid); err != nil {
		return t.Session{}, err
	}
	p, err := c.end(ctx, owner, sid, false)
	if err == nil && p.State != "ABORTED" {
		return p, t.ErrConflict
	}
	return p, err
}
func (c *Coordinator) Restore(ctx context.Context, owner, repo, tokenID string, in t.RestoreRequest) (t.Session, error) {
	return c.catalog.RestoreWithPin(ctx, owner, repo, tokenID, in, func(ctx context.Context, sid string) (context.Context, func(), error) {
		return c.enter(ctx, sessionKey{owner, sid}, false)
	})
}

// Keep the pin while constructing the page: closing a Pull between its
// state check and its lease query must not produce an empty successful page.
func (c *Coordinator) PullManifest(ctx context.Context, owner, sid, after string, limit int) (t.ManifestPage, error) {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return t.ManifestPage{}, err
	}
	defer exit()
	return c.Store.PullManifest(ctx, owner, sid, after, limit)
}

// The callback owns the read pin through the final network write. Draining
// cancels its context before waiting, allowing it to interrupt a stalled peer.
func (c *Coordinator) StreamPull(ctx context.Context, owner, sid, id string, send func(context.Context, io.ReadSeeker, int64) error) error {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return err
	}
	defer exit()
	f, n, err := c.catalog.OpenPullObject(ctx, owner, sid, id)
	if err != nil {
		return err
	}
	defer f.Close()
	return send(ctx, f, n)
}
