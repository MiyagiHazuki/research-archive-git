//go:build linux

package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"syscall"

	"rag.local/nas/internal/transaction"
)

type extentKey struct{ key, id string }

// No bytes are credited from a declared size alone: measure the allocated
// Linux blocks (512-byte units) on the file whose extent we just acquired.
func (v *Volume) allocate(f *os.File, key, id string, size int64) error {
	v.capacity.Lock()
	defer v.capacity.Unlock()
	if err := syscall.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		return err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Blocks < 0 {
		return ErrVolume
	}
	rounded := (size + 4095) / 4096 * 4096
	v.allocated[extentKey{key, id}] = min(st.Blocks, rounded/512) * 512
	return nil
}

// Hold capacity before the SQL write transaction. Extent allocation and
// discard cannot race its sample; the SQLite index replaces a live credit
// atomically because it excludes indexed objects from both obligation and
// credit. Uploads take no capacity or SQLite lock while waiting for a body.
func (c Catalog) Reserve(ctx context.Context, owner, sid string, in transaction.Seal) (transaction.Session, error) {
	c.Volume.capacity.Lock()
	defer c.Volume.capacity.Unlock()
	return c.Store.ReserveLive(ctx, owner, sid, in, c.diskBudgetLocked)
}

// Qualify each observed extent against the exact obligation in this reserve
// transaction. In particular an indexed file, an orphan or two sessions
// sharing one writer must never grant spare space to a different object.
func creditAllocated(ctx context.Context, tx *sql.Tx, sid string, b transaction.DiskBudget) (uint64, error) {
	if b.Extents == nil {
		return 0, nil
	}
	seen := make(map[extentKey]bool, len(*b.Extents))
	var total uint64
	for _, e := range *b.Extents {
		k := extentKey{e.Namespace, e.ID}
		if seen[k] || e.Bytes < 0 {
			return 0, ErrVolume
		}
		seen[k] = true
		var size sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT MAX(l.size_bytes) FROM leases l JOIN sessions s ON s.id=l.session WHERE `+candidateOrPrepaid+` AND l.storage_key=? AND l.id=? AND l.kind=1 AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)`, sid, k.key, k.id).Scan(&size)
		if err != nil {
			return 0, err
		}
		if !size.Valid {
			continue
		}
		credit := uint64(min(e.Bytes, (size.Int64+4095)/4096*4096))
		if total > ^uint64(0)-credit {
			return 0, fmt.Errorf("physical reservation credit overflow")
		}
		total += credit
	}
	return total, nil
}
