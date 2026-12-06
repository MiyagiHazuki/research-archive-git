// Package admin holds the server-side administrative operations that ragd
// exposes through its local management socket. It is business logic only: it
// never imports the socket transport or the CLI, and nothing here takes an
// HTTP request or a command line.
package admin

import (
	"context"
	"log/slog"
	"time"

	"rag.local/nas/internal/auth"
	"rag.local/nas/pkg/adminapi"
)

// Caller is the identity of the local process at the other end of the admin
// socket, as reported by the kernel for the connection. It is never built
// from request content.
type Caller struct {
	UID    uint32   // effective user ID (SO_PEERCRED)
	GID    uint32   // effective group ID (SO_PEERCRED)
	Groups []uint32 // supplementary group IDs (SO_PEERGROUPS)
	PID    int32    // process ID (SO_PEERCRED)
}

// Action names recorded in the audit log.
const ActionStatus = "status"

// Protocol error codes returned by this package.
const CodePermissionDenied = "permission_denied"

// Options configures a Service.
type Options struct {
	Users  UserStore
	Tokens *auth.Tokens
	// Operations performs the management operations behind
	// /operations/{action}. nil means ragd was started without that
	// backend; every operation then fails explicitly.
	Operations Operations
	// Maintenance performs the maintenance actions behind
	// /maintenance/{action}. nil means ragd was started without that
	// backend; every action then fails explicitly.
	Maintenance Maintenance
	// AdminGID is the group whose members may perform admin operations,
	// through either their effective GID or a supplementary group.
	AdminGID uint32
	// Logger receives the audit log; nil means slog.Default().
	Logger *slog.Logger
}

// Service performs admin operations for callers that reached the daemon
// through the management socket. The daemon's uptime is measured from the
// moment NewService runs.
type Service struct {
	users         UserStore
	tokens        *auth.Tokens
	ops           Operations
	maint         Maintenance
	adminGID      uint32
	started       time.Time
	logger        *slog.Logger
	auditStore    AuditStore
	runtimeStatus func() adminapi.Status
}

func NewService(opts Options) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{adminGID: opts.AdminGID, started: time.Now(), logger: logger, users: opts.Users, tokens: opts.Tokens, ops: opts.Operations, maint: opts.Maintenance}
}

// Status reports for how many whole seconds the daemon has been running.
func (s *Service) Status(ctx context.Context, c Caller) (adminapi.Status, error) {
	if err := s.authorize(ctx, c, ActionStatus); err != nil {
		return adminapi.Status{}, err
	}
	var value adminapi.Status
	if s.runtimeStatus != nil {
		value = s.runtimeStatus()
	}
	value.UptimeSeconds = int64(time.Since(s.started) / time.Second)
	s.recordOutcome(ctx, c, ActionStatus, "*", "success")
	return value, nil
}

// authorize admits members of the admin group and records every decision.
// There is no exception for root: root is admitted only through its groups.
func (s *Service) authorize(ctx context.Context, c Caller, action string) error {
	member := c.GID == s.adminGID
	for _, g := range c.Groups {
		if g == s.adminGID {
			member = true
			break
		}
	}
	if member {
		s.audit(ctx, slog.LevelInfo, c, action, "allowed", "")
		return nil
	}
	const reason = "caller is not in the admin group"
	s.audit(ctx, slog.LevelWarn, c, action, "denied", reason)
	s.recordOutcome(ctx, c, action, "(unknown)", "denied")
	return &Error{Code: CodePermissionDenied, Key: "permission_denied"}
}

func (s *Service) audit(ctx context.Context, level slog.Level, c Caller, action, outcome, reason string) {
	attrs := []slog.Attr{
		slog.String("action", action),
		slog.Uint64("uid", uint64(c.UID)),
		slog.Uint64("gid", uint64(c.GID)),
		slog.Int64("pid", int64(c.PID)),
		slog.String("outcome", outcome),
	}
	if reason != "" {
		attrs = append(attrs, slog.String("reason", reason))
	}
	s.logger.LogAttrs(ctx, level, "admin call", attrs...)
}
