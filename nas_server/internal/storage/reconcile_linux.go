//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
)

// ReconcileAccounts derives quota counters from durable references, never
// from the filesystem or an in-memory reservation. Startup has exclusive
// access to the database. One short transaction per account bounds the size
// of the recovery transaction and allows cancellation between accounts.
func (s *Store) ReconcileAccounts(ctx context.Context) error {
	var after string
	for {
		var key string
		err := s.db.QueryRowContext(ctx, `SELECT storage_key FROM namespaces WHERE username IS NOT NULL AND storage_key>? ORDER BY storage_key LIMIT 1`, after).Scan(&key)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.reconcileAccount(ctx, key); err != nil {
			return err
		}
		after = key
	}
}
func (s *Store) reconcileAccount(ctx context.Context, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := refreshQuota(ctx, tx, key); err != nil {
		return err
	}
	return tx.Commit()
}
