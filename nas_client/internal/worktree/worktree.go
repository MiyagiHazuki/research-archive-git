// Package worktree reads a local snapshot through pinned directory handles.
package worktree

import (
	"errors"
	"io"
	"io/fs"
)

var (
	ErrUnsafe  = errors.New("worktree: unsafe path or file type")
	ErrChanged = errors.New("worktree: source changed")
)

// Visit receives each file and then its enclosing directory, up to ".".
// The reader is borrowed for the duration of the call and nil for directories.
type Visit func(path string, info fs.FileInfo, contents io.Reader) error
