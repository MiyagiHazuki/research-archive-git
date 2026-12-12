// Package state owns the local journal and indexes for a single workspace.
package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"sync"

	"rag.local/client/migrations"
	"rag.local/nas/pkg/objectfmt"
)

var (
	ErrLocked   = errors.New("workspace is locked")
	ErrUnsafe   = errors.New("unsafe workspace or state")
	ErrNotFound = errors.New("workspace record not found")
	ErrCorrupt  = errors.New("downloaded block failed integrity check")
)

// Store holds the exclusive workspace lock until Close. Root and Dir are
// canonical display paths; operations use the pinned state directory.
type Store struct {
	Root, Dir string
	db        *sql.DB
	lock      *os.File
	closeOnce sync.Once
	closeErr  error
}

// Open reserves a workspace without additional caller-specific path checks.
func Open(root string) (*Store, error) { return OpenChecked(context.Background(), root, nil) }

// Close releases the database before the lock. Finish all operations first.
func (s *Store) Close() error {
	s.closeOnce.Do(func() { s.closeErr = errors.Join(s.db.Close(), s.lock.Close()) })
	return s.closeErr
}

func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) initialize(fresh bool) error {
	var mode string
	var syncLevel, version int
	err := s.db.QueryRow(`SELECT journal_mode, synchronous, user_version
		FROM pragma_journal_mode, pragma_synchronous, pragma_user_version`).Scan(&mode, &syncLevel, &version)
	if err != nil {
		return err
	}
	if mode != "wal" || syncLevel != 2 {
		return ErrUnsafe
	}
	if fresh && version == 0 {
		return s.transaction(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec(migrations.Workspace); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO workspace(singleton, root) VALUES (1, ?)", s.Root)
			return err
		})
	}
	var root string
	if version != 1 || s.db.QueryRow("SELECT root FROM workspace WHERE singleton = 1").Scan(&root) != nil || root != s.Root {
		return ErrUnsafe
	}
	return nil
}

func lookup(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Load decodes the last committed binding and operation record.
func (s *Store) Load(ctx context.Context, dest any) error {
	var record []byte
	err := s.db.QueryRowContext(ctx, "SELECT record FROM workspace WHERE singleton = 1 AND record IS NOT NULL").Scan(&record)
	if err != nil {
		return lookup(err)
	}
	return json.Unmarshal(record, dest)
}

// Save commits one record, optionally replacing both baseline indexes in
// the same transaction. Staging remains available until an explicit Reset.
func (s *Store) Save(ctx context.Context, value any, promote bool) error {
	record, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "UPDATE workspace SET record = ? WHERE singleton = 1 AND root = ?", record, s.Root)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return ErrUnsafe
		}
		if promote {
			_, err = tx.ExecContext(ctx, `
				DELETE FROM base_paths;
				INSERT INTO base_paths SELECT path, id FROM paths;
				DELETE FROM base_blocks;
				INSERT INTO base_blocks SELECT id, path, offset FROM objects WHERE kind = ? AND path <> ''`, objectfmt.Block)
		}
		return err
	})
}

const resetStaging = `DELETE FROM parts; DELETE FROM objects; DELETE FROM paths;`

// Reset discards staging only, preserving the record and the last baseline.
func (s *Store) Reset(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, resetStaging)
		return err
	})
}

// Clear unbinds a temporary workspace and clears both indexes atomically.
// The root identity and exclusive lock stay in place until Close.
func (s *Store) Clear(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, resetStaging+`
			DELETE FROM base_paths;
			DELETE FROM base_blocks;
			UPDATE workspace SET record = NULL WHERE singleton = 1`)
		return err
	})
}
