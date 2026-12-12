// Package httpapi serves the remote JSON API below /api/v1. cmd/ragd puts the
// handler behind TLS; every request authenticates with a bearer token and its
// identity comes only from the validated grant.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/chunking"
	"rag.local/nas/pkg/objectfmt"
)

const (
	apiPrefix = "/api/v1"
	// protocolVersion and objectFormatVersion are bumped independently.
	protocolVersion     = 1
	objectFormatVersion = 1

	defaultListLimit   = 100
	maxListLimit       = 256
	maxCreateBodyBytes = 4096
)

// maxMetadataObjectBytes is the largest File, Tree or Commit payload that
// object format 1 accepts; the chunk profile below comes from pkg/chunking.
// Capabilities publish that profile for interoperability, but it is only
// enforced once transfers are enabled.
const maxMetadataObjectBytes = objectfmt.MaxPayloadBytes

// Error codes; every error body carries code, message, retryable and details.
const (
	codeUnauthorized      = "unauthorized"
	codeInsufficientScope = "insufficient_scope"
	codeInvalidArgument   = "invalid_argument"
	codeNotFound          = "not_found"
	codeMethodNotAllowed  = "method_not_allowed"
	codeRepoExists        = "repo_exists"
	codePayloadTooLarge   = "payload_too_large"
	codeInternal          = "internal_error"
)

// RepoStore is the persistence this handler needs; the repository service
// implements it and cmd/ragd injects it.
type RepoStore interface {
	CreateRepo(ctx context.Context, owner, name string) (repository.Repo, error)
	ListRepos(ctx context.Context, owner, after string, limit int) ([]repository.Repo, error)
	GetRepo(ctx context.Context, owner, id string) (repository.Repo, error)
	UserQuota(ctx context.Context, owner string) (repository.Quota, error)
	SetAccountLanguage(ctx context.Context, grant auth.Grant, language string) error
}

// New returns the remote API handler. A nil dependency is a wiring mistake and
// panics instead of serving requests without authentication or storage. The
// optional Pushes service enables the Push endpoints; without it they answer
// 404 and capabilities reports transfers_enabled false.
func New(tokens *auth.Tokens, store RepoStore, pushes ...Pushes) http.Handler {
	return newHandler(tokens, store, pushes...)
}
func newHandler(tokens *auth.Tokens, store RepoStore, pushes ...Pushes) *handler {
	if tokens == nil || store == nil || len(pushes) > 1 {
		panic("httpapi: tokens and store must not be nil and at most one pushes service is accepted")
	}
	if len(pushes) == 1 {
		history, _ := pushes[0].(Histories)
		return &handler{tokens: tokens, store: store, pushes: pushes[0], hist: history, snapshots: make(chan struct{}, maxSnapshotWork)}
	}
	return &handler{tokens: tokens, store: store}
}

type handler struct {
	tokens    *auth.Tokens
	store     RepoStore
	pushes    Pushes // nil until transfers are wired in
	hist      Histories
	lifecycle Lifecycle
	snapshots chan struct{} // includes parsing, storage work and writing the reply
}

type routeKey struct{}

// Keep timing metadata separate from the URL, owner and session identifiers.
type requestRoute struct {
	name    string
	started time.Time
	reset   bool
}

type endpoint struct {
	name    string
	methods []string
	handle  func(*handler, http.ResponseWriter, *http.Request, auth.Grant, []string)
}

var (
	capabilitiesRoute = endpoint{name: "capabilities", methods: []string{http.MethodGet}, handle: (*handler).capabilities}
	quotaRoute        = endpoint{name: "me.quota", methods: []string{http.MethodGet}, handle: (*handler).quota}
	reposRoute        = endpoint{name: "repos", methods: []string{http.MethodGet, http.MethodPost}, handle: (*handler).repos}
	repoRoute         = endpoint{name: "repos.get", methods: []string{http.MethodGet}, handle: (*handler).repoDetail}
	headRoute         = endpoint{name: "repos.head", methods: []string{http.MethodGet}, handle: (*handler).repoHead}
)

var errInconsistentStore = errors.New("store returned a repository outside the requested owner or id")

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Until a token is validated only the header decides; nothing about an
	// account is looked up or revealed for a request refused before that.
	r = withAccountLanguage(r, "")
	segs := apiSegments(r.URL.Path)
	var ep *endpoint
	switch {
	case slices.Equal(segs, []string{"capabilities"}):
		ep = &capabilitiesRoute
	case slices.Equal(segs, []string{"me", "language"}):
		ep = &profileLanguageRoute
	case slices.Equal(segs, []string{"me", "quota"}):
		ep = &quotaRoute
	case slices.Equal(segs, []string{"repos"}):
		ep = &reposRoute
	case len(segs) == 2 && segs[0] == "repos":
		ep = &repoRoute
		if h.lifecycle != nil {
			ep = &repoLifecycleRoute
		}
	case len(segs) == 3 && segs[0] == "repos" && segs[2] == "head":
		ep = &headRoute
	case h.pushes != nil && len(segs) == 3 && segs[0] == "repos" && segs[1] != "" && segs[2] == "pushes":
		ep = &createPushRoute
	case h.pushes != nil && len(segs) > 1 && segs[0] == "pushes":
		ep = pushRoute(segs)
	case h.hist != nil:
		ep = historyRoute(segs)
	}
	if ep == nil {
		h.fail(w, r, notFound("remote.error.route_unknown"))
		return
	}
	route := &requestRoute{name: ep.name, started: time.Now()}
	r = r.WithContext(context.WithValue(r.Context(), routeKey{}, route))
	if !slices.Contains(ep.methods, r.Method) {
		w.Header().Set("Allow", strings.Join(ep.methods, ", "))
		h.fail(w, r, methodNotAllowed())
		return
	}
	// Take a slot before the database lookup, not after reading a body or
	// decoding a graph. A busy writer must not accumulate queued manifests.
	snapshot := needsSnapshotSlot(ep, r.ContentLength)
	if snapshot {
		if !h.admitSnapshot(w, r) {
			return
		}
		defer func() { <-h.snapshots }()
	}
	// net/http starts WriteTimeout before storage work. Even token lookup
	// can wait behind another reservation on the single SQLite connection.
	// Pause only the write timer for admitted snapshot routes; header and
	// body reads stay bounded. respond restores it even on auth failures.
	if (snapshot || ep == &stagePartRoute) && r.Context().Err() == nil {
		route.reset = http.NewResponseController(w).SetWriteDeadline(time.Time{}) == nil
	}
	grant, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if grant.Language != "" {
		r = withAccountLanguage(r, grant.Language)
	}
	h.managed(w, r, grant, segs, ep)
}

// apiSegments splits the path below /api/v1 without normalization, so odd
// spellings never redirect or echo back; they simply match no route.
func apiSegments(path string) []string {
	rest, ok := strings.CutPrefix(path, apiPrefix+"/")
	if !ok {
		return nil
	}
	return strings.Split(rest, "/")
}

func (h *handler) authenticate(w http.ResponseWriter, r *http.Request) (auth.Grant, bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) == 1 {
		if scheme, bearer, ok := strings.Cut(headers[0], " "); ok && strings.EqualFold(scheme, "bearer") {
			grant, err := h.tokens.Authenticate(r.Context(), bearer)
			switch {
			case err == nil:
				return grant, true
			case errors.Is(err, auth.ErrCredential):
				h.unauthorized(w, r)
			default:
				h.internalError(w, r, err)
			}
			return auth.Grant{}, false
		}
	}
	h.unauthorized(w, r)
	return auth.Grant{}, false
}

// requireScope passes when the grant allows any of the listed scopes.
func (h *handler) requireScope(w http.ResponseWriter, r *http.Request, g auth.Grant, scopes ...string) bool {
	for _, scope := range scopes {
		if g.Allows(scope) {
			return true
		}
	}
	w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
	h.fail(w, r, &apiError{http.StatusForbidden, codeInsufficientScope, "remote.error.insufficient_scope", map[string]any{"required_scopes": scopes}})
	return false
}

type chunkingProfile struct {
	Profile        string `json:"profile"`
	WholeFileBytes int64  `json:"whole_file_bytes"`
	MinBytes       int64  `json:"min_bytes"`
	TargetBytes    int64  `json:"target_bytes"`
	MaxBytes       int64  `json:"max_bytes"`
}

// capabilitiesView publishes the protocol, object format and every limit a
// client must plan around. The transfer limits are constants of the protocol
// and are published whether or not transfers_enabled: they apply once it is.
type capabilitiesView struct {
	ProtocolVersion        int             `json:"protocol_version"`
	ObjectFormatVersion    int             `json:"object_format_version"`
	TransfersEnabled       bool            `json:"transfers_enabled"`
	MaxRequestBodyBytes    int             `json:"max_request_body_bytes"`
	MaxManifestPartBytes   int             `json:"max_manifest_part_bytes"`
	MaxManifestDescriptors int             `json:"max_manifest_descriptors"`
	MaxManifestParts       int             `json:"max_manifest_parts"`
	MaxBlockBytes          int             `json:"max_block_bytes"`
	MaxSnapshotObjects     int             `json:"max_snapshot_objects"`
	MaxStagedBytes         int             `json:"max_staged_bytes"`
	MaxSessions            int             `json:"max_sessions"`
	LeaseSeconds           int             `json:"lease_seconds"`
	MaxMetadataObjectBytes int64           `json:"max_metadata_object_bytes"`
	DefaultListLimit       int             `json:"default_list_limit"`
	MaxListLimit           int             `json:"max_list_limit"`
	Chunking               chunkingProfile `json:"chunking"`
}

func (h *handler) capabilities(w http.ResponseWriter, r *http.Request, g auth.Grant, _ []string) {
	if !h.requireScope(w, r, g, auth.ReadScope, auth.WriteScope) {
		return
	}
	h.respond(w, r, http.StatusOK, capabilitiesView{
		ProtocolVersion:        protocolVersion,
		ObjectFormatVersion:    objectFormatVersion,
		TransfersEnabled:       h.pushes != nil,
		MaxRequestBodyBytes:    maxCreateBodyBytes,
		MaxManifestPartBytes:   transaction.MaxPartBytes,
		MaxManifestDescriptors: transaction.MaxPartObjects,
		MaxManifestParts:       transaction.MaxParts,
		MaxBlockBytes:          objectfmt.MaxBlockBytes,
		MaxSnapshotObjects:     transaction.MaxSnapshotObjects,
		MaxStagedBytes:         transaction.MaxStagedBytesPerOwner,
		MaxSessions:            transaction.MaxOwnerSessions,
		LeaseSeconds:           int(transaction.LeaseTime / time.Second),
		MaxMetadataObjectBytes: maxMetadataObjectBytes,
		DefaultListLimit:       defaultListLimit,
		MaxListLimit:           maxListLimit,
		Chunking: chunkingProfile{
			Profile:        chunking.Profile,
			WholeFileBytes: chunking.WholeFileBytes,
			MinBytes:       chunking.MinBytes,
			TargetBytes:    chunking.TargetBytes,
			MaxBytes:       chunking.MaxBytes,
		},
	})
}

func (h *handler) quota(w http.ResponseWriter, r *http.Request, g auth.Grant, _ []string) {
	if !h.requireScope(w, r, g, auth.ReadScope, auth.WriteScope) {
		return
	}
	q, err := h.store.UserQuota(r.Context(), g.Username)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.respond(w, r, http.StatusOK, q)
}

type repoView struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Owner string  `json:"owner"`
	Head  *string `json:"head"`
}

type repoListView struct {
	Repos      []repoView `json:"repos"`
	NextCursor *string    `json:"next_cursor"`
}

type headView struct {
	Head *string `json:"head"`
}

func (h *handler) repos(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	if r.Method == http.MethodPost {
		h.createRepo(w, r, g, segs)
		return
	}
	h.listRepos(w, r, g, segs)
}

func (h *handler) listRepos(w http.ResponseWriter, r *http.Request, g auth.Grant, _ []string) {
	if !h.requireScope(w, r, g, auth.ReadScope) {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.fail(w, r, invalidArgument("remote.error.malformed_query", map[string]any{"reason": "malformed_query"}))
		return
	}
	limit := defaultListLimit
	if value, present, ok := single(query, "limit"); present {
		n, err := strconv.Atoi(value)
		if !ok || err != nil || n < 1 || n > maxListLimit {
			h.fail(w, r, invalidArgument("remote.error.invalid_query", map[string]any{"field": "limit", "min": 1, "max": maxListLimit}))
			return
		}
		limit = n
	}
	var cursor string
	if value, present, ok := single(query, "cursor"); present {
		if !ok || !repository.ValidID(value) {
			h.fail(w, r, invalidArgument("remote.error.invalid_query", map[string]any{"field": "cursor"}))
			return
		}
		cursor = value
	}
	repos, err := h.store.ListRepos(r.Context(), g.Username, cursor, limit+1)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	for _, repo := range repos {
		if repo.Owner != g.Username || !repository.ValidID(repo.ID) {
			h.internalError(w, r, errInconsistentStore)
			return
		}
	}
	// The store returns one extra row to reveal whether another page follows.
	next := (*string)(nil)
	if len(repos) > limit {
		last := repos[limit-1].ID
		next = &last
		repos = repos[:limit]
	}
	views := make([]repoView, len(repos))
	for i, repo := range repos {
		views[i] = repoView{ID: repo.ID, Name: repo.Name, Owner: repo.Owner, Head: repo.Head}
	}
	h.respond(w, r, http.StatusOK, repoListView{Repos: views, NextCursor: next})
}

// single returns the only value of a query parameter. present reports whether
// it appeared at all; ok is false when it was repeated.
func single(q url.Values, key string) (value string, present, ok bool) {
	values, present := q[key]
	if !present {
		return "", false, true
	}
	if len(values) != 1 {
		return "", true, false
	}
	return values[0], true, true
}

func (h *handler) createRepo(w http.ResponseWriter, r *http.Request, g auth.Grant, _ []string) {
	if !h.requireScope(w, r, g, auth.WriteScope) {
		return
	}
	if r.ContentLength > maxCreateBodyBytes {
		h.fail(w, r, payloadTooLarge())
		return
	}
	name, bad := parseCreateBody(http.MaxBytesReader(w, r.Body, maxCreateBodyBytes))
	if bad != nil {
		h.fail(w, r, bad)
		return
	}
	repo, err := h.store.CreateRepo(r.Context(), g.Username, name)
	switch {
	case errors.Is(err, repository.ErrInvalid):
		h.fail(w, r, invalidArgument("remote.error.invalid_repository_name", map[string]any{"field": "name"}))
	case errors.Is(err, repository.ErrExists):
		h.fail(w, r, &apiError{http.StatusConflict, codeRepoExists, "remote.error.repository_exists", nil})
	case err != nil:
		h.internalError(w, r, err)
	case repo.Owner != g.Username || !repository.ValidID(repo.ID):
		h.internalError(w, r, errInconsistentStore)
	default:
		w.Header().Set("Location", apiPrefix+"/repos/"+repo.ID)
		h.respond(w, r, http.StatusCreated, repoView{ID: repo.ID, Name: repo.Name, Owner: repo.Owner, Head: repo.Head})
	}
}

// parseCreateBody accepts exactly one JSON object of the form {"name": string}.
// Nothing from the body is echoed in errors; keys and values are client input.
func parseCreateBody(body io.Reader) (string, *apiError) {
	dec := json.NewDecoder(body)
	token, err := dec.Token()
	switch {
	case err == io.EOF:
		return "", invalidBody(map[string]any{"reason": "empty_body"})
	case err != nil:
		return "", bodyFailure(err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return "", invalidBody(map[string]any{"reason": "not_object"})
	}
	var name string
	seen := false
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return "", bodyFailure(err)
		}
		if key, _ := keyToken.(string); key != "name" {
			return "", invalidBody(map[string]any{"reason": "unexpected_field"})
		}
		if seen {
			return "", invalidBody(map[string]any{"field": "name", "reason": "duplicated"})
		}
		seen = true
		if err := dec.Decode(&name); err != nil {
			return "", bodyFailure(err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return "", bodyFailure(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", invalidBody(map[string]any{"reason": "trailing_data"})
	}
	if !seen {
		return "", invalidBody(map[string]any{"field": "name", "reason": "missing"})
	}
	if name == "" {
		return "", invalidBody(map[string]any{"field": "name", "reason": "empty"})
	}
	return name, nil
}

func bodyFailure(err error) *apiError {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return payloadTooLarge()
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return invalidBody(map[string]any{"field": "name", "reason": "wrong_type"})
	}
	return invalidBody(map[string]any{"reason": "malformed_json"})
}

func (h *handler) repoDetail(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	repo, ok := h.ownedRepo(w, r, g, segs[1])
	if !ok {
		return
	}
	h.respond(w, r, http.StatusOK, repoView{ID: repo.ID, Name: repo.Name, Owner: repo.Owner, Head: repo.Head})
}

func (h *handler) repoHead(w http.ResponseWriter, r *http.Request, g auth.Grant, segs []string) {
	repo, ok := h.ownedRepo(w, r, g, segs[1])
	if !ok {
		return
	}
	h.respond(w, r, http.StatusOK, headView{Head: repo.Head})
}

// ownedRepo loads one repository of the grant's owner. Unknown, malformed and
// foreign identifiers all answer the same 404 so nothing distinguishes them.
func (h *handler) ownedRepo(w http.ResponseWriter, r *http.Request, g auth.Grant, id string) (repository.Repo, bool) {
	if !h.requireScope(w, r, g, auth.ReadScope) {
		return repository.Repo{}, false
	}
	if !repository.ValidID(id) {
		h.fail(w, r, notFound("remote.error.repository_not_found"))
		return repository.Repo{}, false
	}
	repo, err := h.store.GetRepo(r.Context(), g.Username, id)
	switch {
	case errors.Is(err, repository.ErrNotFound):
		h.fail(w, r, notFound("remote.error.repository_not_found"))
	case err != nil:
		h.internalError(w, r, err)
	case repo.Owner != g.Username || repo.ID != id:
		h.fail(w, r, notFound("remote.error.repository_not_found"))
	default:
		return repo, true
	}
	return repository.Repo{}, false
}

// apiError is a refusal before rendering: key names the catalog message and
// details carry only values a program may act on. The response boundary
// translates the key into the language resolved for the request.
type apiError struct {
	status  int
	code    string
	key     string
	details map[string]any
}

type errorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details"`
}

func notFound(key string) *apiError {
	return &apiError{http.StatusNotFound, codeNotFound, key, nil}
}

func methodNotAllowed() *apiError {
	return &apiError{http.StatusMethodNotAllowed, codeMethodNotAllowed, "remote.error.method_not_allowed", nil}
}

func invalidArgument(key string, details map[string]any) *apiError {
	return &apiError{http.StatusBadRequest, codeInvalidArgument, key, details}
}

func invalidBody(details map[string]any) *apiError {
	return invalidArgument("remote.error.invalid_request_body", details)
}

func payloadTooLarge() *apiError {
	return payloadTooLargeAt(maxCreateBodyBytes)
}

// unauthorized refuses a token that is missing, malformed or unknown, and also
// one that was valid at authentication but failed the re-check made when the
// request is registered. The latter is refused exactly like the former: the
// language comes from the header and the service default alone, so a stored
// account preference is neither consulted nor revealed for it.
func (h *handler) unauthorized(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="rag"`)
	r = withAccountLanguage(r, "")
	h.fail(w, r, &apiError{http.StatusUnauthorized, codeUnauthorized, "remote.error.unauthorized", nil})
}

func (h *handler) internalError(w http.ResponseWriter, r *http.Request, cause error) {
	slog.Default().LogAttrs(r.Context(), slog.LevelError, "remote request failed", append([]slog.Attr{
		slog.String("route", routeLabel(r)), slog.String("code", codeInternal),
	}, failureAttrs(cause)...)...)
	h.fail(w, r, &apiError{http.StatusInternalServerError, codeInternal, "remote.error.internal", nil})
}

// failureAttrs describes a failure for the server log by facts fixed by the
// program's own types: a cause from a closed vocabulary, the operating
// system's errno when one is in the chain, the Go type of the innermost error
// (which says which layer failed) and the service's code for a typed
// refusal. The message is left out: it may hold paths, SQL or driver text,
// and nothing that reaches the log may depend on it.
func failureAttrs(cause error) []slog.Attr {
	attrs := []slog.Attr{slog.String("cause", causeClass(cause))}
	if cause == nil {
		return attrs
	}
	var errno syscall.Errno
	if errors.As(cause, &errno) {
		attrs = append(attrs, slog.Int("errno", int(errno)))
	}
	for inner := cause; ; inner = errors.Unwrap(inner) {
		if errors.Unwrap(inner) == nil {
			attrs = append(attrs, slog.String("type", reflect.TypeOf(inner).String()))
			break
		}
	}
	var typed *transaction.Error
	if errors.As(cause, &typed) {
		attrs = append(attrs, slog.String("code", typed.Code))
	}
	return attrs
}

func causeClass(err error) string {
	var errno syscall.Errno
	var network net.Error
	switch {
	case errors.Is(err, errInconsistentStore):
		return "inconsistent_store"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, fs.ErrNotExist):
		return "not_exist"
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case errors.Is(err, syscall.ENOSPC):
		return "no_space"
	case errors.Is(err, syscall.EIO):
		return "io_error"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &errno):
		return "system"
	}
	return "other"
}

func (h *handler) fail(w http.ResponseWriter, r *http.Request, e *apiError) {
	// 507 refuses capacity rather than reporting a transient server failure:
	// the identical request cannot succeed until the client acts.
	h.failRetry(w, r, e, e.status >= http.StatusInternalServerError && e.status != http.StatusInsufficientStorage)
}

// failRetry answers e with retryable decided by the caller, for the errors
// below 500 that repeating may still succeed. Every refusal of the remote
// API leaves through here, so this is where the message is rendered in the
// request's language; code, retryable and details are the same in every
// language, and headers the handler set earlier (a challenge, Allow,
// Content-Range) are kept.
func (h *handler) failRetry(w http.ResponseWriter, r *http.Request, e *apiError, retryable bool) {
	h.respond(w, r, e.status, errorBody{Code: e.code, Message: i18n.Text(i18n.FromContext(r.Context()), e.key), Retryable: retryable, Details: e.details})
}

// respond writes one JSON answer. Every JSON response, success or refusal,
// names the language resolved for the request and varies by the header that
// selected it; the raw object stream in history.go writes its own headers
// and carries none of this.
func (h *handler) respond(w http.ResponseWriter, r *http.Request, status int, body any) {
	route, _ := r.Context().Value(routeKey{}).(*requestRoute)
	var elapsed time.Duration
	if route != nil {
		elapsed = time.Since(route.started)
		if route.reset && r.Context().Err() == nil {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(responseWriteTimeout))
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	negotiated(w.Header(), i18n.FromContext(r.Context()))
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Default().LogAttrs(r.Context(), slog.LevelWarn, "failed to write remote response", append([]slog.Attr{
			slog.String("route", routeLabel(r)), slog.Int("status", status),
		}, failureAttrs(err)...)...)
	}
	slog.Default().LogAttrs(r.Context(), slog.LevelInfo, "remote request",
		slog.String("method", logMethod(r.Method)),
		slog.String("route", routeLabel(r)),
		slog.Int("status", status),
		slog.Int64("duration_ms", elapsed.Milliseconds()),
		slog.String("language", i18n.FromContext(r.Context())),
	)
}

func routeLabel(r *http.Request) string {
	route, _ := r.Context().Value(routeKey{}).(*requestRoute)
	if route == nil {
		return "unmatched"
	}
	return route.name
}

// logMethod keeps arbitrary client-supplied method names out of the log.
func logMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "unknown"
}
