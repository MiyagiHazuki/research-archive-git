//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"rag.local/nas/pkg/adminapi"
)

var ErrBackupInvalid = errors.New("backup failed validation")

// During the final destination transaction the sole metadata connection belongs
// to the restore. Keep the audit stream writable on the system disk. A crash
// can leave pending events after either generation of metadata is selected.
func (c Catalog) withRestoreCutover(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	apply := func() error {
		if err := c.Store.routeRestoreAudit(ctx); err != nil {
			return err
		}
		result := fn()
		// Finish the journal even if the caller disconnected or canceled its job.
		flush, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		if err := c.Store.ReplayRestoreAudit(flush); err != nil {
			// Both generations have a durable sidecar. A replay failure is
			// operationally visible but cannot undo a committed replacement.
			slog.Error("restore audit replay pending; restart to retry")
			if result != nil {
				return errors.Join(result, err)
			}
		}
		return result
	}
	if c.RestoreControls != nil {
		return c.RestoreControls(ctx, apply)
	}
	return apply()
}

func (s *Store) routeRestoreAudit(ctx context.Context) error {
	s.auditRoute.Lock()
	defer s.auditRoute.Unlock()
	return s.openRestoreAudit(ctx)
}

func (s *Store) openRestoreAudit(ctx context.Context) error {
	if s.auditJournal != nil {
		return nil
	}
	path := s.path + ".restore-audit"
	if err := prepareFile(path); err != nil {
		return err
	}
	// The audit journal and its SQLite companions belong solely to this
	// daemon. Refuse foreign, shared or linked files before opening SQLite.
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		st, present, err := adminLstat(path + suffix)
		if err != nil {
			return err
		}
		if !present && suffix != "" {
			continue
		}
		if !present || privateStageEntry(&st) != nil {
			return errors.New("restore audit journal is not private")
		}
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "_journal_mode=WAL&_synchronous=FULL&_busy_timeout=3000&_txlock=immediate"}
	j, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return err
	}
	j.SetMaxOpenConns(1)
	if _, err = j.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS events(seq INTEGER PRIMARY KEY,id TEXT NOT NULL UNIQUE,time_ns INTEGER NOT NULL,uid INTEGER NOT NULL,gid INTEGER NOT NULL,action TEXT NOT NULL,target TEXT NOT NULL,outcome TEXT NOT NULL) STRICT`); err != nil {
		j.Close()
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err == nil {
		err = errors.Join(dir.Sync(), dir.Close())
	}
	if err != nil {
		j.Close()
		return err
	}
	s.auditJournal = j
	return nil
}

// ReplayRestoreAudit is idempotent: live commit before journal deletion,
// with a unique event nonce protecting the gap. Existing audits retain their
// time and resource identifiers. Called before listeners and after cutover.
func (s *Store) ReplayRestoreAudit(ctx context.Context) error {
	s.auditRoute.Lock()
	defer s.auditRoute.Unlock()
	if s.auditJournal == nil {
		if _, err := os.Lstat(s.path + ".restore-audit"); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := s.openRestoreAudit(ctx); err != nil {
			return err
		}
	}
	for {
		n, err := s.replayAuditPage(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			err := s.auditJournal.Close()
			s.auditJournal = nil
			return err
		}
	}
}

func (s *Store) replayAuditPage(ctx context.Context) (int, error) {
	rows, err := s.auditJournal.QueryContext(ctx, "SELECT seq,id,time_ns,uid,gid,action,target,outcome FROM events ORDER BY seq LIMIT 64")
	if err != nil {
		return 0, err
	}
	type event struct {
		seq int64
		id  string
		adminapi.AuditEntry
	}
	var page []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.seq, &e.id, &e.TimeNS, &e.UID, &e.GID, &e.Action, &e.Target, &e.Outcome); err != nil {
			rows.Close()
			return 0, err
		}
		if !validHex(e.id, 32) || !safeAuditLabel(e.Action) || len(e.Action) > 40 || !safeAuditLabel(e.Outcome) || !safeAuditTarget(e.Target) {
			rows.Close()
			return 0, errors.New("invalid restore audit event")
		}
		page = append(page, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if len(page) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, e := range page {
		if _, err := tx.ExecContext(ctx, `INSERT INTO admin_audit(time_ns,uid,gid,action,target,outcome,cutover_event) VALUES(?,?,?,?,?,?,?) ON CONFLICT(cutover_event) WHERE cutover_event IS NOT NULL DO NOTHING`, e.TimeNS, e.UID, e.GID, e.Action, e.Target, e.Outcome, e.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	_, err = s.auditJournal.ExecContext(ctx, "DELETE FROM events WHERE seq<=?", page[len(page)-1].seq)
	return len(page), err
}
