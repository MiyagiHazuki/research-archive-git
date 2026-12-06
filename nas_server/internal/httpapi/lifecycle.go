package httpapi

import (
	"context"
	"errors"
	"net/http"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/repository"
	"rag.local/nas/pkg/adminapi"
)

// Lifecycle is wired even for a metadata-only daemon. A registered request
// stays accounted for until its handler returns, including network I/O.
type Lifecycle interface {
	BeginRequest(context.Context, string, string, string, string) (context.Context, func(), error)
	DeleteRepo(context.Context, string, string, string) (adminapi.Impact, error)
}

func NewManaged(tokens *auth.Tokens, store RepoStore, lifecycle Lifecycle, pushes ...Pushes) http.Handler {
	h := newHandler(tokens, store, pushes...)
	h.lifecycle = lifecycle
	return h
}

var repoLifecycleRoute = endpoint{name: "repos.resource", methods: []string{http.MethodGet, http.MethodDelete}, handle: (*handler).repoResource}

func (h *handler) repoResource(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if r.Method == http.MethodGet {
		h.repoDetail(w, r, g, p)
		return
	}
	if !h.requireScope(w, r, g, auth.WriteScope) {
		return
	}
	if !repository.ValidID(p[1]) {
		h.fail(w, r, notFound("remote.error.repository_not_found"))
		return
	}
	impact, err := h.lifecycle.DeleteRepo(r.Context(), g.Username, p[1], g.ID)
	if err != nil {
		h.failPush(w, r, err, "remote.error.repository_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, impact)
}

func (h *handler) managed(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string, e *endpoint) {
	// A delete performs its own authenticated fence; it must not register as
	// one of the readers that its own removal waits to drain.
	if h.lifecycle == nil || e == &repoLifecycleRoute && r.Method == http.MethodDelete {
		e.handle(h, w, r, g, p)
		return
	}
	var repo, sid string
	if len(p) > 1 {
		switch p[0] {
		case "repos":
			repo = p[1]
		case "pushes", "pulls":
			sid = p[1]
		}
	}
	// Require scope before session lookup: wrong scopes receive the same
	// response regardless of whether an opaque session ID exists.
	if sid != "" {
		scope := auth.ReadScope
		if p[0] == "pushes" {
			scope = auth.WriteScope
		}
		if !h.requireScope(w, r, g, scope) {
			return
		}
		if !repository.ValidID(sid) {
			h.fail(w, r, notFound("remote.error.session_not_found"))
			return
		}
	}
	ctx, exit, err := h.lifecycle.BeginRequest(r.Context(), g.Username, g.ID, repo, sid)
	if err != nil {
		if errors.Is(err, auth.ErrCredential) {
			h.unauthorized(w, r)
		} else {
			h.failPush(w, r, err, "remote.error.resource_not_found")
		}
		return
	}
	defer exit()
	// A canceled context alone doesn't interrupt a stalled HTTP/1 body read or
	// a blocked socket write. Force both to wake before fencing releases leases.
	rc := http.NewResponseController(w)
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(done); interruptIO(r, rc, true, true) })
	defer func() {
		if !stop() {
			<-done
		}
	}()
	e.handle(h, w, r.WithContext(ctx), g, p)
}
