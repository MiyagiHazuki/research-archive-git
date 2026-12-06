package adminsocket

import (
	"context"
	"net/http"
	"strings"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

func (s *Server) withAdmission(next http.Handler) http.Handler {
	if s.cfg.Admission == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Maintenance controls its own admission after checking caller privileges.
		if r.URL.Path == adminapi.StatusPath || strings.HasPrefix(r.URL.Path, adminapi.MaintenancePath) {
			next.ServeHTTP(w, r)
			return
		}
		ctx, leave, ok := s.cfg.Admission.Enter(r.Context(), false)
		if !ok {
			s.writeError(w, r, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "exclusive_in_progress"})
			return
		}
		defer leave()
		rc := http.NewResponseController(w)
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { defer close(done); _ = rc.SetReadDeadline(time.Now()); _ = rc.SetWriteDeadline(time.Now()) })
		defer func() {
			if !stop() {
				<-done
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
