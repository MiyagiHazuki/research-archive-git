//go:build linux

package storage

import (
	"context"
	"database/sql"

	"rag.local/nas/internal/storage/onlinecopy"
)

// copySQLite is shared by online backup and restore. The source and
// destination are dedicated connections and progress counts cumulative bytes.
func copySQLite(ctx context.Context, dst, src *sql.Conn, report func(int64) error) error {
	return onlinecopy.Copy(ctx, dst, src, report)
}
