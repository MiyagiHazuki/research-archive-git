package worktree

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"rag.local/nas/pkg/objectfmt"
)

// O_PATH (missing from syscall on amd64) pins even an unreadable object
// without invoking a device driver or waiting for the other end of a FIFO.
const pinFlags = 0x200000 | syscall.O_CLOEXEC | syscall.O_NOFOLLOW

type node struct {
	*os.File
	info  fs.FileInfo
	mount string
}

func validName(name string) bool {
	return len(name) > 0 && len(name) <= objectfmt.MaxNameBytes && utf8.ValidString(name) &&
		name != "." && name != ".." && !strings.ContainsAny(name, "\x00/\\")
}

func openError(err error) error {
	switch err {
	case syscall.ELOOP, syscall.ENOTDIR, syscall.EINVAL:
		return fmt.Errorf("%w: %w", ErrUnsafe, err)
	case syscall.ENOENT, syscall.ESTALE:
		return fmt.Errorf("%w: %w", ErrChanged, err)
	}
	return err
}

// Resolve the root itself one component at a time: O_NOFOLLOW on a single
// open of the full path would still follow links in its ancestors.
func openRoot(root string) (*node, error) {
	if root == "" {
		return nil, ErrUnsafe
	}
	start := "."
	if strings.HasPrefix(root, "/") {
		start = "/"
	}
	fd, err := syscall.Open(start, pinFlags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, openError(err)
	}
	for _, part := range strings.Split(root, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			syscall.Close(fd)
			return nil, ErrUnsafe
		}
		next, err := syscall.Openat(fd, part, pinFlags|syscall.O_DIRECTORY, 0)
		syscall.Close(fd)
		if err != nil {
			return nil, openError(err)
		}
		fd = next
	}
	return openPinned(fd, root, "")
}

func (dir *node) child(name string) (*node, error) {
	if !validName(name) {
		return nil, ErrUnsafe
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, pinFlags, 0)
	if err != nil {
		return nil, openError(err)
	}
	return openPinned(fd, name, dir.mount)
}

// Linux mount IDs also distinguish bind mounts on the same device. Require
// procfs rather than silently losing this check if fdinfo is unavailable.
func mountID(fd string) (string, error) {
	f, err := os.Open("/proc/self/fdinfo/" + fd)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// Only the common fdinfo header is needed, never per-device details.
	header, err := io.ReadAll(io.LimitReader(f, 512))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(header), "\n") {
		if id, ok := strings.CutPrefix(line, "mnt_id:"); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id), nil
		}
	}
	return "", fmt.Errorf("missing mnt_id")
}

// Consume fd and reopen the pinned inode, never the mutable directory entry.
func openPinned(fd int, name, parentMount string) (*node, error) {
	pin := os.NewFile(uintptr(fd), name)
	defer pin.Close()
	info, err := pin.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, ErrUnsafe
	}
	key := strconv.Itoa(fd)
	mount, err := mountID(key)
	if err != nil {
		return nil, fmt.Errorf("%w: mount ID: %w", ErrUnsafe, err)
	}
	if parentMount != "" && mount != parentMount {
		return nil, fmt.Errorf("%w: nested mount", ErrUnsafe)
	}
	f, err := os.OpenFile("/proc/self/fd/"+key, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	n := &node{File: f, info: info, mount: mount}
	if err := n.check(); err != nil {
		f.Close()
		return nil, err
	}
	return n, nil
}

// ctime catches mtime restoration. The link count can also change when a
// subdirectory is added or removed within a single filesystem clock tick.
func same(a, b fs.FileInfo) bool {
	before, after := a.Sys().(*syscall.Stat_t), b.Sys().(*syscall.Stat_t)
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && before.Ctim == after.Ctim && before.Nlink == after.Nlink
}

func (n *node) check() error {
	info, err := n.Stat()
	if err != nil {
		return err
	}
	if !same(n.info, info) {
		return ErrChanged
	}
	return nil
}
