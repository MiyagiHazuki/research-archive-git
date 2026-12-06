//go:build linux

package transfer

import (
	"context"
	"errors"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/storage"
	t "rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

type managedRequest struct {
	owner, repo, sid string
	cancel           context.CancelFunc
	done             chan struct{}
}

func (r *managedRequest) matches(s storage.ScopeIntent) bool {
	return r.owner == s.Owner && (s.RepoID == "" || r.repo == s.RepoID) && (s.SID == "" || r.sid == s.SID)
}

// Register before reading a body or starting a transfer. Authentication ran
// before registration, so recheck the original credential after acquiring the
// gate; a stale request must not be admitted under a recreated account name.
func (c *Coordinator) BeginRequest(ctx context.Context, owner, tokenID, repo, sid string) (context.Context, func(), error) {
	if sid != "" {
		s, err := c.Store.GetSession(ctx, owner, sid)
		if err != nil {
			return nil, nil, err
		}
		repo = s.RepoID
	}
	ctx, cancel := context.WithCancel(ctx)
	op := &managedRequest{owner, repo, sid, cancel, make(chan struct{})}
	c.mu.Lock()
	if c.fenced != nil && op.matches(*c.fenced) {
		c.mu.Unlock()
		cancel()
		return nil, nil, t.ErrBusy
	}
	c.requests[op] = struct{}{}
	c.mu.Unlock()
	exit := func() { c.mu.Lock(); delete(c.requests, op); close(op.done); c.mu.Unlock(); cancel() }
	if err := c.Store.AdmitRequest(ctx, owner, tokenID, repo, sid); err != nil {
		exit()
		return nil, nil, err
	}
	return ctx, exit, nil
}

func (c *Coordinator) Operate(ctx context.Context, action string, in adminapi.OperationRequest) (any, error) {
	switch action {
	case "user.disable", "user.delete", "repo.delete", "tx.abort":
		return c.change(ctx, action, in, "")
	case "user.enable":
		c.lifecycle.Lock()
		defer c.lifecycle.Unlock()
		if err := c.Store.EnableUser(ctx, in.User); err != nil {
			return nil, err
		}
		return map[string]any{"user": in.User, "status": "active"}, nil
	default:
		return c.catalog.AdminQuery(ctx, action, in)
	}
}
func (c *Coordinator) DeleteRepo(ctx context.Context, owner, repoID, tokenID string) (adminapi.Impact, error) {
	// Use the immutable ID the client addressed, even if a concurrent admin
	// removes this repository and a new one is created under its old name.
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	r, err := c.Store.GetRepo(ctx, owner, repoID)
	if errors.Is(err, repository.ErrNotFound) {
		return adminapi.Impact{}, t.ErrNotFound
	}
	if err != nil {
		return adminapi.Impact{}, err
	}
	in := adminapi.OperationRequest{User: owner, Repo: r.Name, Confirm: true}
	return c.changeLocked(ctx, "repo.delete", in, tokenID)
}
func (c *Coordinator) change(ctx context.Context, action string, in adminapi.OperationRequest, tokenID string) (adminapi.Impact, error) {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	return c.changeLocked(ctx, action, in, tokenID)
}
func (c *Coordinator) changeLocked(ctx context.Context, action string, in adminapi.OperationRequest, tokenID string) (adminapi.Impact, error) {
	if in.DryRun == in.Confirm {
		return adminapi.Impact{}, t.ErrInvalid
	}
	scope, impact, err := c.Store.PlanLifecycle(ctx, action, in)
	if err != nil || in.DryRun || scope.Key == "" {
		return impact, err
	}
	c.mu.Lock()
	c.fenced = &scope
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.fenced = nil; c.mu.Unlock() }()
	if err := c.Store.FenceLifecycle(ctx, scope, tokenID); err != nil {
		return impact, err
	}
	// The journal now owns the operation. Dropping a CLI/HTTPS reply cannot
	// cancel cleanup. A crash resumes it under the metadata lock at startup.
	c.mu.Lock()
	var waiting []<-chan struct{}
	for op := range c.requests {
		if op.matches(scope) {
			op.cancel()
			waiting = append(waiting, op.done)
		}
	}
	c.mu.Unlock()
	// Restore gets its SID only after admission. Drain that session gate too.
	if scope.SID != "" {
		c.mu.Lock()
		if g := c.active[sessionKey{scope.Owner, scope.SID}]; g != nil {
			for op := range g.readers {
				op.cancel()
				waiting = append(waiting, op.done)
			}
		}
		c.mu.Unlock()
	}
	for _, done := range waiting {
		<-done
	}
	err = c.Store.FinishLifecycle(context.WithoutCancel(ctx), scope)
	return impact, err
}

func (c *Coordinator) recoverLifecycle(ctx context.Context) error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	scopes, err := c.Store.PendingLifecycle(ctx)
	if err != nil {
		return err
	}
	for _, s := range scopes {
		if err := c.Store.FinishLifecycle(ctx, s); err != nil {
			return err
		}
	}
	return nil
}
