package adminsocket

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"

	"rag.local/nas/internal/admin"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/pkg/adminapi"
)

// Transport-level error codes; business codes live in package admin.
const (
	codeNotFound         = "not_found"
	codeMethodNotAllowed = "method_not_allowed"
	codeInternal         = "internal_error"
)

// methodKeys names the message of a 405 by the Allow header it carries.
var methodKeys = map[string]string{
	http.MethodGet:                          "method.get",
	http.MethodPost:                         "method.post",
	http.MethodDelete:                       "method.delete",
	http.MethodGet + ", " + http.MethodPost: "method.get_or_post",
}

// methodNotAllowed answers 405 with Allow set; its message is the catalog
// wording for those methods.
func (s *Server) methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	s.writeError(w, r, &admin.Error{Code: codeMethodNotAllowed, Key: methodKeys[allow]})
}

type callerKey struct{}

// callerValue carries the kernel-reported peer identity on the request context.
type callerValue struct {
	caller admin.Caller
	err    error
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(adminapi.StatusPath, s.handleStatus)
	mux.HandleFunc(adminapi.UsersPath, s.handleUsers)
	mux.HandleFunc(adminapi.UsersPath+"/{name}", s.handleInspectUser)
	mux.HandleFunc(adminapi.OperationPath+"{action}", s.handleOperation)
	mux.HandleFunc(adminapi.MaintenancePath+"{action}", s.handleMaintenance)
	mux.HandleFunc("/users/{name}/tokens", s.handleUserTokens)
	mux.HandleFunc("/tokens/{id}", s.handleRevokeToken)
	mux.HandleFunc("/", s.handleNotFound)
	return mux
}

func (s *Server) connContext(ctx context.Context, conn net.Conn) context.Context {
	c, err := s.peerCaller(conn)
	return context.WithValue(ctx, callerKey{}, callerValue{caller: c, err: err})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.methodNotAllowed(w, r, http.MethodGet)
		return
	}
	v, identified := r.Context().Value(callerKey{}).(callerValue)
	if !identified || v.err != nil {
		s.writeError(w, r, callerUnavailable())
		return
	}
	st, err := s.svc.Status(r.Context(), v.caller)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, adminapi.Response{OK: true, Data: &st})
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, &admin.Error{Code: codeNotFound, Key: "unknown_path"})
}

// callerUnavailable refuses a request whose peer identity the kernel did not
// provide; no business code runs for it.
func callerUnavailable() *admin.Error {
	return &admin.Error{Code: admin.CodePermissionDenied, Key: "caller_unavailable"}
}

// writeError maps an admin operation failure to a status code and envelope.
// Permission failures are 403; anything unclassified is logged and becomes
// an opaque 500 so internals never leak to the caller. The message is the
// failure's catalog text in the request's language. The details behind a
// refusal are the backend's structured facts, never request content, and the
// same in every language.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *admin.Error
	if !errors.As(err, &ae) {
		s.logger.ErrorContext(r.Context(), "admin operation failed", "code", codeInternal)
		ae = &admin.Error{Code: codeInternal, Key: "internal"}
	}
	status := http.StatusInternalServerError
	switch ae.Code {
	case admin.CodePermissionDenied:
		status = http.StatusForbidden
	case codeNotFound, admin.CodeUserNotFound, admin.CodeTokenNotFound, admin.CodeUnknownAction:
		status = http.StatusNotFound
	case admin.CodeInvalidArgument:
		status = http.StatusBadRequest
	case admin.CodeUserExists, admin.CodeConflict, admin.CodeQuotaInUse, admin.CodeBusy:
		status = http.StatusConflict
	case codeMethodNotAllowed:
		status = http.StatusMethodNotAllowed
	case admin.CodeServiceUnavailable:
		status = http.StatusServiceUnavailable
	}
	var de *admin.DetailError
	var details map[string]any
	if errors.As(err, &de) {
		details = de.Details
		if _, err := json.Marshal(details); err != nil {
			details = nil // the envelope must stay encodable
		}
	}
	lang := i18n.FromContext(r.Context())
	s.respond(w, r, status, adminapi.Response{Error: &adminapi.Error{Code: ae.Code, Message: ae.Text(lang), Details: details}})
}

// withLanguage fixes the language of one request's messages from its
// Accept-Language header before admission, so a refusal before the route
// and the route's own reply address the same reader. Only a catalog
// identifier reaches the context; the header is neither stored nor logged.
func (s *Server) withLanguage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lang := i18n.HeaderLanguage(r.Header.Values("Accept-Language"), "")
		next.ServeHTTP(w, r.WithContext(i18n.WithLanguage(r.Context(), lang)))
	})
}

// Only record method labels defined by the management API. Other method names
// are arbitrary client input and may contain confidential data.
func auditMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodDelete:
		return method
	default:
		return "unknown"
	}
}

// respond writes one JSON envelope. Every reply is negotiated: its message,
// and the prose a report carries, are in the request's language, so the
// reply says so. Vary is added to, never replaced.
func (s *Server) respond(w http.ResponseWriter, r *http.Request, status int, resp any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Language", i18n.FromContext(r.Context()))
	w.Header().Add("Vary", "Accept-Language")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.logger.WarnContext(r.Context(), "failed to write admin response")
	}
	v, _ := r.Context().Value(callerKey{}).(callerValue)
	attrs := []slog.Attr{
		slog.String("method", auditMethod(r.Method)),
		slog.String("route", r.Pattern),
		slog.Int("status", status),
		slog.Uint64("uid", uint64(v.caller.UID)),
		slog.Uint64("gid", uint64(v.caller.GID)),
	}
	if v.err != nil {
		attrs = append(attrs, slog.String("peer_error", "identity_unavailable"))
	}
	s.logger.LogAttrs(r.Context(), slog.LevelInfo, "admin request", attrs...)
}
