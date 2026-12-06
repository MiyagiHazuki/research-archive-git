//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-sqlite3"

	"rag.local/nas/pkg/adminapi"
)

// GCGrace is how long nothing may have held an indexed Block before the
// collector may remove it.
const GCGrace = 24 * time.Hour

// gcPage bounds one scan page, which is also one claim transaction, one
// batch of unlinks and one progress report.
const gcPage = 64

// gcHeld names every row that protects the Block whose objects row is o.
const gcHeld = `EXISTS (SELECT 1 FROM snapshot_objects s WHERE s.storage_key=o.storage_key AND s.id=o.id)
 OR EXISTS (SELECT 1 FROM leases l WHERE l.storage_key=o.storage_key AND l.id=o.id)
 OR EXISTS (SELECT 1 FROM block_intents i WHERE i.storage_key=o.storage_key AND i.id=o.id)
 OR EXISTS (SELECT 1 FROM backup_pins p WHERE p.storage_key=o.storage_key AND p.id=o.id)`

// gcEligibleFrom is the collector's whole test of one Block: indexed, past
// the cutoff and held by nothing. ?1 storage_key, ?2 id, ?3 cutoff seconds.
const gcEligibleFrom = ` FROM objects o JOIN gc_age a ON a.storage_key=o.storage_key AND a.id=o.id
WHERE o.storage_key=?1 AND o.id=?2 AND o.kind=1 AND a.since_sec<=?3 AND NOT (` + gcHeld + `)`

// gcEligible asks the test; gcClaim publishes a claim (?4 is now, seconds) in
// the same statement that rechecks it, so a protection created after the scan
// leaves nothing to insert.
const (
	gcEligible = `SELECT 1` + gcEligibleFrom
	gcClaim    = `INSERT INTO gc_claims(storage_key,id,claimed_sec) SELECT o.storage_key, o.id, ?4` + gcEligibleFrom + ` ON CONFLICT(storage_key,id) DO NOTHING`
)

const (
	// gcScan pages the grace clocks in key order. The row-value comparison
	// seeks the primary key, so a late page costs no more than an early one.
	gcScan = `SELECT o.storage_key, o.id, o.size_bytes, a.since_sec FROM gc_age a JOIN objects o ON o.storage_key=a.storage_key AND o.id=a.id
WHERE o.kind=1 AND (a.storage_key, a.id) > (?, ?)
 AND NOT EXISTS (SELECT 1 FROM gc_claims c WHERE c.storage_key=a.storage_key AND c.id=a.id)
ORDER BY a.storage_key, a.id LIMIT ?`
	// gcNextClaim walks the outstanding claims in key order, one at a time.
	gcNextClaim = `SELECT storage_key, id FROM gc_claims WHERE (storage_key, id) > (?, ?) ORDER BY storage_key, id LIMIT 1`
)

var (
	// ErrBlockClaimed is the refusal a lease, snapshot reference, write journal
	// entry or backup pin meets while the collector holds a claim on that
	// Block. ClaimConflict recognizes it in the error a caller receives.
	ErrBlockClaimed = errors.New("block claimed by garbage collection")
	// ErrGCProblems ends a run whose progress counts Blocks it could not
	// reclaim; their claims were released for a later run.
	ErrGCProblems = errors.New("garbage collection could not reclaim every candidate")
	// errGCVolume refuses the collector and its recovery without the data
	// volume the metadata is bound to: the catalog alone cannot tell a Block's
	// bytes from a missing file.
	errGCVolume = fmt.Errorf("%w: garbage collection needs the bound data volume", ErrVolume)
)

// gcSyncDir makes a removal durable: the catalog's own sync when it carries
// one, otherwise the directory's.
func (c Catalog) gcSyncDir(dir *os.File) error {
	if c.SyncDir != nil {
		return c.SyncDir(dir)
	}
	return dir.Sync()
}

// ClaimConflict reports whether err is the schema's refusal to name a Block
// the collector has claimed. The refusal is transient: the caller retries
// once the claim is resolved.
func ClaimConflict(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && se.ExtendedCode == sqlite3.ErrConstraintTrigger && strings.Contains(err.Error(), ErrBlockClaimed.Error())
}

type gcRow struct {
	key, id string
	size    int64
	since   int64
}

type gcOutcome uint8

const (
	// gcRemoved: the file is gone and its directory synced. A dry run only
	// measured it.
	gcRemoved gcOutcome = iota
	// gcMissing: nothing is stored under the name; only the index row remains.
	gcMissing
	// gcKept: a writer holds the Block, the entry is not a regular file, or
	// I/O failed before the unlink.
	gcKept
)

// Collect removes the indexed Blocks that no retained snapshot, lease, write
// journal entry or backup pin has held for GCGrace. A live run first settles
// the claims a stopped run left behind. Each page of the grace clocks is
// rechecked against every reference set and the age in one short BEGIN
// IMMEDIATE transaction that publishes the claims, which the schema then
// holds against any new reference. The files leave under the Volume's writer
// gate, by descriptor, and only once the directory sync makes a removal
// durable does a second short transaction drop the index row and claim; a
// removal whose sync failed keeps both for recovery. No SQLite transaction
// spans filesystem work. dry runs the same rechecks and measurements
// without claiming, unlinking or settling. The cutoff is fixed when the run
// starts, report receives cumulative totals at every page boundary, and a
// canceled context ends the run between Blocks with every claim resolved.
func (c Catalog) Collect(ctx context.Context, dry bool, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error) {
	p := adminapi.MaintenanceProgress{Phase: "reclaim"}
	if dry {
		p.Phase = "preview"
	}
	if report == nil {
		report = func(adminapi.MaintenanceProgress) error { return nil }
	}
	if err := c.gcBound(ctx); err != nil {
		return p, err
	}
	cutoff := time.Now().Add(-GCGrace).Unix()
	var failures int
	if !dry {
		drained, err := c.gcDrain(ctx, cutoff, &p)
		if err != nil {
			if ctx.Err() != nil {
				p.Phase = "canceled"
				err = errors.Join(err, report(p))
			}
			return p, err
		}
		failures += drained
	}
	var after gcRow
	for more := true; more; {
		if err := ctx.Err(); err != nil {
			p.Phase = "canceled"
			return p, errors.Join(err, report(p))
		}
		// The volume is re-read at every boundary: a marker that went missing
		// since the last page ends the run before this page claims or drops.
		if err := c.requireVolume(ctx); err != nil {
			return p, err
		}
		page, next, err := c.gcScanPage(ctx, after.key, after.id)
		if err != nil {
			return p, err
		}
		more = next
		if len(page) == 0 {
			break
		}
		after = page[len(page)-1]
		var eligible []gcRow
		for _, r := range page {
			p.Scanned++
			p.Bytes += r.size
			if r.since <= cutoff {
				eligible = append(eligible, r)
			}
		}
		claimed, err := c.gcClaim(ctx, eligible, cutoff, dry)
		if err != nil {
			return p, err
		}
		removed, kept, failed, cancelled := c.gcReclaim(ctx, claimed, &p, dry)
		failures += failed
		if !dry {
			if err := c.gcSettle(ctx, removed, kept); err != nil {
				return p, err
			}
		}
		if cancelled {
			p.Phase = "canceled"
			return p, errors.Join(ctx.Err(), report(p))
		}
		if err := report(p); err != nil {
			return p, err
		}
	}
	if dry {
		p.Phase = "preview_done"
	} else {
		p.Phase = "done"
	}
	if failures > 0 {
		return p, errors.Join(fmt.Errorf("%w: %d", ErrGCProblems, failures), report(p))
	}
	return p, report(p)
}

// gcBound requires the open volume to be, now, the one the metadata is bound
// to: the marker is re-read through the root descriptor, so a volume whose
// marker was removed, rewritten or opened up, or whose root was made
// writable by others, fails the collector closed before the preview, the
// confirmed run or a recovery with claims reads or removes anything. An
// unbound store is no volume for the collector.
func (c Catalog) gcBound(ctx context.Context) error {
	if c.Store == nil || c.Volume == nil {
		return errGCVolume
	}
	if err := c.requireVolume(ctx); err != nil {
		return err
	}
	id, layout, bound, err := c.Store.volumeBinding(ctx)
	if err != nil {
		return err
	}
	if !bound || id != c.Volume.id || layout != 1 {
		return errGCVolume
	}
	return nil
}

// gcScanPage reads at most gcPage clocks after the cursor; next tells whether
// more follow. The page is materialized so the pool's single connection is
// free before anything claims.
func (c Catalog) gcScanPage(ctx context.Context, key, id string) (page []gcRow, next bool, err error) {
	rows, err := c.Store.db.QueryContext(ctx, gcScan, key, id, gcPage+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var r gcRow
		if err := rows.Scan(&r.key, &r.id, &r.size, &r.since); err != nil {
			return nil, false, err
		}
		page = append(page, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(page) > gcPage {
		return page[:gcPage], true, nil
	}
	return page, false, nil
}

// gcClaim rechecks every row of a page the scan found old enough and returns
// those that still pass. A live run publishes their claims together in one
// BEGIN IMMEDIATE transaction; a dry run only asks.
func (c Catalog) gcClaim(ctx context.Context, eligible []gcRow, cutoff int64, dry bool) ([]gcRow, error) {
	if len(eligible) == 0 {
		return nil, nil
	}
	var claimed []gcRow
	if dry {
		for _, r := range eligible {
			ok, err := c.gcEligibleNow(ctx, r, cutoff)
			if err != nil {
				return nil, err
			}
			if ok {
				claimed = append(claimed, r)
			}
		}
		return claimed, nil
	}
	tx, err := c.Store.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, gcClaim)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, r := range eligible {
		res, err := stmt.ExecContext(ctx, r.key, r.id, cutoff, now)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 1 {
			claimed = append(claimed, r)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (c Catalog) gcEligibleNow(ctx context.Context, r gcRow, cutoff int64) (bool, error) {
	var one int
	err := c.Store.db.QueryRowContext(ctx, gcEligible, r.key, r.id, cutoff).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// gcReclaim takes each claimed Block's bytes off the volume outside any
// transaction, or measures them in a dry run. It returns the rows whose
// index rows may now leave, those whose claims are to be released instead,
// how many of the latter failed rather than waited, and whether the context
// ended the batch. ReclaimedBytes counts the bytes of the files this run
// unlinked, as the filesystem had allocated them. An index row leaves only
// once its removal is durable: when the unlink or the settling sync of an
// already absent file fails, the claim stays for recovery or the next run,
// which sync the directory before dropping it.
func (c Catalog) gcReclaim(ctx context.Context, claimed []gcRow, p *adminapi.MaintenanceProgress, dry bool) (removed, kept []gcRow, failures int, cancelled bool) {
	for i, r := range claimed {
		if i > 0 && ctx.Err() != nil {
			return removed, append(kept, claimed[i:]...), failures, true
		}
		freed, outcome, err := c.gcUnlink(r.key, r.id, !dry)
		p.Candidates++
		p.CandidateBytes += freed
		switch outcome {
		case gcKept:
			// Nothing changed on disk: the claim is released for a later run.
			p.Problems++
			if !errors.Is(err, ErrBusyBlock) {
				failures++
			}
			kept = append(kept, r)
		case gcRemoved:
			if !dry {
				p.Reclaimed++
				p.ReclaimedBytes += freed
			}
		case gcMissing:
			p.Problems++
		}
		if err != nil {
			if outcome != gcKept {
				// The file is gone but not durably: the index row and claim stay.
				if outcome == gcRemoved {
					p.Problems++
				}
				failures++
			}
			continue
		}
		if !dry && outcome != gcKept {
			removed = append(removed, r)
		}
	}
	return removed, kept, failures, false
}

// gcSettle ends a page's claims in one short transaction. The index row of
// every Block whose file is gone leaves, taking its clock and claim with it
// by the schema's cascade; the claims of the kept Blocks are released so a
// later run, or a recovery, meets them again. After a crash in between, the
// claims that remain tell recovery which Blocks to finish. An index row
// leaves only while the volume still reads as the one opened: a volume that
// went away makes its files look absent, and the claims then stay too.
func (c Catalog) gcSettle(ctx context.Context, removed, kept []gcRow) error {
	if len(removed)+len(kept) == 0 {
		return nil
	}
	// Settling completes what the volume already did: a canceled context
	// must not stop it half way and leave the page's claims to recovery. It
	// is one marker read and one short transaction.
	ctx = context.WithoutCancel(ctx)
	if len(removed) > 0 {
		if err := c.requireVolume(ctx); err != nil {
			return err
		}
	}
	tx, err := c.Store.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range removed {
		res, err := tx.ExecContext(ctx, "DELETE FROM objects WHERE storage_key=? AND id=? AND kind=1", r.key, r.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return fmt.Errorf("block %s claim lost its index row", r.id)
		}
	}
	for _, r := range kept {
		if _, err := tx.ExecContext(ctx, "DELETE FROM gc_claims WHERE storage_key=? AND id=?", r.key, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// gcUnlink removes the Block under the Volume's writer gate, by descriptor,
// and syncs its directory; it reports the bytes the file had allocated as
// the filesystem counts them. Without unlink it only measures and takes no
// gate, so a preview never waits behind a writer; a writer it would meet is
// refused by the claim before writing.
func (c Catalog) gcUnlink(key, id string, unlink bool) (freed int64, outcome gcOutcome, err error) {
	if !unlink {
		dir, err := c.Volume.blockDir(key, id, false)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, gcMissing, nil
		}
		if err != nil {
			return 0, gcKept, err
		}
		defer dir.Close()
		freed, err := gcAllocated(dir, id)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, gcMissing, nil
		}
		if err != nil {
			return 0, gcKept, err
		}
		return freed, gcRemoved, nil
	}
	release, err := c.Volume.beginWrite(key, id)
	if err != nil {
		return 0, gcKept, err
	}
	defer release()
	dir, err := c.Volume.blockDir(key, id, false)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, gcMissing, nil
	}
	if err != nil {
		return 0, gcKept, err
	}
	defer dir.Close()
	freed, err = gcAllocated(dir, id)
	if errors.Is(err, fs.ErrNotExist) {
		// Nothing to remove; the sync settles an earlier unlink interrupted
		// before its own.
		return 0, gcMissing, c.gcSyncDir(dir)
	}
	if err != nil {
		return 0, gcKept, err
	}
	if err := syscall.Unlinkat(int(dir.Fd()), id); err != nil {
		return 0, gcKept, fmt.Errorf("unlink block %s: %w", id, err)
	}
	if err := c.gcSyncDir(dir); err != nil {
		return freed, gcRemoved, fmt.Errorf("sync block directory: %w", err)
	}
	return freed, gcRemoved, nil
}

// gcAllocated opens name below dir as a regular file and reports its
// allocated bytes in the filesystem's 512-byte units, so a sparse file
// credits only what it holds.
func gcAllocated(dir *os.File, name string) (int64, error) {
	f, err := openRegular(dir, name)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", ErrBlockCorrupt, name, err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || sys.Blocks < 0 {
		return 0, fmt.Errorf("%w: block %s has no block count", ErrVolume, name)
	}
	return sys.Blocks * 512, nil
}

// gcResolve finishes one outstanding claim the way its collection would have
// ended. The Block is rechecked against every reference set and the grace
// period; one that no longer passes loses its claim untouched. Otherwise the
// file is unlinked and its directory synced, and only a removal that is
// durable lets the index row and claim go: when the sync fails both stay,
// settled is false and the error tells why. freed counts the bytes unlinked
// now.
func (c Catalog) gcResolve(ctx context.Context, r gcRow, cutoff int64) (freed int64, settled bool, err error) {
	ok, err := c.gcEligibleNow(ctx, r, cutoff)
	if err != nil {
		return 0, false, err
	}
	if !ok {
		if err := c.gcSettle(ctx, nil, []gcRow{r}); err != nil {
			return 0, false, err
		}
		return 0, true, nil
	}
	freed, outcome, err := c.gcUnlink(r.key, r.id, true)
	if outcome == gcKept || err != nil {
		return freed, false, fmt.Errorf("claim on block %s: %w", r.id, err)
	}
	if err := c.gcSettle(ctx, []gcRow{r}, nil); err != nil {
		return freed, false, err
	}
	return freed, true, nil
}

// gcDrain resolves every outstanding claim in key order, one at a time and
// with no transaction open across filesystem work. A claim that cannot be
// settled is left in place and counted, so the walk always ends; the progress
// receives the bytes it unlinked and the claims that stay.
func (c Catalog) gcDrain(ctx context.Context, cutoff int64, p *adminapi.MaintenanceProgress) (failures int, err error) {
	var after gcRow
	for {
		if err := ctx.Err(); err != nil {
			return failures, err
		}
		var r gcRow
		err := c.Store.db.QueryRowContext(ctx, gcNextClaim, after.key, after.id).Scan(&r.key, &r.id)
		if errors.Is(err, sql.ErrNoRows) {
			return failures, nil
		}
		if err != nil {
			return failures, err
		}
		after = r
		freed, settled, err := c.gcResolve(ctx, r, cutoff)
		if p != nil && freed > 0 {
			p.Reclaimed++
			p.ReclaimedBytes += freed
		}
		if !settled {
			failures++
			if p != nil {
				p.Problems++
			}
		}
	}
}

// RecoverGC resolves the claims a stopped collector left behind, before the
// listeners open. Each claim is rechecked on its own against every
// reference set and the grace period: a Block still collectable is unlinked
// and its index row dropped exactly as a collection would, while one that
// gained protection, lost its clock or is no longer old enough keeps its
// bytes and loses the claim. A claim whose removal cannot be made durable
// stays and the call refuses, so nothing unresolved is left behind a normal
// start. Without the bound data volume an outstanding claim is refused
// rather than left to a collector that may never come; with no claim there
// is nothing to resolve.
func (c Catalog) RecoverGC(ctx context.Context) error {
	if c.Store == nil {
		return errGCVolume
	}
	var pending int64
	if err := c.Store.db.QueryRowContext(ctx, "SELECT count(*) FROM gc_claims").Scan(&pending); err != nil {
		return err
	}
	if pending == 0 {
		return nil
	}
	if err := c.gcBound(ctx); err != nil {
		return err
	}
	failures, err := c.gcDrain(ctx, time.Now().Add(-GCGrace).Unix(), nil)
	if err != nil {
		return err
	}
	if failures > 0 {
		return fmt.Errorf("%w: %d of %d claims unsettled", ErrGCProblems, failures, pending)
	}
	return nil
}
