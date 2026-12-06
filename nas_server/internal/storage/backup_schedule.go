package storage

import (
	"context"
	"errors"
	"time"
)

// BackupDeadline initializes a new installation's first due time just once.
// A past deadline survives restarts; a failed or busy run does not move it.
func (s *Store) BackupDeadline(ctx context.Context, now time.Time, interval time.Duration) (time.Time, error) {
	if now.UnixNano() <= 0 || interval <= 0 {
		return time.Time{}, errors.New("invalid backup schedule")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	var due int64
	if err := tx.QueryRowContext(ctx, "SELECT next_due_ns FROM backup_control WHERE singleton=1").Scan(&due); err != nil {
		return time.Time{}, err
	}
	if due == 0 {
		due = now.Add(interval).UnixNano()
		if due <= now.UnixNano() {
			return time.Time{}, errors.New("invalid backup deadline")
		}
		if _, err := tx.ExecContext(ctx, "UPDATE backup_control SET next_due_ns=? WHERE singleton=1", due); err != nil {
			return time.Time{}, err
		}
	}
	return time.Unix(0, due), tx.Commit()
}

// BackupCompleted advances the next deadline after successful publication.
func (s *Store) BackupCompleted(ctx context.Context, now time.Time, interval time.Duration) error {
	due := now.Add(interval).UnixNano()
	if interval <= 0 || due <= now.UnixNano() {
		return errors.New("invalid backup deadline")
	}
	res, err := s.db.ExecContext(ctx, "UPDATE backup_control SET next_due_ns=? WHERE singleton=1", due)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("missing backup schedule")
	}
	return nil
}
