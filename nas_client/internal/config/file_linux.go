package config

import (
	"io/fs"
	"os"
	"syscall"
)

func openRegular(path string, private bool) (*os.File, error) {
	// Check the same descriptor we read. A FIFO must not block the open,
	// even if it replaced a regular file just before this call.
	flags := os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY
	if private {
		flags |= syscall.O_NOFOLLOW
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || (private && !userPrivate(info)) {
		f.Close()
		return nil, fs.ErrInvalid
	}
	return f, nil
}

func privateDir(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode() == os.ModeDir|0700
}

func userPrivate(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	// A second name could place this credential inside a scanned tree.
	mode := info.Mode()
	return ok && stat.Nlink == 1 && stat.Uid == uint32(os.Geteuid()) && (mode == 0o400 || mode == 0o600)
}
