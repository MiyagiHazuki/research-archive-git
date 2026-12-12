package httpapi

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// TLSConfig is all-or-none. With an empty configuration the daemon only serves its Unix socket.
type TLSConfig struct{ Address, CertFile, KeyFile string }

// Listener and request limits cover different resources: HTTP/2 may multiplex many requests on one connection.
const maxConnections = 64
const concurrentRequests = 16

// Ordinary requests and the actual write of a completed snapshot response
// share this bound. Slow readers cannot hold a snapshot slot indefinitely.
const responseWriteTimeout = 2 * time.Minute

// Transport for interrupting one canceled HTTP/1 request. Its TLS close
// notification can otherwise block again on an already full send buffer.
type transportKey struct{}

func withTransport(ctx context.Context, c net.Conn) context.Context {
	if encrypted, ok := c.(*tls.Conn); ok {
		c = encrypted.NetConn()
	}
	return context.WithValue(ctx, transportKey{}, c)
}

// Stop the raw HTTP/1 socket, bypassing TLS close_notify. HTTP/2 shares its
// connection between independent streams; expire only the interrupted stream.
func interruptIO(r *http.Request, rc *http.ResponseController, read, write bool) {
	if r.ProtoMajor == 1 {
		if c, ok := r.Context().Value(transportKey{}).(net.Conn); ok {
			_ = c.Close()
			return
		}
	}
	now := time.Now()
	if read {
		_ = rc.SetReadDeadline(now)
	}
	if write {
		_ = rc.SetWriteDeadline(now)
	}
}

type HTTPS struct {
	ln     *boundedListener
	server *http.Server
}

func Listen(cfg TLSConfig, h http.Handler) (*HTTPS, error) {
	if cfg == (TLSConfig{}) {
		return nil, nil
	}
	if cfg.Address == "" || cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, errors.New("HTTPS requires --https-listen, --tls-cert and --tls-key together")
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load HTTPS certificate/key: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("listen for HTTPS: %w", err)
	}
	slots := make(chan struct{}, concurrentRequests)
	bounded := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
			h.ServeHTTP(w, r)
		default:
			preauthError(w, r, "busy", "remote.error.concurrent_limit")
		}
	})
	srv := &http.Server{
		ConnContext: withTransport, Handler: bounded, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute,
		WriteTimeout: responseWriteTimeout, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		// net/http's diagnostic strings can contain unauthenticated network input.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	boundHTTP2(srv)
	return &HTTPS{ln: &boundedListener{Listener: ln, slots: make(chan struct{}, maxConnections), done: make(chan struct{})}, server: srv}, nil
}

// Addr is the bound endpoint, including the selected port when started with :0.
func (s *HTTPS) Addr() net.Addr { return s.ln.Addr() }

// Counts reports actual live connections after Accept returns, not the slot
// temporarily reserved by an Accept call waiting for its next connection.
func (s *HTTPS) Counts() (open, connectionLimit, requestLimit int) {
	if s == nil {
		return 0, 0, 0
	}
	return int(s.ln.open.Load()), maxConnections, concurrentRequests
}

func (s *HTTPS) Run(ctx context.Context) error {
	defer s.ln.Close()
	s.server.BaseContext = func(net.Listener) context.Context { return ctx }
	finished := make(chan error, 1)
	go func() { finished <- s.server.ServeTLS(s.ln, "", "") }()
	slog.Info("https listening", "address", s.Addr().String())
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := s.server.Shutdown(shutdown)
	if err != nil {
		s.server.Close()
	}
	serveErr := <-finished
	if err != nil {
		return err
	}
	if !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

type boundedListener struct {
	net.Listener
	slots     chan struct{}
	done      chan struct{}
	open      atomic.Int64
	closeOnce sync.Once
	closeErr  error
}

func (l *boundedListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case l.slots <- struct{}{}:
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	l.open.Add(1)
	return &countedConn{Conn: c, release: func() { l.open.Add(-1); <-l.slots }}, nil
}
func (l *boundedListener) Close() error {
	l.closeOnce.Do(func() { close(l.done); l.closeErr = l.Listener.Close() })
	return l.closeErr
}

type countedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *countedConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }
