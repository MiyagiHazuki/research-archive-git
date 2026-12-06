package adminsocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

// maxOperationRequest bounds an /operations request body.
const maxOperationRequest = 4096

// operationFields are the JSON keys of adminapi.OperationRequest.
var operationFields = map[string]bool{
	"user": true, "repo": true, "session": true, "state": true,
	"limit_bytes": true, "max_objects": true, "dry_run": true, "confirm": true,
}

// Operations is the part of the Service that performs management operations.
// It is looked up per request rather than added to Service, so a Service
// without it answers explicitly rather than with an empty result.
type Operations interface {
	Operate(ctx context.Context, c admin.Caller, action string, req adminapi.OperationRequest) (any, error)
}

var _ Operations = (*admin.Service)(nil)

// handleOperation enforces the transport only: one bounded JSON object with
// known, unduplicated keys. The action and every field are validated by the
// service, which also authorizes the caller.
func (s *Server) handleOperation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.methodNotAllowed(w, r, http.MethodPost)
		return
	}
	c, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	ops, supported := s.svc.(Operations)
	if !supported {
		s.writeError(w, r, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "operations_unavailable"})
		return
	}
	var req adminapi.OperationRequest
	if decodeStrict(http.MaxBytesReader(w, r.Body, maxOperationRequest), operationFields, &req) != nil {
		s.writeError(w, r, &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.operation_request"})
		return
	}
	data, err := ops.Operate(r.Context(), c, r.PathValue("action"), req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, adminapi.Envelope[any]{OK: true, Data: &data})
}

// decodeStrict reads exactly one JSON object and decodes it strictly. The
// first pass walks the keys, so null, a repeated key (a second selector or
// confirm would otherwise silently win) and an unknown key are all refused;
// the second pass gives the fields their types.
func decodeStrict(body io.Reader, fields map[string]bool, req any) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return errors.New("not a JSON object")
	}
	seen := make(map[string]bool, len(fields))
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		if !fields[name] || seen[name] {
			return fmt.Errorf("unexpected or repeated field %q", name)
		}
		seen[name] = true
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if bytes.Equal(value, []byte("null")) {
			return errors.New("field cannot be null")
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("data after the object")
	}
	dec = json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(req)
}
