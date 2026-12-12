//go:build !linux || !cgo

package state

import (
	"context"
	"fmt"
	"io"

	"rag.local/nas/pkg/objectfmt"
)

// OpenChecked requires Linux descriptor-relative access, flock and SQLite via cgo.
func OpenChecked(ctx context.Context, root string, check func(string) error) (*Store, error) {
	return nil, fmt.Errorf("%w: local state requires Linux with cgo", ErrUnsafe)
}

func (s *Store) Block(context.Context, string, objectfmt.BlockRef) ([]byte, error) {
	return nil, ErrUnsafe
}

func (s *Store) Partial(context.Context, string, objectfmt.BlockRef) (int64, error) {
	return 0, ErrUnsafe
}

func (s *Store) AppendBlock(context.Context, string, objectfmt.BlockRef, int64, io.Reader) error {
	return ErrUnsafe
}

func (s *Store) DropBlock(string, objectfmt.ID) error { return ErrUnsafe }
func (s *Store) DropCache(string) error               { return ErrUnsafe }
