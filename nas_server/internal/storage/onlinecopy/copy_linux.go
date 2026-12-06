//go:build linux

// Package onlinecopy streams SQLite pages into an atomic destination transaction.
package onlinecopy

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Copy replaces dst.main in one SQLite backup transaction using distinct,
// dedicated connections. The hook receives cumulative bytes and must not use
// either connection. Before Step reports DONE, Finish rolls back an incomplete
// destination. DONE is the commit point; a hook failure after it cannot undo it.
func Copy(ctx context.Context, dst, src *sql.Conn, report func(int64) error) error {
	if dst == nil || src == nil || dst == src {
		return errors.New("online backup requires separate database connections")
	}
	var pageSize int64
	if err := src.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return err
	}
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return errors.New("invalid SQLite page size")
	}
	pages := int((256 << 10) / pageSize)
	return src.Raw(func(source any) error {
		reader, ok := source.(*sqlite3.SQLiteConn)
		if !ok {
			return errors.New("unsupported SQLite backup source")
		}
		return dst.Raw(func(target any) (err error) {
			writer, ok := target.(*sqlite3.SQLiteConn)
			if !ok {
				return errors.New("unsupported SQLite backup destination")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			b, err := writer.Backup("main", reader, "main")
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, b.Finish()) }()
			var reported int64
			lastPages := -1
			lastAdvance := time.Now()
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				done, err := b.Step(pages)
				if err != nil {
					return err
				}
				copied := b.PageCount() - b.Remaining()
				if copied < 0 {
					return errors.New("invalid SQLite backup progress")
				}
				if n := int64(copied) * pageSize; n > reported {
					reported = n
					if report != nil {
						if err := report(n); err != nil {
							return err
						}
					}
				}
				if done {
					return nil
				}
				if copied != lastPages {
					lastPages = copied
					lastAdvance = time.Now()
					continue
				}
				// The driver reports SQLITE_BUSY and SQLITE_LOCKED as an incomplete
				// step. Back off and time out if SQLite makes no further progress.
				if time.Since(lastAdvance) > 5*time.Second {
					return errors.New("SQLite backup remained busy")
				}
				timer := time.NewTimer(10 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		})
	})
}
