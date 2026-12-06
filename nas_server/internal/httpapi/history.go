package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/repository"
	t "rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/objectfmt"
)

type Histories interface {
	CreatePull(context.Context, string, string, *string) (t.Session, error)
	GetPull(context.Context, string, string) (t.Session, error)
	RenewPull(context.Context, string, string) (t.Session, error)
	ClosePull(context.Context, string, string) (t.Session, error)
	PullManifest(context.Context, string, string, string, int) (t.ManifestPage, error)
	StreamPull(context.Context, string, string, string, func(context.Context, io.ReadSeeker, int64) error) error
	History(context.Context, string, string, string, int) (t.CommitPage, error)
	Prune(context.Context, string, string, string, string) (t.CommitRecord, error)
	Restore(context.Context, string, string, string, t.RestoreRequest) (t.Session, error)
}

var (
	pullCreate     = endpoint{"repos.pulls", []string{"POST"}, (*handler).openPull}
	pullSession    = endpoint{"pulls.session", []string{"GET", "DELETE"}, (*handler).pullState}
	pullRenew      = endpoint{"pulls.renew", []string{"POST"}, (*handler).pullState}
	pullManifest   = endpoint{"pulls.manifest", []string{"GET"}, (*handler).readManifest}
	pullObject     = endpoint{"pulls.objects", []string{"GET"}, (*handler).readObject}
	historyList    = endpoint{"repos.commits", []string{"GET"}, (*handler).commits}
	historyPrune   = endpoint{"repos.prune", []string{"DELETE"}, (*handler).prune}
	historyRestore = endpoint{"repos.restore", []string{"POST"}, (*handler).restore}
)

func historyRoute(p []string) *endpoint {
	if len(p) < 2 || slices.Contains(p, "") {
		return nil
	}
	switch p[0] {
	case "repos":
		if len(p) == 3 {
			switch p[2] {
			case "pulls":
				return &pullCreate
			case "commits":
				return &historyList
			case "restore":
				return &historyRestore
			}
		}
		if len(p) == 4 && p[2] == "commits" {
			return &historyPrune
		}
	case "pulls":
		switch len(p) {
		case 2:
			return &pullSession
		case 3:
			switch p[2] {
			case "manifest":
				return &pullManifest
			case "renew":
				return &pullRenew
			}
		case 4:
			if p[2] == "objects" {
				return &pullObject
			}
		}
	}
	return nil
}
func (h *handler) openPull(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, false) {
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCreateBodyBytes))
	if err != nil {
		h.fail(w, r, readFailure(err))
		return
	}
	var commit *string
	if raw := bytes.TrimSpace(b); len(raw) != 0 {
		if bad := decodeBody(bytes.NewReader(raw), nil); bad != nil {
			if bad = decodeBody(bytes.NewReader(raw), []bodyField{{"commit", &commit}}); bad != nil {
				h.fail(w, r, bad)
				return
			}
		}
	}
	if bad := idField("commit", commit, true); bad != nil {
		h.fail(w, r, bad)
		return
	}
	s, err := h.hist.CreatePull(r.Context(), g.Username, p[1], commit)
	if err != nil {
		h.failPush(w, r, err, "remote.error.snapshot_not_found")
		return
	}
	w.Header().Set("Location", apiPrefix+"/pulls/"+s.ID)
	h.respond(w, r, http.StatusCreated, s)
}
func (h *handler) authHistory(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string, write bool) bool {
	scope := auth.ReadScope
	if write {
		scope = auth.WriteScope
	}
	if !h.requireScope(w, r, g, scope) {
		return false
	}
	if !repository.ValidID(p[1]) { // both repository and session IDs are opaque 128-bit IDs
		h.fail(w, r, notFound("remote.error.resource_not_found"))
		return false
	}
	return true
}
func (h *handler) pullState(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, false) {
		return
	}
	var s t.Session
	var err error
	switch r.Method {
	case http.MethodDelete:
		s, err = h.hist.ClosePull(r.Context(), g.Username, p[1])
	case http.MethodPost:
		s, err = h.hist.RenewPull(r.Context(), g.Username, p[1])
	default:
		s, err = h.hist.GetPull(r.Context(), g.Username, p[1])
	}
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, s)
}
func (h *handler) readManifest(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, false) {
		return
	}
	n, after, bad := pageWindow(r)
	if bad != nil {
		h.fail(w, r, bad)
		return
	}
	page, err := h.hist.PullManifest(r.Context(), g.Username, p[1], after, n)
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, page)
}
func (h *handler) commits(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, false) {
		return
	}
	n, next, bad := pageWindow(r)
	if bad != nil {
		h.fail(w, r, bad)
		return
	}
	page, err := h.hist.History(r.Context(), g.Username, p[1], next, n)
	if err != nil {
		h.failPush(w, r, err, "remote.error.repository_or_commit_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, page)
}
func (h *handler) prune(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, true) {
		return
	}
	if _, err := objectfmt.ParseID(p[3]); err != nil {
		h.fail(w, r, notFound("remote.error.commit_not_found"))
		return
	}
	rec, err := h.hist.Prune(r.Context(), g.Username, p[1], p[3], g.ID)
	if err != nil {
		h.failPush(w, r, err, "remote.error.commit_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, rec)
}
func (h *handler) restore(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, true) {
		return
	}
	var base, commit, key *string
	if bad := readPushBody(w, r, []bodyField{{"base_head", &base}, {"commit", &commit}, {"idempotency_key", &key}}); bad != nil {
		h.fail(w, r, bad)
		return
	}
	for _, bad := range []*apiError{idField("base_head", base, true), idField("commit", commit, false), keyField(key)} {
		if bad != nil {
			h.fail(w, r, bad)
			return
		}
	}
	s, err := h.hist.Restore(r.Context(), g.Username, p[1], g.ID, t.RestoreRequest{Commit: *commit, BaseHead: base, IdempotencyKey: *key})
	if err != nil {
		h.failPush(w, r, err, "remote.error.snapshot_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, s)
}

// byteRange accepts a single inclusive HTTP byte range. Decimal parsing
// rejects signs, overflow and empty fields; suffixes clamp to object size.
func byteRange(header []string, size int64) (start, count int64, ok bool) {
	if len(header) == 0 {
		return 0, size, true
	}
	if len(header) != 1 || size <= 0 {
		return 0, 0, false
	}
	s, ok := strings.CutPrefix(header[0], "bytes=")
	if !ok {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, false
	}
	decimal := func(v string) (int64, bool) {
		if v == "" || strings.Trim(v, "0123456789") != "" {
			return 0, false
		}
		n, e := strconv.ParseInt(v, 10, 64)
		return n, e == nil
	}
	if a == "" {
		n, ok := decimal(b)
		if !ok || n == 0 {
			return 0, 0, false
		}
		n = min(n, size)
		return size - n, n, true
	}
	first, ok := decimal(a)
	if !ok || first >= size {
		return 0, 0, false
	}
	last := size - 1
	if b != "" {
		n, ok := decimal(b)
		if !ok || n < first {
			return 0, 0, false
		}
		last = min(n, last)
	}
	return first, last - first + 1, true
}
func (h *handler) readObject(w http.ResponseWriter, r *http.Request, g auth.Grant, p []string) {
	if !h.authHistory(w, r, g, p, false) {
		return
	}
	id := p[3]
	if _, err := objectfmt.ParseID(id); err != nil {
		h.fail(w, r, invalidArgument("remote.error.invalid_object_id", map[string]any{"field": "id", "reason": "malformed"}))
		return
	}
	sent := false
	err := h.hist.StreamPull(r.Context(), g.Username, p[1], id, func(ctx context.Context, reader io.ReadSeeker, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rangeHeader := r.Header.Values("Range")
		start, count, ok := byteRange(rangeHeader, size)
		w.Header().Set("Accept-Ranges", "bytes")
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			h.fail(w, r, &apiError{status: 416, code: "invalid_range", key: "remote.error.invalid_range"})
			return nil
		}
		if _, err := reader.Seek(start, io.SeekStart); err != nil {
			return err
		}
		status := http.StatusOK
		if len(rangeHeader) != 0 {
			status = http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+count-1, size))
		}
		rc := http.NewResponseController(w)
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { defer close(done); interruptIO(r, rc, false, true) })
		defer func() {
			if !stop() {
				<-done
			}
		}()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(count, 10))
		w.Header().Set("ETag", strconv.Quote(id))
		w.Header().Set("Cache-Control", "private, no-store")
		sent = true
		w.WriteHeader(status)
		if _, err := io.CopyN(w, reader, count); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil {
			return err
		}
		slog.InfoContext(ctx, "remote object download", "status", status, "bytes", count)
		return nil
	})
	if err != nil {
		if sent {
			panic(http.ErrAbortHandler)
		}
		h.failPush(w, r, err, "remote.error.session_or_object_not_found")
	}
}
