//go:build !linux

package adminsocket

import (
	"net"

	"rag.local/nas/internal/admin"
)

func (s *Server) listen() (net.Listener, func(), error) {
	return nil, nil, ErrUnsupportedPlatform
}

func (s *Server) peerCaller(net.Conn) (admin.Caller, error) {
	return admin.Caller{}, ErrUnsupportedPlatform
}
