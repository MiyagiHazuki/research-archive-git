// Package storage persists ragd metadata in a private, file-backed SQLite database.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"rag.local/nas/migrations"
)

type Store struct {
	db           *sql.DB
	path         string
	lock         *os.File
	closeOnce    sync.Once
	closeErr     error
	auditRoute   sync.RWMutex
	auditJournal *sql.DB // only active during restore or a pending replay
}

func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty metadata database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := prepareFile(abs); err != nil {
		return nil, err
	}
	// URI escaping keeps punctuation in the filename separate from driver options.
	// Reuse the small set of parameterized statements on the single metadata
	// connection. This caches no results and keeps the WAL/FULL durability policy.
	u := url.URL{Scheme: "file", Path: abs, RawQuery: "_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_busy_timeout=5000&_txlock=immediate&_stmt_cache_size=32"}
	db, err := openSQLite(u.String(), 1)
	if err != nil {
		return nil, err
	}
	store := &Store{db: db, path: abs}
	mode, sync, err := store.Durability(ctx)
	if err == nil && (!strings.EqualFold(mode, "wal") || sync != 2) {
		err = fmt.Errorf("unsupported SQLite settings: journal_mode=%s synchronous=%d", mode, sync)
	}
	if err == nil {
		err = store.migrate(ctx)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("open metadata database: %w", err)
	}
	return store, nil
}

// The operator provides a trusted directory. New databases and WAL sidecars
// must not inherit world-readable permissions from a permissive shell umask.
func prepareFile(path string) error {
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !parent.IsDir() || parent.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("metadata directory must not be group/world writable: %s", filepath.Dir(path))
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		return f.Close()
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("metadata database must be a private regular file: %s", path)
	}
	return nil
}

// Durability reads the live connection settings (SQLite value 2 means FULL).
func (s *Store) Durability(ctx context.Context) (string, int, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", 0, err
	}
	defer conn.Close()
	var mode string
	var sync int
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return "", 0, err
	}
	err = conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&sync)
	return mode, sync, err
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.auditRoute.Lock()
		if s.auditJournal != nil {
			s.closeErr = s.auditJournal.Close()
			s.auditJournal = nil
		}
		s.auditRoute.Unlock()
		s.closeErr = errors.Join(s.closeErr, s.db.Close())
		if s.lock != nil {
			s.closeErr = errors.Join(s.closeErr, s.lock.Close())
		}
	})
	return s.closeErr
}

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version, application int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return err
	}
	const ragID = 0x52414744 // RAGD
	if version == 0 && application == 0 {
		var objects int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'").Scan(&objects); err != nil {
			return err
		}
		if objects != 0 {
			return errors.New("refusing to initialize a non-empty unversioned database")
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA application_id = 0x52414744"); err != nil {
			return err
		}
	} else if application != ragID || version < 1 || version > migrations.Latest {
		return fmt.Errorf("unsupported metadata database (application_id=%d version=%d)", application, version)
	}
	if version < migrations.Latest {
		if err := upgrade(ctx, tx, version); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// upgrade applies every remaining step, then closes the actual upgrade with a
// referential check before the caller commits: a step may rebuild a table by
// copy, drop and rename. A restart at the current version never comes here.
func upgrade(ctx context.Context, tx *sql.Tx, from int) error {
	for version := from; version < migrations.Latest; version++ {
		if _, err := tx.ExecContext(ctx, migrations.Steps[version]); err != nil {
			return fmt.Errorf("migration %d: %w", version+1, err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = "+strconv.Itoa(version+1)); err != nil {
			return err
		}
	}
	var table, parent string
	var row sql.NullInt64
	var constraint int
	err := tx.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&table, &row, &parent, &constraint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("foreign key violation in %s (row %d) referencing %s (constraint %d)", table, row.Int64, parent, constraint)
}
