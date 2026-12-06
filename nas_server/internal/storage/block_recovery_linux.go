//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"syscall"

	"rag.local/nas/pkg/objectfmt"
)

// RecoverIntents runs before the listeners start, with the volume and DB locks.
// Read one intent at a time so file verification never holds SQLite's connection.
func (c Catalog) RecoverIntents(ctx context.Context) error {
	for {
		var key, id string
		err := c.Store.db.QueryRowContext(ctx, "SELECT storage_key,id FROM block_intents ORDER BY storage_key,id LIMIT 1").Scan(&key, &id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = c.recoverBlock(ctx, key, id); err != nil {
			return err
		}
	}
}
func (c Catalog) recoverBlock(ctx context.Context, key, id string) error {
	dir, err := c.Volume.blockDir(key, id, false)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil {
		defer dir.Close()
		// Exclusive daemon ownership and a deterministic temp name identify our
		// pre-rename file; a complete final name is verified separately below.
		if err = syscall.Unlinkat(int(dir.Fd()), tempPrefix+id); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err = dir.Sync(); err != nil {
			return err
		}
		f, err := openRegular(dir, id)
		if err == nil {
			defer f.Close()
			if err = verifyStored(ctx, f, id); err != nil {
				return err
			}
			st, err := f.Stat()
			if err != nil {
				return err
			}
			return c.Store.indexObject(ctx, key, ObjectRecord{ID: id, Kind: int(objectfmt.Block), Size: st.Size()}, nil)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if _, err = c.Store.Object(ctx, key, id); err == nil {
		return ErrBlockCorrupt
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Crash before rename: no references were made. The retained lease keeps
	// its complete outstanding physical budget and this Block remains missing.
	_, err = c.Store.db.ExecContext(ctx, "DELETE FROM block_intents WHERE storage_key=? AND id=?", key, id)
	return err
}
