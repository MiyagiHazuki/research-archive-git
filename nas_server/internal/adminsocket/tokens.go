package adminsocket

import (
	"encoding/json"
	"io"
	"net/http"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

func (s *Server) handleUserTokens(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	switch r.Method {
	case http.MethodPost:
		var req adminapi.IssueTokenRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
			s.writeError(w, r, &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.token_issue"})
			return
		}
		issued, err := s.svc.IssueToken(r.Context(), c, name, req)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		s.respond(w, r, http.StatusCreated, adminapi.Envelope[adminapi.IssuedToken]{OK: true, Data: &issued})
	case http.MethodGet:
		list, err := s.svc.ListTokens(r.Context(), c, name)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.respond(w, r, http.StatusOK, adminapi.Envelope[[]adminapi.TokenInfo]{OK: true, Data: &list})
	default:
		s.methodNotAllowed(w, r, "GET, POST")
	}
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		s.methodNotAllowed(w, r, http.MethodDelete)
		return
	}
	c, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	info, err := s.svc.RevokeToken(r.Context(), c, r.PathValue("id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, adminapi.Envelope[adminapi.TokenInfo]{OK: true, Data: &info})
}
