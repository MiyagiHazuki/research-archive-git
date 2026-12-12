package httpapi

// Push sessions: PROTOCOL §3 and §5 over the transaction service. This layer
// parses paths and bodies strictly, bounds every body, maps the service's
// errors to statuses and never decides anything about a transaction itself.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/objectfmt"
)

// Pushes is the session service behind the Push endpoints; the transaction
// service implements it and cmd/ragd injects it. owner is always the grant's
// user and every method enforces that itself, so a session of another owner
// answers transaction.ErrNotFound exactly like an unknown one. A Session is
// only ever returned for operation "push".
//
// CreatePush is idempotent in the idempotency key: the same request again
// returns the original session and a different request under the key is
// transaction.ErrConflict. StagePart stores one manifest part once; the same
// bytes again are accepted and other bytes are a conflict. Reserve seals the
// manifest and leases the snapshot; a refusal for quota or physical space is a
// *transaction.Error of code quota_exceeded or insufficient_storage with the
// shortfall in Details. Missing lists up to limit Block IDs strictly after
// after, in ascending order; the handler asks for limit+1 to learn whether a
// following page exists. Upload consumes exactly one Block from body, taking
// the expected length from the lease, and returns transaction.ErrBusy while
// another writer holds the same new object; body's Close is the cancellation
// handle of the upload (see pushBody). Finalize re-checks tokenID, the grant's
// ID, before committing; a stale base_head is *transaction.Error of code
// head_conflict with the current HEAD in Details. Finalize returns the session
// in COMMITTED, or in VERIFYING while the commit is still running and the
// client polls the session; every refusal is an error.
type Pushes interface {
	CreatePush(ctx context.Context, owner, repo string, in transaction.Create) (transaction.Session, error)
	StagePart(ctx context.Context, owner, sid string, part int, raw []byte) error
	Reserve(ctx context.Context, owner, sid string, in transaction.Seal) (transaction.Session, error)
	Missing(ctx context.Context, owner, sid, after string, limit int) ([]string, error)
	Upload(ctx context.Context, owner, sid, id string, body io.ReadCloser) error
	GetSession(ctx context.Context, owner, sid string) (transaction.Session, error)
	RenewSession(ctx context.Context, owner, sid string) (transaction.Session, error)
	Abort(ctx context.Context, owner, sid string) (transaction.Session, error)
	Finalize(ctx context.Context, owner, sid, tokenID string) (transaction.Session, error)
}

const (
	// pushOperation is the operation of the sessions reachable through the
	// Push paths; sessions of any other operation answer 404 here.
	pushOperation = "push"
	// The session states a response depends on; the others pass through.
	stateVerifying = "VERIFYING"
	stateCommitted = "COMMITTED"

	maxSessionIDBytes      = 128
	maxIdempotencyKeyBytes = 128
	// uploadBodyLimit lets the service read one byte past the largest Block
	// to tell a longer body from a Block of exactly MaxBlockBytes.
	uploadBodyLimit = objectfmt.MaxBlockBytes + 1
)

// Error codes of the Push endpoints; the capacity, HEAD and permission codes
// are the service's own transaction.Error codes.
const (
	codeBusy                = "busy"
	codeConflict            = "conflict"
	codeIncomplete          = "incomplete"
	codeRequestTimeout      = "request_timeout"
	codeQuotaExceeded       = "quota_exceeded"
	codeInsufficientStorage = "insufficient_storage"
	codeHeadConflict        = "head_conflict"
	codePermissionDenied    = "permission_denied"

	// How the service spells the sentinel conditions inside a typed refusal.
	typedInvalid       = "invalid"
	typedStateConflict = "state_conflict"
)

var (
	createPushRoute  = endpoint{name: "repos.pushes", methods: []string{http.MethodPost}, handle: (*handler).createPush}
	pushSessionRoute = endpoint{name: "pushes.session", methods: []string{http.MethodGet, http.MethodDelete}, handle: (*handler).pushSession}
	renewPushRoute   = endpoint{name: "pushes.renew", methods: []string{http.MethodPost}, handle: (*handler).renewPush}
	stagePartRoute   = endpoint{name: "pushes.manifest", methods: []string{http.MethodPut}, handle: (*handler).stagePart}
	reservePushRoute = endpoint{name: "pushes.reserve", methods: []string{http.MethodPost}, handle: (*handler).reservePush}
	missingRoute     = endpoint{name: "pushes.missing", methods: []string{http.MethodGet}, handle: (*handler).missingObjects}
	uploadRoute      = endpoint{name: "pushes.objects", methods: []string{http.MethodPut}, handle: (*handler).uploadObject}
	finalizeRoute    = endpoint{name: "pushes.finalize", methods: []string{http.MethodPost}, handle: (*handler).finalizePush}
)

// pushRoute resolves the session paths below /api/v1/pushes. Every segment
// must be nonempty, so a trailing or doubled slash matches nothing instead of
// addressing an empty identifier, and any other suffix is simply unknown.
func pushRoute(segs []string) *endpoint {
	if slices.Contains(segs, "") {
		return nil
	}
	switch {
	case len(segs) == 2 && segs[0] == "pushes":
		return &pushSessionRoute
	case len(segs) == 3 && segs[0] == "pushes":
		switch segs[2] {
		case "renew":
			return &renewPushRoute
		case "reserve":
			return &reservePushRoute
		case "missing":
			return &missingRoute
		case "finalize":
			return &finalizeRoute
		}
	case len(segs) == 4 && segs[0] == "pushes":
		switch segs[2] {
		case "manifest":
			return &stagePartRoute
		case "objects":
			return &uploadRoute
		}
	}
	return nil
}

type pushSessionView struct {
	ID        string  `json:"id"`
	RepoID    string  `json:"repo_id"`
	Operation string  `json:"operation"`
	BaseHead  *string `json:"base_head"`
	Target    string  `json:"target"`
	State     string  `json:"state"`
	CreatedNS int64   `json:"created_ns"`
	ExpiresNS int64   `json:"expires_ns"`
	Result    *string `json:"result"`
	Failure   *string `json:"failure"`
}

type partView struct {
	Part int `json:"part"`
}

type objectView struct {
	ID string `json:"id"`
}

type missingPageView struct {
	Missing    []string `json:"missing"`
	NextCursor *string  `json:"next_cursor"`
}

func (h *handler) createPush(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	if !h.requireScope(w, r, g, auth.WriteScope) {
		return
	}
	repo := segs[1]
	if !repository.ValidID(repo) {
		h.fail(w, r, notFound("remote.error.repository_not_found"))
		return
	}
	var baseHead, target, key *string
	if bad := readPushBody(w, r, []bodyField{
		{"base_head", &baseHead}, {"target", &target}, {"idempotency_key", &key},
	}); bad != nil {
		h.fail(w, r, bad)
		return
	}
	for _, bad := range []*apiError{idField("base_head", baseHead, true), idField("target", target, false), keyField(key)} {
		if bad != nil {
			h.fail(w, r, bad)
			return
		}
	}
	in := transaction.Create{BaseHead: baseHead, Target: *target, IdempotencyKey: *key}
	s, err := h.pushes.CreatePush(r.Context(), g.Username, repo, in)
	if err != nil {
		h.failPush(w, r, err, "remote.error.repository_not_found")
		return
	}
	view, ok := pushSessionViewOf(s, "")
	if !ok || s.RepoID != repo || s.Target != in.Target || !sameOptional(s.BaseHead, in.BaseHead) {
		h.internalError(w, r, errInconsistentStore)
		return
	}
	w.Header().Set("Location", apiPrefix+"/pushes/"+s.ID)
	h.respond(w, r, http.StatusCreated, view)
}

func (h *handler) pushSession(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	var s transaction.Session
	var err error
	if r.Method == http.MethodDelete {
		s, err = h.pushes.Abort(r.Context(), g.Username, sid)
	} else {
		s, err = h.pushes.GetSession(r.Context(), g.Username, sid)
	}
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.pushSessionResponse(w, r, s, sid, http.StatusOK)
}

func (h *handler) renewPush(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	s, err := h.pushes.RenewSession(r.Context(), g.Username, sid)
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.pushSessionResponse(w, r, s, sid, http.StatusOK)
}

func (h *handler) stagePart(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	part, bad := parsePartNumber(segs[3])
	if bad != nil {
		h.fail(w, r, bad)
		return
	}
	if r.ContentLength > transaction.MaxPartBytes {
		h.fail(w, r, payloadTooLargeAt(transaction.MaxPartBytes))
		return
	}
	// Read the exact wire bytes once. Reserve the final EOF probe as well,
	// otherwise bytes.Buffer can double even at the maximum legal size.
	size, limit := r.ContentLength, int64(transaction.MaxPartBytes)
	if size < 0 {
		size = limit
	} else if size <= smallPartBytes {
		// Enforce the same bound used for admission even for custom HTTP handlers.
		limit = smallPartBytes
	}
	var body bytes.Buffer
	body.Grow(int(size) + bytes.MinRead)
	_, err := body.ReadFrom(http.MaxBytesReader(w, r.Body, limit))
	raw := body.Bytes()
	if err != nil {
		if r.Context().Err() != nil {
			h.failRetry(w, r, requestTimeout(), true)
		} else {
			h.fail(w, r, readFailure(err))
		}
		return
	}
	if len(raw) == 0 {
		h.fail(w, r, invalidBody(map[string]any{"reason": "empty_body"}))
		return
	}
	if err := h.pushes.StagePart(r.Context(), g.Username, sid, part, raw); err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, partView{Part: part})
}

func (h *handler) reservePush(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	var parts *int
	var hash *string
	if bad := readPushBody(w, r, []bodyField{{"parts", &parts}, {"manifest_hash", &hash}}); bad != nil {
		h.fail(w, r, bad)
		return
	}
	if bad := partsField(parts); bad != nil {
		h.fail(w, r, bad)
		return
	}
	if bad := idField("manifest_hash", hash, false); bad != nil {
		h.fail(w, r, bad)
		return
	}
	s, err := h.pushes.Reserve(r.Context(), g.Username, sid, transaction.Seal{Parts: *parts, ManifestHash: *hash})
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.pushSessionResponse(w, r, s, sid, http.StatusOK)
}

func (h *handler) missingObjects(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	limit, cursor, bad := pageWindow(r)
	if bad != nil {
		h.fail(w, r, bad)
		return
	}
	ids, err := h.pushes.Missing(r.Context(), g.Username, sid, cursor, limit+1)
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	page, ok := missingPage(ids, limit)
	if !ok {
		h.internalError(w, r, errInconsistentStore)
		return
	}
	h.respond(w, r, http.StatusOK, page)
}

func (h *handler) uploadObject(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	id, err := objectfmt.ParseID(segs[3])
	if err != nil {
		h.fail(w, r, invalidArgument("remote.error.invalid_object_id", map[string]any{"field": "id", "reason": "malformed"}))
		return
	}
	if r.ContentLength > objectfmt.MaxBlockBytes {
		h.fail(w, r, payloadTooLargeAt(objectfmt.MaxBlockBytes))
		return
	}
	body := newPushBody(w, r)
	err = h.pushes.Upload(r.Context(), g.Username, sid, id.String(), body)
	body.detach()
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	h.respond(w, r, http.StatusOK, objectView{ID: id.String()})
}

func (h *handler) finalizePush(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	sid := segs[1]
	if !h.pushSessionPath(w, r, g, sid) {
		return
	}
	s, err := h.pushes.Finalize(r.Context(), g.Username, sid, g.ID)
	if err != nil {
		h.failPush(w, r, err, "remote.error.session_not_found")
		return
	}
	switch s.State {
	case stateCommitted:
		if s.Result == nil {
			h.internalError(w, r, errInconsistentStore)
			return
		}
		h.pushSessionResponse(w, r, s, sid, http.StatusOK)
	case stateVerifying:
		h.pushSessionResponse(w, r, s, sid, http.StatusAccepted)
	default:
		h.internalError(w, r, fmt.Errorf("%w: finalize returned state %q", errInconsistentStore, s.State))
	}
}

// pushSessionPath performs the checks shared by every /pushes/{sid} endpoint:
// the write scope and a well-formed session identifier. Unknown, malformed
// and foreign identifiers all answer the same 404.
func (h *handler) pushSessionPath(w http.ResponseWriter, r *http.Request, g auth.Grant, sid string) bool {
	if !h.requireScope(w, r, g, auth.WriteScope) {
		return false
	}
	if !validSessionID(sid) {
		h.fail(w, r, notFound("remote.error.session_not_found"))
		return false
	}
	return true
}

func (h *handler) pushSessionResponse(w http.ResponseWriter, r *http.Request, s transaction.Session, sid string, status int) {
	// A session of another operation is not reachable through the Push paths.
	if s.Operation != pushOperation {
		h.fail(w, r, notFound("remote.error.session_not_found"))
		return
	}
	view, ok := pushSessionViewOf(s, sid)
	if !ok {
		h.internalError(w, r, errInconsistentStore)
		return
	}
	h.respond(w, r, status, view)
}

// failPush answers an error of the Pushes service. A typed refusal of
// capacity, HEAD or permission keeps its code and details. A sentinel, or a
// typed refusal that names a sentinel condition, is answered like the
// sentinel with the service's details; the match is made on errors.Is or on
// the typed spelling, whichever the service provides. The service's answer
// comes first because interrupting a stalled upload cancels the request
// context as a side effect, and its reason for the interruption is what the
// client needs. An error that matches nothing and belongs to a request that
// ended is a 408; any other typed code passes through as 409, and causes that
// map nowhere stay in the server log.
func (h *handler) failPush(w http.ResponseWriter, r *http.Request, err error, notFoundKey string) {
	var typed *transaction.Error
	isTyped := errors.As(err, &typed)
	if isTyped {
		if e := typedPushError(typed); e != nil {
			h.fail(w, r, e)
			return
		}
	}
	var details map[string]any
	if isTyped {
		details = typed.Details
	}
	named := func(sentinel error, spelled string) bool {
		return errors.Is(err, sentinel) || isTyped && typed.Code == spelled
	}
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		h.fail(w, r, payloadTooLargeAt(tooLarge.Limit))
	case named(transaction.ErrBusy, codeBusy):
		h.failRetry(w, r, &apiError{status: http.StatusConflict, code: codeBusy, key: "remote.error.busy", details: details}, true)
	case named(transaction.ErrIncomplete, codeIncomplete):
		h.fail(w, r, &apiError{status: http.StatusConflict, code: codeIncomplete, key: "remote.error.incomplete", details: details})
	case named(transaction.ErrConflict, typedStateConflict), named(transaction.ErrConflict, codeConflict):
		h.fail(w, r, &apiError{status: http.StatusConflict, code: codeConflict, key: "remote.error.conflict", details: details})
	case named(transaction.ErrInvalid, typedInvalid):
		h.fail(w, r, invalidArgument("remote.error.invalid_push_request", details))
	case named(transaction.ErrNotFound, codeNotFound), errors.Is(err, repository.ErrNotFound):
		h.fail(w, r, &apiError{status: http.StatusNotFound, code: codeNotFound, key: notFoundKey, details: details})
	case isTyped:
		slog.Default().WarnContext(r.Context(), "unmapped transaction error code", "route", routeLabel(r), "code", typed.Code)
		h.fail(w, r, &apiError{status: http.StatusConflict, code: typed.Code, key: "remote.error.push_refused", details: details})
	case r.Context().Err() != nil:
		h.failRetry(w, r, requestTimeout(), true)
	default:
		h.internalError(w, r, err)
	}
}

func typedPushError(e *transaction.Error) *apiError {
	switch e.Code {
	case codeQuotaExceeded:
		return &apiError{status: http.StatusInsufficientStorage, code: e.Code, key: "remote.error.quota_exceeded", details: e.Details}
	case codeInsufficientStorage:
		return &apiError{status: http.StatusInsufficientStorage, code: e.Code, key: "remote.error.insufficient_storage", details: e.Details}
	case codeHeadConflict:
		return &apiError{status: http.StatusConflict, code: e.Code, key: "remote.error.head_conflict", details: e.Details}
	case codePermissionDenied:
		return &apiError{status: http.StatusForbidden, code: e.Code, key: "remote.error.permission_denied", details: e.Details}
	}
	return nil
}

func requestTimeout() *apiError {
	return &apiError{status: http.StatusRequestTimeout, code: codeRequestTimeout, key: "remote.error.request_timeout"}
}

func payloadTooLargeAt(limit int64) *apiError {
	return &apiError{http.StatusRequestEntityTooLarge, codePayloadTooLarge, "remote.error.payload_too_large", map[string]any{"limit_bytes": limit}}
}

// pushSessionViewOf checks that the service answered about the session that
// was asked for: a Push of a repository, identified as expected.
func pushSessionViewOf(s transaction.Session, sid string) (pushSessionView, bool) {
	if s.Operation != pushOperation || s.State == "" || !repository.ValidID(s.RepoID) {
		return pushSessionView{}, false
	}
	if sid == "" {
		if !validSessionID(s.ID) {
			return pushSessionView{}, false
		}
	} else if s.ID != sid {
		return pushSessionView{}, false
	}
	if _, err := objectfmt.ParseID(s.Target); err != nil {
		return pushSessionView{}, false
	}
	for _, id := range []*string{s.BaseHead, s.Result} {
		if id != nil {
			if _, err := objectfmt.ParseID(*id); err != nil {
				return pushSessionView{}, false
			}
		}
	}
	return pushSessionView{
		ID: s.ID, RepoID: s.RepoID, Operation: s.Operation, BaseHead: s.BaseHead, Target: s.Target,
		State: s.State, CreatedNS: s.CreatedNS, ExpiresNS: s.ExpiresNS, Result: s.Result, Failure: s.Failure,
	}, true
}

// validSessionID accepts 1 to 128 printable ASCII characters other than "/"
// so an identifier travels in a path segment unchanged; the service issues
// them and nothing about their shape is interpreted here.
func validSessionID(sid string) bool {
	if len(sid) == 0 || len(sid) > maxSessionIDBytes {
		return false
	}
	for i := 0; i < len(sid); i++ {
		if c := sid[i]; c < 0x21 || c > 0x7e || c == '/' {
			return false
		}
	}
	return true
}

// missingPage turns one ascending page of IDs into the public page: the
// store-style extra row reveals whether another page follows.
func missingPage(ids []string, limit int) (missingPageView, bool) {
	if len(ids) > limit+1 {
		return missingPageView{}, false
	}
	for i, id := range ids {
		if _, err := objectfmt.ParseID(id); err != nil || (i > 0 && ids[i-1] >= id) {
			return missingPageView{}, false
		}
	}
	next := (*string)(nil)
	if len(ids) > limit {
		last := ids[limit-1]
		next = &last
		ids = ids[:limit]
	}
	if ids == nil {
		ids = []string{}
	}
	return missingPageView{Missing: ids, NextCursor: next}, true
}

// pageWindow reads the limit and cursor of a paged listing; the cursor is an
// object ID.
func pageWindow(r *http.Request) (int, string, *apiError) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, "", invalidArgument("remote.error.malformed_query", map[string]any{"reason": "malformed_query"})
	}
	limit := defaultListLimit
	if value, present, ok := single(query, "limit"); present {
		n, err := strconv.Atoi(value)
		if !ok || err != nil || n < 1 || n > maxListLimit {
			return 0, "", invalidArgument("remote.error.invalid_query", map[string]any{"field": "limit", "min": 1, "max": maxListLimit})
		}
		limit = n
	}
	var cursor string
	if value, present, ok := single(query, "cursor"); present {
		if _, err := objectfmt.ParseID(value); !ok || err != nil {
			return 0, "", invalidArgument("remote.error.invalid_query", map[string]any{"field": "cursor"})
		}
		cursor = value
	}
	return limit, cursor, nil
}

// parsePartNumber accepts the canonical decimal spelling of a part number:
// digits only, no leading zero, and below the part limit.
func parsePartNumber(s string) (int, *apiError) {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return 0, invalidArgument("remote.error.invalid_manifest_part", map[string]any{"field": "part", "reason": "malformed"})
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, invalidArgument("remote.error.invalid_manifest_part", map[string]any{"field": "part", "reason": "malformed"})
		}
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n >= transaction.MaxParts {
		return 0, invalidArgument("remote.error.invalid_manifest_part", map[string]any{"field": "part", "reason": "out_of_range", "max": transaction.MaxParts - 1})
	}
	return int(n), nil
}

// bodyField is one accepted member of a JSON request body: its name and the
// destination its value decodes into. Decoding into a pointer keeps null
// apart from a missing member.
type bodyField struct {
	name string
	into any
}

// readPushBody decodes one strict JSON object of at most maxCreateBodyBytes.
func readPushBody(w http.ResponseWriter, r *http.Request, fields []bodyField) *apiError {
	if r.ContentLength > maxCreateBodyBytes {
		return payloadTooLarge()
	}
	return decodeBody(http.MaxBytesReader(w, r.Body, maxCreateBodyBytes), fields)
}

// decodeBody accepts exactly one JSON object whose members are the named
// fields, each at most once, with nothing after it. Nothing from the body is
// echoed in the returned error; keys and values are client input.
func decodeBody(body io.Reader, fields []bodyField) *apiError {
	dec := json.NewDecoder(body)
	token, err := dec.Token()
	switch {
	case err == io.EOF:
		return invalidBody(map[string]any{"reason": "empty_body"})
	case err != nil:
		return bodyFailure(err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return invalidBody(map[string]any{"reason": "not_object"})
	}
	seen := make(map[string]bool, len(fields))
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return bodyFailure(err)
		}
		key, _ := keyToken.(string)
		field, found := findBodyField(fields, key)
		if !found {
			return invalidBody(map[string]any{"reason": "unexpected_field"})
		}
		if seen[key] {
			return invalidBody(map[string]any{"field": key, "reason": "duplicated"})
		}
		seen[key] = true
		if err := dec.Decode(field.into); err != nil {
			return decodeFailure(key, err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return bodyFailure(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return invalidBody(map[string]any{"reason": "trailing_data"})
	}
	for _, field := range fields {
		if !seen[field.name] {
			return invalidBody(map[string]any{"field": field.name, "reason": "missing"})
		}
	}
	return nil
}

func findBodyField(fields []bodyField, name string) (bodyField, bool) {
	for _, field := range fields {
		if field.name == name {
			return field, true
		}
	}
	return bodyField{}, false
}

func decodeFailure(field string, err error) *apiError {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return payloadTooLargeAt(tooLarge.Limit)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return invalidBody(map[string]any{"field": field, "reason": "wrong_type"})
	}
	return invalidBody(map[string]any{"reason": "malformed_json"})
}

// readFailure answers a body that could not be read to the end; a request
// that ended is answered separately by the caller as retryable.
func readFailure(err error) *apiError {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return payloadTooLargeAt(tooLarge.Limit)
	}
	return invalidBody(map[string]any{"reason": "unreadable_body"})
}

// idField checks an object ID member: null passes only when nullable.
func idField(name string, v *string, nullable bool) *apiError {
	if v == nil {
		if nullable {
			return nil
		}
		return invalidBody(map[string]any{"field": name, "reason": "null"})
	}
	if _, err := objectfmt.ParseID(*v); err != nil {
		return invalidBody(map[string]any{"field": name, "reason": "malformed"})
	}
	return nil
}

func keyField(v *string) *apiError {
	if v == nil {
		return invalidBody(map[string]any{"field": "idempotency_key", "reason": "null"})
	}
	key := *v
	if len(key) == 0 || len(key) > maxIdempotencyKeyBytes {
		return invalidBody(map[string]any{"field": "idempotency_key", "reason": "malformed"})
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return invalidBody(map[string]any{"field": "idempotency_key", "reason": "malformed"})
		}
	}
	return nil
}

func partsField(v *int) *apiError {
	if v == nil {
		return invalidBody(map[string]any{"field": "parts", "reason": "null"})
	}
	if *v < 1 || *v > transaction.MaxParts {
		return invalidBody(map[string]any{"field": "parts", "reason": "out_of_range", "min": 1, "max": transaction.MaxParts})
	}
	return nil
}

func sameOptional(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// pushBody is the body handed to Pushes.Upload. It caps the body one byte
// past the largest Block so the service can tell a longer body from a Block
// of exactly MaxBlockBytes, and it is the cancellation handle of an upload in
// progress. The service calls Close only to abort the session, let it expire
// or honour request cancellation; Close then moves the connection's read
// deadline to now before closing, because the underlying Close waits on the
// lock of a Read that is blocked on a stalled client and only the deadline
// wakes it. An interrupting Close reports success: the drain failure that
// follows is its own doing. Once the handler has detached the body, or the
// body was read to EOF, Close only closes: a finished upload never leaves a
// past deadline on a connection that returns to the keep-alive pool, and on
// a natural return the server closes the body itself.
type pushBody struct {
	io.ReadCloser
	controller *http.ResponseController
	mu         sync.Mutex
	eof        bool
	detached   bool
}

func newPushBody(w http.ResponseWriter, r *http.Request) *pushBody {
	return &pushBody{
		ReadCloser: http.MaxBytesReader(w, r.Body, uploadBodyLimit),
		controller: http.NewResponseController(w),
	}
}

func (b *pushBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return n, &http.MaxBytesError{Limit: objectfmt.MaxBlockBytes}
	case errors.Is(err, io.EOF):
		b.mu.Lock()
		b.eof = true
		b.mu.Unlock()
	}
	return n, err
}

func (b *pushBody) Close() error {
	b.mu.Lock()
	interrupt := !b.eof && !b.detached
	b.mu.Unlock()
	if interrupt {
		_ = b.controller.SetReadDeadline(time.Now())
		_ = b.ReadCloser.Close()
		return nil
	}
	return b.ReadCloser.Close()
}

// detach runs once Upload has returned: the request is over, so a Close that
// arrives late from a cancellation path must not touch the connection.
func (b *pushBody) detach() {
	b.mu.Lock()
	b.detached = true
	b.mu.Unlock()
}
