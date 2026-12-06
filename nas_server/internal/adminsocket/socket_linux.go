//go:build linux

package adminsocket

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"rag.local/nas/internal/admin"
)

const (
	soPeerGroups      = 59        // SO_PEERGROUPS (Linux 4.13+); absent from package syscall
	maxUnixSocketPath = 107       // sun_path minus its terminating NUL
	maxPeerGroupBytes = 65536 * 4 // NGROUPS_MAX group IDs
	socketMode        = 0o660
)

// socketIdent is the inode of the socket file ragd created.
type socketIdent struct{ dev, ino uint64 }

// listen creates the socket with no access window and no clobbering, and
// returns a cleanup that removes the file only while it is still ours.
func (s *Server) listen() (net.Listener, func(), error) {
	if err := s.checkPath(); err != nil {
		return nil, nil, err
	}
	// bind() applies the process umask, so force a private socket: nobody can
	// connect until the admin group is granted below.
	prev := syscall.Umask(0o077)
	ln, err := net.Listen("unix", s.path)
	syscall.Umask(prev)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return nil, nil, fmt.Errorf("socket path %s already exists; refusing to replace it", s.path)
		}
		return nil, nil, fmt.Errorf("listen on %s: %w", s.path, err)
	}
	uln := ln.(*net.UnixListener)
	uln.SetUnlinkOnClose(false) // Go unlinks by name; we unlink by inode instead.
	ident, err := identifySocket(s.path)
	if err != nil {
		uln.Close()
		os.Remove(s.path) // created moments ago inside a trusted directory
		return nil, nil, err
	}
	if err := s.secureSocket(ident); err != nil {
		uln.Close()
		s.removeSocket(ident)
		return nil, nil, err
	}
	return ln, func() { s.removeSocket(ident) }, nil
}

// checkPath rejects a path that exists and a directory that untrusted users
// could write to.
func (s *Server) checkPath() error {
	if len(s.path) > maxUnixSocketPath {
		return fmt.Errorf("socket path %s is longer than %d bytes", s.path, maxUnixSocketPath)
	}
	if _, err := os.Lstat(s.path); err == nil {
		return fmt.Errorf("socket path %s already exists; refusing to replace it", s.path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Every level from the directory up to / must be a real directory owned by
	// root or the daemon user, not writable by group/others unless sticky.
	for p := filepath.Dir(s.path); ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("socket directory: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory (symbolic links are not accepted)", p)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 0 && int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("%s is owned by uid %d; root or uid %d required", p, st.Uid, os.Geteuid())
		}
		if fi.Mode().Perm()&0o022 != 0 && fi.Mode()&os.ModeSticky == 0 {
			return fmt.Errorf("%s is writable by group or others (mode %o)", p, fi.Mode().Perm())
		}
		if p == "/" {
			return nil
		}
	}
}

// secureSocket hands the socket to the admin group with mode 0660 and
// verifies the result before any connection is served.
func (s *Server) secureSocket(ident socketIdent) error {
	if err := os.Lchown(s.path, -1, int(s.cfg.AdminGID)); err != nil {
		return fmt.Errorf("chown %s to gid %d: %w (the daemon user must belong to that group)", s.path, s.cfg.AdminGID, err)
	}
	if err := os.Chmod(s.path, socketMode); err != nil {
		return fmt.Errorf("chmod %s: %w", s.path, err)
	}
	fi, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	if uint64(st.Dev) != ident.dev || st.Ino != ident.ino {
		return fmt.Errorf("%s was replaced during setup", s.path)
	}
	if fi.Mode().Perm() != socketMode || st.Gid != s.cfg.AdminGID {
		return fmt.Errorf("%s has mode %o gid %d after setup; want %o gid %d", s.path, fi.Mode().Perm(), st.Gid, socketMode, s.cfg.AdminGID)
	}
	return nil
}

func identifySocket(path string) (socketIdent, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return socketIdent{}, err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return socketIdent{}, fmt.Errorf("%s is not a socket", path)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return socketIdent{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// removeSocket unlinks the socket only if the path still holds the inode
// ragd created; anything else is left alone.
func (s *Server) removeSocket(ident socketIdent) {
	cur, err := identifySocket(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil || cur != ident {
		s.logger.Warn("socket path no longer holds the socket ragd created; leaving it", "path", s.path)
		return
	}
	if err := os.Remove(s.path); err != nil {
		s.logger.Warn("failed to remove admin socket", "path", s.path, "error", err)
	}
}

// peerCaller reads the caller's identity from the kernel: SO_PEERCRED for the
// effective IDs and SO_PEERGROUPS for supplementary groups. If the groups
// cannot be read, only the effective GID is checked and this is logged once.
func (s *Server) peerCaller(conn net.Conn) (admin.Caller, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return admin.Caller{}, errors.New("not a Unix connection")
	}
	rc, err := uc.SyscallConn()
	if err != nil {
		return admin.Caller{}, err
	}
	var c admin.Caller
	var credErr, groupsErr error
	if err := rc.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err != nil {
			credErr = err
			return
		}
		c = admin.Caller{UID: cred.Uid, GID: cred.Gid, PID: cred.Pid}
		c.Groups, groupsErr = peerGroups(fd)
	}); err != nil {
		return admin.Caller{}, err
	}
	if credErr != nil {
		return admin.Caller{}, fmt.Errorf("SO_PEERCRED: %w", credErr)
	}
	if groupsErr != nil {
		s.groupsWarn.Do(func() {
			s.logger.Warn("supplementary peer groups unavailable; authorizing by effective GID only", "error", groupsErr)
		})
	}
	return c, nil
}

// peerGroups returns the peer's supplementary group IDs as the kernel
// recorded them for the connection. On ERANGE the kernel reports the needed
// size in n.
func peerGroups(fd uintptr) ([]uint32, error) {
	buf := make([]byte, 1024) // 256 groups; grown only if the kernel asks
	for {
		n, err := getsockoptPeerGroups(fd, buf)
		if err == syscall.ERANGE && int(n) > len(buf) && n <= maxPeerGroupBytes {
			buf = make([]byte, n)
			continue
		}
		if err != nil {
			return nil, err
		}
		gids := make([]uint32, n/4)
		for i := range gids {
			gids[i] = binary.NativeEndian.Uint32(buf[4*i:])
		}
		return gids, nil
	}
}

func getsockoptPeerGroups(fd uintptr, buf []byte) (uint32, error) {
	n := uint32(len(buf))
	_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.SOL_SOCKET, soPeerGroups,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)), 0)
	if errno != 0 {
		return n, errno
	}
	return n, nil
}
