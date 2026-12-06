//go:build linux

// Package transfer coordinates the lifetime of session operations and their
// readers. The SQLite transaction is the durable authority for every transition.
package transfer

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"rag.local/nas/internal/storage"
	t "rag.local/nas/internal/transaction"
)

type Coordinator struct {
	*storage.Store
	catalog             storage.Catalog
	mu                  sync.Mutex
	active              map[sessionKey]*gate
	lifecycle           sync.Mutex
	requests            map[*managedRequest]struct{}
	fenced              *storage.ScopeIntent
	BackgroundAdmission func(context.Context, bool) (context.Context, func(), bool)
}
type sessionKey struct{ owner, id string }
type gate struct {
	exclusive bool
	stopping  bool
	readers   map[*operation]struct{}
}
type operation struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func New(s *storage.Store, v *storage.Volume) *Coordinator {
	return &Coordinator{Store: s, catalog: storage.Catalog{Store: s, Volume: v}, active: make(map[sessionKey]*gate), requests: make(map[*managedRequest]struct{})}
}

func (c *Coordinator) enter(ctx context.Context, k sessionKey, exclusive bool) (context.Context, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.active[k]
	if g == nil {
		g = &gate{readers: map[*operation]struct{}{}}
		c.active[k] = g
	}
	if g.exclusive || g.stopping || exclusive && len(g.readers) > 0 {
		return nil, nil, t.ErrBusy
	}
	ctx, cancel := context.WithCancel(ctx)
	op := &operation{cancel, make(chan struct{})}
	g.readers[op] = struct{}{}
	g.exclusive = exclusive
	return ctx, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(g.readers, op)
		g.exclusive = false
		close(op.done)
		if len(g.readers) == 0 && !g.stopping {
			delete(c.active, k)
		}
		cancel()
	}, nil
}

func (c *Coordinator) Upload(ctx context.Context, owner, sid, id string, body io.ReadCloser) error {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return err
	}
	defer exit()
	// Closing an HTTP/1 request body can otherwise wait behind a stalled read.
	// The transport's closer sets the connection read deadline before closing.
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(closed); body.Close() })
	defer func() {
		if !stop() {
			<-closed
		}
	}()
	return c.catalog.Upload(ctx, owner, sid, id, body)
}
func (c *Coordinator) Reserve(ctx context.Context, owner, sid string, in t.Seal) (t.Session, error) {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return t.Session{}, err
	}
	defer exit()
	if _, err := c.GetSession(ctx, owner, sid); err != nil {
		return t.Session{}, err
	}
	return c.catalog.Reserve(ctx, owner, sid, in)
}

func (c *Coordinator) StagePart(ctx context.Context, owner, sid string, part int, raw []byte) error {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return err
	}
	defer exit()
	return c.Store.StagePart(ctx, owner, sid, part, raw)
}

func (c *Coordinator) RenewSession(ctx context.Context, owner, sid string) (t.Session, error) {
	return c.renew(ctx, owner, sid, "push")
}
func (c *Coordinator) renew(ctx context.Context, owner, sid, op string) (t.Session, error) {
	if _, err := c.sessionOf(ctx, owner, sid, op); err != nil {
		return t.Session{}, err
	}
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, false)
	if err != nil {
		return t.Session{}, err
	}
	defer exit()
	return c.Store.RenewSession(ctx, owner, sid)
}
func (c *Coordinator) Finalize(ctx context.Context, owner, sid, tokenID string) (t.Session, error) {
	ctx, exit, err := c.enter(ctx, sessionKey{owner, sid}, true)
	if err != nil {
		return t.Session{}, err
	}
	defer exit()
	return c.Store.FinalizePush(ctx, c.catalog.Volume, owner, sid, tokenID)
}

// Drain fences new I/O before canceling workers, then waits without holding a
// coordinator or SQLite lock. EndSession is the release point for all leases.
func (c *Coordinator) end(ctx context.Context, owner, sid string, expire bool) (t.Session, error) {
	k := sessionKey{owner, sid}
	c.mu.Lock()
	g := c.active[k]
	if g == nil {
		g = &gate{}
		c.active[k] = g
	}
	if g.stopping {
		c.mu.Unlock()
		return t.Session{}, t.ErrBusy
	}
	g.stopping = true
	var pending []*operation
	for op := range g.readers {
		pending = append(pending, op)
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		g.stopping = false
		if len(g.readers) == 0 {
			delete(c.active, k)
		}
	}()
	if expire {
		// A renewal can finish between the sweep query and this fence.
		p, err := c.Store.GetSession(ctx, owner, sid)
		if err != nil {
			return p, err
		}
		if p.ExpiresNS > time.Now().UnixNano() {
			return p, nil
		}
	}
	for _, op := range pending {
		op.cancel()
	}
	for _, op := range pending {
		select {
		case <-op.done:
		case <-ctx.Done():
			return t.Session{}, ctx.Err()
		}
	}
	return c.Store.EndSession(ctx, owner, sid, expire)
}
func (c *Coordinator) Abort(ctx context.Context, owner, sid string) (t.Session, error) {
	if _, err := c.GetSession(ctx, owner, sid); err != nil {
		return t.Session{}, err
	}
	return c.end(ctx, owner, sid, false)
}
func (c *Coordinator) reap(ctx context.Context) error {
	for {
		expired, err := c.Store.Expiring(ctx, 64)
		if err != nil {
			return err
		}
		if len(expired) == 0 {
			return nil
		}
		for _, s := range expired {
			if _, err := c.end(ctx, s.Owner, s.ID, true); errors.Is(err, t.ErrBusy) {
				return nil
			} else if err != nil {
				return err
			}
		}
		if len(expired) < 64 {
			return nil
		}
	}
}
func (c *Coordinator) Recover(ctx context.Context) error {
	if c.catalog.Volume != nil {
		if err := c.catalog.RecoverIntents(ctx); err != nil {
			return err
		}
	}
	if err := c.recoverLifecycle(ctx); err != nil {
		return err
	}
	if err := c.Store.RecoverVerification(ctx); err != nil {
		return err
	}
	if err := c.reap(ctx); err != nil {
		return err
	}
	return c.Store.ReconcileAccounts(ctx)
}
func (c *Coordinator) Run(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			work := ctx
			var leave func()
			var ok bool
			if c.BackgroundAdmission != nil {
				work, leave, ok = c.BackgroundAdmission(ctx, false)
				if !ok {
					continue
				}
			}
			c.lifecycle.Lock()
			err := c.reap(work)
			c.lifecycle.Unlock()
			interrupted := work.Err() != nil
			if leave != nil {
				leave()
			}
			if interrupted {
				continue
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
		}
	}
}
