//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"
)

// RecoverBackupJobs closes the gap between publication on the data disk and
// recording the outcome on the system disk. It runs before generic interrupted
// job recovery. An offline custom image destination is not needed: the registry
// records the last durable publication, while verify checks today's image.
func (c Catalog) RecoverBackupJobs(ctx context.Context, interval time.Duration) error {
	r, err := openBackupRegistry(ctx, c)
	if err != nil {
		return err
	}
	defer r.Close()
	var latest int64
	if err = r.db.QueryRowContext(ctx, "SELECT coalesce(max(published_ns),0) FROM entries WHERE state='ready'").Scan(&latest); err != nil {
		return err
	}
	if latest == 0 {
		return nil
	}
	if latest < 0 || interval <= 0 || latest > math.MaxInt64-int64(interval) {
		return ErrBackupInvalid
	}
	tx, err := c.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var job string
	err = tx.QueryRowContext(ctx, "SELECT id FROM jobs WHERE state='running' AND action='backup.meta' LIMIT 1").Scan(&job)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		var at, size int64
		err = r.db.QueryRowContext(ctx, "SELECT published_ns, bytes FROM entries WHERE id=? AND state='ready'", job).Scan(&at, &size)
		if err == nil {
			if at <= 0 || size <= 0 {
				return ErrBackupInvalid
			}
			if _, err = tx.ExecContext(ctx, "UPDATE jobs SET state='done',finished_ns=max(started_ns,?),phase='done',bytes=max(bytes,?) WHERE id=? AND state='running'", at, size, job); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE backup_control SET next_due_ns=max(next_due_ns,?) WHERE singleton=1", latest+int64(interval)); err != nil {
		return err
	}
	return tx.Commit()
}
