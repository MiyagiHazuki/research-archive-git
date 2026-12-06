// Package adminsocket is the transport for ragd's local management interface:
// a Unix domain socket reachable only through the filesystem, carrying HTTP
// with the JSON envelope described by pkg/adminapi. It owns socket creation,
// ownership, permissions, caller identification and the HTTP server; every
// business decision is delegated to the injected Service.
//
// Runtime requirements, all enforced at startup and never repaired:
//
//   - Linux only.
//   - The socket directory must already exist, be a real directory path with
//     no symbolic links, be owned by root or by the daemon's user, and not be
//     writable by group or others unless it carries the sticky bit (a
//     mktemp -d directory under /tmp qualifies; a shared world-writable
//     directory does not).
//   - Nothing may exist at the socket path; ragd never replaces a file.
//   - The daemon user must be a member of the admin group, unless the socket
//     already gets that group from a setgid directory.
package adminsocket

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/pkg/adminapi"
)

// DefaultAdminGroup is the group looked up when --admin-gid is not given.
const DefaultAdminGroup = "rag-admin"

// ErrUnsupportedPlatform is returned where the kernel cannot provide the
// required socket features; ragd refuses to serve rather than weaken them.
var ErrUnsupportedPlatform = errors.New("admin socket requires Linux with SO_PEERCRED and SO_PEERGROUPS")

// Service is the admin business layer reached through the socket.
// *admin.Service implements it; cmd/ragd injects it.
type Service interface {
	Status(ctx context.Context, c admin.Caller) (adminapi.Status, error)
	CreateUser(context.Context, admin.Caller, adminapi.CreateUserRequest) (adminapi.User, error)
	ListUsers(context.Context, admin.Caller) ([]adminapi.User, error)
	InspectUser(context.Context, admin.Caller, string) (adminapi.User, error)
	IssueToken(context.Context, admin.Caller, string, adminapi.IssueTokenRequest) (adminapi.IssuedToken, error)
	ListTokens(context.Context, admin.Caller, string) ([]adminapi.TokenInfo, error)
	RevokeToken(context.Context, admin.Caller, string) (adminapi.TokenInfo, error)
}

// Config configures a Server.
type Config struct {
	Admission  *admin.Admission // nil for standalone management servers
	SocketPath string           // filesystem path of the Unix socket
	AdminGID   uint32           // group that owns the socket and may call admin operations
	Logger     *slog.Logger
}

// Timeouts bound every connection and the shutdown so a stuck caller can
// never pin the daemon.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 10 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 10 * time.Second
	maxHeaderBytes    = 16 << 10
)

// ResolveAdminGID interprets the --admin-gid value: empty looks up
// DefaultAdminGroup, otherwise it must be a decimal GID. A missing or
// malformed value is an error, so ragd fails closed.
func ResolveAdminGID(spec string) (uint32, error) {
	if spec == "" {
		g, err := user.LookupGroup(DefaultAdminGroup)
		if err != nil {
			return 0, fmt.Errorf("admin group %q not found; create it or pass --admin-gid: %w", DefaultAdminGroup, err)
		}
		spec = g.Gid
	}
	v, err := strconv.ParseUint(spec, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("admin gid %q is not a decimal group id: %w", spec, err)
	}
	return uint32(v), nil
}

// Server serves one admin socket until its context is cancelled.
type Server struct {
	cfg        Config
	svc        Service
	path       string // absolute socket path
	logger     *slog.Logger
	http       *http.Server
	groupsWarn sync.Once
}

func New(cfg Config, svc Service) (*Server, error) {
	if cfg.SocketPath == "" {
		return nil, errors.New("socket path must not be empty")
	}
	if svc == nil {
		return nil, errors.New("service must not be nil")
	}
	path, err := filepath.Abs(cfg.SocketPath)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{cfg: cfg, svc: svc, path: path, logger: logger}
	s.http = &http.Server{
		Handler:           s.withLanguage(s.withAdmission(s.routes())),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ConnContext:       s.connContext,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
	return s, nil
}

// Path is the absolute socket path the server will listen on.
func (s *Server) Path() string { return s.path }

// Run listens and serves until ctx is cancelled or Serve fails, then removes
// the socket file it created. It returns nil after a clean shutdown.
func (s *Server) Run(ctx context.Context) error {
	ln, cleanup, err := s.listen()
	if err != nil {
		return err
	}
	defer cleanup()
	s.http.BaseContext = func(net.Listener) context.Context { return ctx }

	serveErr := make(chan error, 1)
	go func() { serveErr <- s.http.Serve(ln) }()
	s.logger.InfoContext(ctx, "admin socket listening",
		"path", s.path, "uid", os.Geteuid(), "gid", s.cfg.AdminGID, "mode", "0660")

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	s.logger.Info("shutting down admin socket", "reason", ctx.Err().Error())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := s.http.Shutdown(shutdownCtx); err != nil {
		s.http.Close()
		<-serveErr
		return fmt.Errorf("forced shutdown after %s: %w", shutdownTimeout, err)
	}
	<-serveErr
	return nil
}
