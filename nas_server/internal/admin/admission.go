package admin

import (
	"context"
	"sync"
)

// Admission covers the entire lifetime of work that can touch the catalog,
// including authentication and the last socket write. Status and job control
// use a separate path so operators can observe a drain and request cancellation.
type Admission struct {
	mu        sync.Mutex
	exclusive string
	active    map[*admitted]struct{}
}

type admitted struct {
	cancel context.CancelFunc
	done   chan struct{}
	remote bool
}

func (a *Admission) Enter(ctx context.Context, remote bool) (context.Context, func(), bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.exclusive != "" {
		return ctx, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	op := &admitted{cancel, make(chan struct{}), remote}
	if a.active == nil {
		a.active = make(map[*admitted]struct{})
	}
	a.active[op] = struct{}{}
	return ctx, func() { a.mu.Lock(); delete(a.active, op); close(op.done); a.mu.Unlock(); cancel() }, true
}

// Exclusive stops admission before canceling readers and writers. Even if the
// job is canceled during drain, keep the fence until every admitted caller has
// left: an interrupted repair must never start alongside an old writer.
func (a *Admission) Exclusive(ctx context.Context, action string, run func(context.Context) error) error {
	a.mu.Lock()
	if a.exclusive != "" || action == "" {
		a.mu.Unlock()
		return &Error{Code: CodeBusy, Key: "exclusive_active"}
	}
	a.exclusive = action
	ops := make([]*admitted, 0, len(a.active))
	for op := range a.active {
		ops = append(ops, op)
	}
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.exclusive = ""; a.mu.Unlock() }()
	for _, op := range ops {
		op.cancel()
	}
	for _, op := range ops {
		<-op.done
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return run(ctx)
}

func (a *Admission) Snapshot() (action string, remote, local int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for op := range a.active {
		if op.remote {
			remote++
		} else {
			local++
		}
	}
	return a.exclusive, remote, local
}
