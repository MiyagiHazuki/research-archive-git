//go:build !linux

package worktree

import (
	"context"
	"fmt"

	"rag.local/client/internal/protocol"
)

var errUnsupported = fmt.Errorf("%w: secure worktree access requires Linux", ErrUnsafe)

func Walk(context.Context, string, Visit) error { return errUnsupported }

func ReadBlock(context.Context, string, string, int64, protocol.Descriptor) ([]byte, error) {
	return nil, errUnsupported
}
