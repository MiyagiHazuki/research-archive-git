package adminsocket

import (
	"encoding/json"
	"io"
	"net/http"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

// The peer identity always comes from the accepted Unix connection.
func (s *Server) requestCaller(w http.ResponseWriter, r *http.Request) (admin.Caller, bool) {
	v, ok := r.Context().Value(callerKey{}).(callerValue)
	if !ok || v.err != nil {
		s.writeError(w, r, callerUnavailable())
		return admin.Caller{}, false
	}
	return v.caller, true
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		users, err := s.svc.ListUsers(r.Context(), caller)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.respond(w, r, http.StatusOK, adminapi.Envelope[[]adminapi.User]{OK: true, Data: &users})
	case http.MethodPost:
		body := http.MaxBytesReader(w, r.Body, 4096)
		dec := json.NewDecoder(body)
		dec.DisallowUnknownFields()
		var input adminapi.CreateUserRequest
		if err := dec.Decode(&input); err != nil || dec.Decode(new(any)) != io.EOF {
			s.writeError(w, r, &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.user_request"})
			return
		}
		user, err := s.svc.CreateUser(r.Context(), caller, input)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.respond(w, r, http.StatusCreated, adminapi.Envelope[adminapi.User]{OK: true, Data: &user})
	default:
		s.methodNotAllowed(w, r, "GET, POST")
	}
}

func (s *Server) handleInspectUser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.methodNotAllowed(w, r, http.MethodGet)
		return
	}
	caller, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	user, err := s.svc.InspectUser(r.Context(), caller, r.PathValue("name"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, adminapi.Envelope[adminapi.User]{OK: true, Data: &user})
}
