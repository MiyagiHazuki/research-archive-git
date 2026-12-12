//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"syscall"
	"time"

	txm "rag.local/nas/internal/transaction"
)

// GrantBlockUpload checks both the persisted session and its sealed object lease.
func (s *Store) GrantBlockUpload(ctx context.Context, owner, sid, id string) (key string, size int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return "", 0, err
	}
	if session.Operation != "push" {
		return "", 0, txm.ErrNotFound
	}
	if session.ExpiresNS <= time.Now().UnixNano() || session.State != "RESERVED" && session.State != "UPLOADING" {
		return "", 0, txm.ErrConflict
	}
	err = tx.QueryRowContext(ctx, "SELECT size_bytes FROM leases WHERE session=? AND id=? AND kind=1", sid, id).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, txm.ErrNotFound
	}
	if err != nil {
		return "", 0, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sessions SET state='UPLOADING' WHERE id=? AND state='RESERVED'", sid); err != nil {
		return "", 0, err
	}
	return session.StorageKey, size, tx.Commit()
}

func (c Catalog) Upload(ctx context.Context, owner, sid, id string, body io.Reader) error {
	key, size, err := c.Store.GrantBlockUpload(ctx, owner, sid, id)
	if err != nil {
		return err
	}
	err = c.PutBlock(ctx, key, id, size, body)
	switch {
	case errors.Is(err, ErrBusyBlock):
		return txm.ErrBusy
	case errors.Is(err, ErrBlockMismatch), errors.Is(err, ErrBlockSize):
		return txm.ErrInvalid
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return &txm.Error{Code: "insufficient_storage", Details: map[string]any{"requested_bytes": size}}
	}
	return err
}

// EndSession is invoked only after admission was fenced and in-flight writers drained.
func (s *Store) EndSession(ctx context.Context, owner, sid string, expire bool) (txm.Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return txm.Session{}, err
	}
	defer tx.Rollback()
	p, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return p, err
	}
	switch p.State {
	case "COMMITTED", "ABORTED", "EXPIRED", "FAILED":
		return p, nil
	}
	state := "ABORTED"
	if expire {
		if p.ExpiresNS > time.Now().UnixNano() {
			return p, nil
		}
		state = "EXPIRED"
	}
	if _, err = tx.ExecContext(ctx, "UPDATE sessions SET state=? WHERE id=?", state, sid); err != nil {
		return p, err
	}
	// Delete edges first, as in finalize. Cascading from the parts can
	// otherwise repeatedly access the payload of the same large Tree.
	if err = releaseLeases(ctx, tx, sid); err != nil {
		return p, err
	}
	if err = refreshQuota(ctx, tx, p.StorageKey); err != nil {
		return p, err
	}
	p.State = state
	return p, tx.Commit()
}

type Expiring struct{ Owner, ID string }

func (s *Store) Expiring(ctx context.Context, limit int) ([]Expiring, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.username,s.id FROM sessions s JOIN namespaces n USING(storage_key) WHERE s.state IN ('CREATED','RESERVED','UPLOADING','VERIFYING') AND s.expires_ns<=? AND n.username IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM lifecycle_intents i WHERE i.storage_key=s.storage_key AND (i.repo_id='' OR i.repo_id=s.repo_id) AND (i.session_id='' OR i.session_id=s.id))
 ORDER BY s.expires_ns LIMIT ?`, time.Now().UnixNano(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Expiring
	for rows.Next() {
		var p Expiring
		if err := rows.Scan(&p.Owner, &p.ID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DiskBudget takes actual filesystem observations, not apparent logical file sizes.
func (c Catalog) DiskBudget() (txm.DiskBudget, error) {
	c.Volume.capacity.Lock()
	defer c.Volume.capacity.Unlock()
	return c.diskBudgetLocked()
}
func (c Catalog) diskBudgetLocked() (txm.DiskBudget, error) {
	var fs syscall.Statfs_t
	var sys, data syscall.Stat_t
	if err := syscall.Statfs(c.Store.path, &fs); err != nil {
		return txm.DiskBudget{}, err
	}
	if err := syscall.Stat(c.Store.path, &sys); err != nil {
		return txm.DiskBudget{}, err
	}
	if err := syscall.Fstat(int(c.Volume.root.Fd()), &data); err != nil {
		return txm.DiskBudget{}, err
	}
	unit := fs.Frsize
	if unit <= 0 {
		unit = fs.Bsize
	}
	if unit <= 0 || fs.Bavail > ^uint64(0)/uint64(unit) {
		return txm.DiskBudget{}, ErrVolume
	}
	avail, err := c.Volume.Allocatable()
	extents := make([]txm.AllocatedExtent, 0, len(c.Volume.allocated))
	for k, n := range c.Volume.allocated {
		extents = append(extents, txm.AllocatedExtent{Namespace: k.key, ID: k.id, Bytes: n})
	}
	freeAfterHold := func(free, dev uint64) uint64 {
		hold := c.Volume.backupReserved[dev]
		if hold > free {
			return 0
		}
		return free - hold
	}
	return txm.DiskBudget{Extents: &extents, SystemAvailable: freeAfterHold(fs.Bavail*uint64(unit), uint64(sys.Dev)), DataAvailable: freeAfterHold(avail, uint64(data.Dev)), SameDevice: sys.Dev == data.Dev, SystemMargin: 64 << 20, DataMargin: 64 << 20}, err
}
