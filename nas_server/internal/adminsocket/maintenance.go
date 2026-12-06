package adminsocket

import (
	"context"
	"net/http"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

// maxMaintenanceRequest bounds a /maintenance request body.
const maxMaintenanceRequest = 4096

// maintenanceFields are the JSON keys of adminapi.MaintenanceRequest.
var maintenanceFields = map[string]bool{
	"user": true, "job": true, "state": true, "since": true, "action": true,
	"limit": true, "deep": true, "dry_run": true, "confirm": true,
	"backup": true, "dest": true, "after": true,
}

// scanActions are the synchronous maintenance actions that may wait on a
// disk scan for longer than the server's write timeout: doctor, the quick
// verify, the gc.run and reconcile previews and the backup.verify and
// backup.restore previews, which read the whole image to verify it. Their
// confirmed variants return once a job is accepted and fit the timeout.
var scanActions = map[string]bool{"doctor": true, "verify": true, "gc.run": true, "reconcile": true, "backup.verify": true, "backup.restore": true}

// Maintenance is the part of the Service that performs maintenance actions.
// Like Operations it is looked up per request, so a Service without it
// answers explicitly rather than with an empty result.
type Maintenance interface {
	Maintain(ctx context.Context, c admin.Caller, action string, req adminapi.MaintenanceRequest) (any, error)
}

var _ Maintenance = (*admin.Service)(nil)

// handleMaintenance enforces the transport only: one bounded JSON object with
// known, unduplicated keys. The action and every field are validated by the
// service, which also authorizes the caller.
func (s *Server) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.methodNotAllowed(w, r, http.MethodPost)
		return
	}
	c, ok := s.requestCaller(w, r)
	if !ok {
		return
	}
	m, supported := s.svc.(Maintenance)
	if !supported {
		s.writeError(w, r, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "maintenance_unavailable"})
		return
	}
	var req adminapi.MaintenanceRequest
	if decodeStrict(http.MaxBytesReader(w, r.Body, maxMaintenanceRequest), maintenanceFields, &req) != nil {
		s.writeError(w, r, &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.maintenance_request"})
		return
	}
	action := r.PathValue("action")
	rc := http.NewResponseController(w)
	if scanActions[action] {
		// A scan of a large volume can outlast the write timeout. Only this
		// identity-checked local connection waits without a write deadline,
		// and only while the work runs: the bounded deadline is reapplied
		// before the response, so a slow reader still cannot pin the daemon.
		_ = rc.SetWriteDeadline(time.Time{})
	}
	data, err := m.Maintain(r.Context(), c, action, req)
	if scanActions[action] {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.respond(w, r, http.StatusOK, adminapi.Envelope[any]{OK: true, Data: &data})
}
