//go:build linux

package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// BindVolume compares the opened volume's verified marker with the durable
// metadata binding. A restore or mistaken path cannot switch volumes silently.
func (s *Store) BindVolume(ctx context.Context, v *Volume) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO data_volume(singleton,id,layout_version) VALUES(1,?,1) ON CONFLICT(singleton) DO NOTHING", v.id); err != nil {
		return err
	}
	var id string
	var version int
	if err := tx.QueryRowContext(ctx, "SELECT id,layout_version FROM data_volume WHERE singleton=1").Scan(&id, &version); err != nil {
		return err
	}
	if id != v.id || version != 1 {
		return ErrVolume
	}
	return tx.Commit()
}

// Locks reports descriptors acquired by the running instance. Operators
// see the metadata-only case separately from a bound and locked data disk.
func (c Catalog) Locks() (metadata, volume bool) {
	return c.Store != nil && c.Store.lock != nil, c.Volume != nil && c.Volume.root != nil
}

// OpenDaemon holds a separate, stable lock inode across DB replacement during
// maintenance. A second daemon must never start recovery on a live database.
// The lock file is intentionally retained after shutdown or a crash.
func OpenDaemon(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	lockPath := abs + ".lock"
	if err := prepareFile(lockPath); err != nil {
		return nil, err
	}
	fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), lockPath)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("metadata already in use: %w", err)
	}
	s, err := Open(ctx, abs)
	if err != nil {
		f.Close()
		return nil, err
	}
	s.lock = f
	return s, nil
}
