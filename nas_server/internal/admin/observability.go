package admin

import (
	"context"
	"time"

	"rag.local/nas/pkg/adminapi"
)

type AuditStore interface {
	RecordAudit(context.Context, adminapi.AuditEntry) error
}

// Observe is wired once at startup, before any listeners open.
func (s *Service) Observe(a AuditStore, status func() adminapi.Status) {
	s.auditStore = a
	s.runtimeStatus = status
}
func (s *Service) recordOutcome(ctx context.Context, c Caller, action, target, outcome string) {
	if s.auditStore == nil {
		return
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.auditStore.RecordAudit(write, adminapi.AuditEntry{UID: c.UID, GID: c.GID, Action: action, Target: target, Outcome: outcome}); err != nil {
		s.logger.ErrorContext(ctx, "management audit persistence failed", "action", action)
	}
}
