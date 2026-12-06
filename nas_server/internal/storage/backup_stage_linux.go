//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"time"

	"rag.local/nas/migrations"
)

// Page sizes of the stage scans: keyset pages of inventory rows, closed
// before any Block is opened, and of registry references. A page of
// structured payloads also ends at a byte bound.
const (
	restorePageObjects = 512
	restorePagePayload = 32 << 20
)

// restorePair is one identifier row of a two-column keyset scan.
type restorePair struct{ key, id string }

// sanitize drops from the stage every operational state the image captured
// that must not come back with it, resolves what recovery owns and
// rebuilds the pins and ledgers, in order:
//
//   - every token is revoked; the administrator reissues access;
//   - every unfinished session is ABORTED and no session keeps staging,
//     manifest parts or leases, so no Block protected only by an old
//     in-flight session is referenced by a resurrected one;
//   - the Block write journal is cleared and the image's pins are dropped;
//   - the image must be bound to the open volume;
//   - a pending lifecycle intent is completed by the existing recovery,
//     each in its own transaction as the daemon does;
//   - a collector's claim of an earlier generation is not resurrected, and
//     an indexed Block nothing holds whose file has since been removed
//     leaves the inventory under a claim the schema requires;
//   - the pins are rebuilt from the registry;
//   - every ledger is derived again.
func (r *restoreRun) sanitize(ctx context.Context, stage *sql.DB, live liveFacts) error {
	if err := r.phase(restorePhaseSanitize); err != nil {
		return err
	}
	tx, err := stage.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	for _, q := range []string{
		"UPDATE tokens SET revoked=1 WHERE revoked=0",
		"UPDATE sessions SET state='ABORTED' WHERE state IN ('CREATED','RESERVED','UPLOADING','VERIFYING')",
		"DELETE FROM staged_edges",
		"DELETE FROM staged_objects",
		"DELETE FROM manifest_parts",
		"DELETE FROM leases",
		"DELETE FROM block_intents",
		"DELETE FROM backup_pins",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return storageFailure("clearing the captured operational state", err)
		}
	}
	var volumeID string
	var layout int64
	err = tx.QueryRowContext(ctx, "SELECT id, layout_version FROM data_volume WHERE singleton=1").Scan(&volumeID, &layout)
	if errors.Is(err, sql.ErrNoRows) {
		return refuseImage("backup image is not bound to a data volume")
	}
	if err != nil {
		return storageFailure("reading the image volume binding", err)
	}
	if !live.bound || volumeID != live.volumeID || layout != 1 {
		return maintenanceError(JobErrVolume, "", "backup image is bound to another data volume", fmt.Errorf("%w: %w", ErrBackupInvalid, ErrVolume))
	}
	if err := tx.Commit(); err != nil {
		return reserveBusy(err)
	}
	stageStore := &Store{db: stage}
	for {
		var scope ScopeIntent
		err := stage.QueryRowContext(ctx, "SELECT storage_key,owner,repo_id,session_id,action FROM lifecycle_intents ORDER BY storage_key,repo_id,session_id LIMIT 1").Scan(&scope.Key, &scope.Owner, &scope.RepoID, &scope.SID, &scope.Action)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return storageFailure("reading the image lifecycle intent", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := stageStore.FinishLifecycle(ctx, scope); err != nil {
			return storageFailure("resolving a pending lifecycle intent", err)
		}
		r.p.Candidates++
		if err := r.emit(false); err != nil {
			return err
		}
	}
	tx, err = stage.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	if err := r.settleBlocks(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return reserveBusy(err)
	}
	if err := r.pin(ctx, stage); err != nil {
		return err
	}
	return stageStore.ReconcileAccounts(ctx)
}

// settleBlocks decides the indexed Blocks of the stage against the volume,
// with nothing held in the stage by then. A claim the collector of an
// earlier generation published is not resurrected: its Block keeps its index
// row while its file stands and loses both when the file is gone. An indexed
// Block nothing holds whose file has since been removed leaves the inventory
// under a claim, as the schema requires, so no later push skips its upload
// of it. Nothing is removed from the volume, and an entry of another type
// than a regular file is left for verification and repair.
func (r *restoreRun) settleBlocks(ctx context.Context, tx *sql.Tx) error {
	c := r.c
	afterKey, afterID := "", ""
	for {
		page, err := restorePairs(ctx, tx, "SELECT storage_key, id FROM gc_claims WHERE (storage_key, id) > (?, ?) ORDER BY storage_key, id LIMIT ?", afterKey, afterID, restorePageObjects)
		if err != nil {
			return storageFailure("reading the image collection claims", err)
		}
		if len(page) == 0 {
			break
		}
		afterKey, afterID = page[len(page)-1].key, page[len(page)-1].id
		for _, p := range page {
			present, err := c.blockPresent(p.key, p.id)
			if err != nil {
				return storageFailure("examining a claimed block", err)
			}
			if present {
				if _, err := tx.ExecContext(ctx, "DELETE FROM gc_claims WHERE storage_key=? AND id=?", p.key, p.id); err != nil {
					return storageFailure("releasing a captured claim", err)
				}
			} else if err := unindexClaimed(ctx, tx, p.key, p.id); err != nil {
				return err
			}
			r.p.Candidates++
		}
		if err := r.emit(false); err != nil {
			return err
		}
	}
	afterKey, afterID = "", ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := restorePairs(ctx, tx, "SELECT o.storage_key, o.id FROM objects o WHERE o.kind=1 AND (o.storage_key, o.id) > (?, ?) AND NOT ("+gcHeld+") ORDER BY o.storage_key, o.id LIMIT ?", afterKey, afterID, restorePageObjects)
		if err != nil {
			return storageFailure("reading the image inventory", err)
		}
		if len(page) == 0 {
			return nil
		}
		afterKey, afterID = page[len(page)-1].key, page[len(page)-1].id
		for _, p := range page {
			present, err := c.blockPresent(p.key, p.id)
			if err != nil {
				return storageFailure("examining an unreferenced block", err)
			}
			if present {
				continue
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO gc_claims(storage_key,id,claimed_sec) VALUES(?,?,?)", p.key, p.id, time.Now().Unix()); err != nil {
				return storageFailure("claiming an unbacked index row", err)
			}
			if err := unindexClaimed(ctx, tx, p.key, p.id); err != nil {
				return err
			}
			r.p.Candidates++
		}
		if err := r.emit(false); err != nil {
			return err
		}
	}
}

// unindexClaimed removes the index row of Block id under its claim, which
// takes the claim, the grace clock and the row's edges with it by the
// schema's cascade. Exactly one row must go.
func unindexClaimed(ctx context.Context, tx *sql.Tx, key, id string) error {
	res, err := tx.ExecContext(ctx, "DELETE FROM objects WHERE storage_key=? AND id=? AND kind=1", key, id)
	if err != nil {
		return storageFailure("removing an unbacked index row", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return storageFailure("removing an unbacked index row", err)
	} else if n != 1 {
		return refuseImage("backup image holds an index row the schema refuses to drop")
	}
	return nil
}

// blockPresent reports whether a regular file stands at the Block's name on
// the open volume. A missing directory chain or name is absent; an entry of
// another type counts as present, for verification and repair to judge.
func (c Catalog) blockPresent(key, id string) (bool, error) {
	dir, err := c.Volume.blockDir(key, id, false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer dir.Close()
	st, present, err := entryStat(dir, id)
	if err != nil || !present {
		return false, err
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFREG, nil
}

// restoreQuerier is what the stage scans read through: the stage pool, one
// of its transactions or the registry, each one statement at a time.
type restoreQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// restorePairs reads the identifier rows of a two-column query, from the
// stage pool, one of its transactions or the registry, and closes them.
func restorePairs(ctx context.Context, q restoreQuerier, query string, args ...any) ([]restorePair, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []restorePair
	for rows.Next() {
		var p restorePair
		if err := rows.Scan(&p.key, &p.id); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// restoreFirst answers the first row of a single-column query, or that
// there is none.
func restoreFirst(ctx context.Context, q restoreQuerier, query string, args ...any) (string, bool, error) {
	var id string
	err := q.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// pin rebuilds the stage's backup pins from the registry: every Block that
// a registered ready or pending backup depends on is pinned under that
// backup's identifier, so the collector of the restored generation honors
// the protection of backups newer than the image. A namespace the image
// does not know is entered detached, with the identifier the registry kept;
// none is ever reassigned to an account, and a known one is left as it is.
// The image's own pins were dropped earlier; the registry is the whole truth.
func (r *restoreRun) pin(ctx context.Context, stage *sql.DB) error {
	reg, err := openBackupRegistry(ctx, r.c)
	if err != nil {
		return storageFailure("opening the backup registry", err)
	}
	defer reg.Close()
	afterBackup := ""
	for {
		backup, ok, err := restoreFirst(ctx, reg.db, "SELECT id FROM entries WHERE id>? AND state IN ('ready','pending') ORDER BY id LIMIT 1", afterBackup)
		if err != nil {
			return storageFailure("reading the backup registry", err)
		}
		if !ok {
			return nil
		}
		if err := reg.verifyRefs(ctx, backup); err != nil {
			return err
		}
		afterBackup = backup
		afterKey, afterID := "", ""
		for {
			page, err := restorePairs(ctx, reg.db, "SELECT storage_key, id FROM refs WHERE backup_id=? AND (storage_key, id) > (?, ?) ORDER BY storage_key, id LIMIT ?", backup, afterKey, afterID, restorePageObjects)
			if err != nil {
				return storageFailure("reading the backup registry references", err)
			}
			if len(page) == 0 {
				break
			}
			afterKey, afterID = page[len(page)-1].key, page[len(page)-1].id
			if err := r.pinPage(ctx, stage, backup, page); err != nil {
				return err
			}
			r.p.Scanned += int64(len(page))
			if err := r.emit(false); err != nil {
				return err
			}
		}
	}
}

// pinPage writes one page of a backup's references into the stage in one
// transaction.
func (r *restoreRun) pinPage(ctx context.Context, stage *sql.DB, backup string, page []restorePair) error {
	tx, err := stage.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	for _, p := range page {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO namespaces(storage_key, username) VALUES(?, NULL)", p.key); err != nil {
			return storageFailure("entering a preserved namespace", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO backup_pins(backup_id, storage_key, id) VALUES(?,?,?)", backup, p.key, p.id); err != nil {
			return storageFailure("pinning a registered backup's block", err)
		}
	}
	return reserveBusy(tx.Commit())
}

// validate proves the stage against itself and the volume before anything
// live changes: every retained commit's references, every Block a retained
// snapshot holds, and the whole stage's integrity, foreign keys and ledgers.
func (r *restoreRun) validate(ctx context.Context, stage *sql.DB, stagePath string, live liveFacts) error {
	if err := r.inventory(ctx, stage); err != nil {
		return err
	}
	if err := r.blocks(ctx, stage); err != nil {
		return err
	}
	return r.check(ctx, stage, stagePath, live)
}

// inventory proves every retained commit's references inside the stage:
// each member row is an identical inventory row, each root is a Tree member,
// each edge of a member names a member of the same commit with the edge's
// kind and Block length, and each structured member hashes to its
// identifier with exactly the edges it declares. Rows are paged and closed
// before the next page; memory stays bounded by a page of payloads.
func (r *restoreRun) inventory(ctx context.Context, stage *sql.DB) error {
	if err := r.phase(restorePhaseInventory); err != nil {
		return err
	}
	s := &Store{db: stage}
	for _, q := range []struct{ reason, sql string }{
		{"a repository HEAD is not a retained commit", `SELECT r.id FROM repositories r WHERE r.head IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM commits c WHERE c.repo_id=r.id AND c.id=r.head AND c.retained=1) LIMIT 1`},
		{"a retained commit has the wrong owner namespace", `SELECT c.id FROM commits c JOIN repositories r ON r.id=c.repo_id
			LEFT JOIN namespaces n ON n.storage_key=c.storage_key WHERE c.retained=1 AND n.username IS NOT r.owner LIMIT 1`},
		{"a retained snapshot lacks its own Commit object", `SELECT c.id FROM commits c WHERE c.retained=1 AND NOT EXISTS (
			SELECT 1 FROM snapshot_objects s WHERE s.repo_id=c.repo_id AND s.commit_id=c.id AND s.id=c.id AND s.kind=4 AND s.storage_key=c.storage_key) LIMIT 1`},
		{"a retained commit's root differs from its Commit object", `SELECT c.id FROM commits c WHERE c.retained=1 AND NOT EXISTS (
			SELECT 1 FROM object_edges e WHERE e.storage_key=c.storage_key AND e.source=c.id AND e.ordinal=0 AND e.target=c.root AND e.kind=3) LIMIT 1`},
		{"a snapshot member does not match its inventory row", `SELECT s.id FROM snapshot_objects s
			JOIN commits c ON c.repo_id=s.repo_id AND c.id=s.commit_id AND c.retained=1
			JOIN objects o ON o.storage_key=s.storage_key AND o.id=s.id
			WHERE s.storage_key<>c.storage_key OR o.kind<>s.kind OR o.size_bytes<>s.size_bytes LIMIT 1`},
		{"a retained commit has no root Tree in its snapshot", `SELECT c.id FROM commits c WHERE c.retained=1 AND NOT EXISTS (
			SELECT 1 FROM snapshot_objects s WHERE s.repo_id=c.repo_id AND s.commit_id=c.id AND s.id=c.root AND s.kind=3) ORDER BY c.id LIMIT 1`},
	} {
		id, found, err := restoreFirst(ctx, stage, q.sql)
		if err != nil {
			return storageFailure("checking the image inventory", err)
		}
		if found {
			return refuseImage(q.reason + ": " + id)
		}
	}
	afterRepo, afterCommit := "", ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		commits, err := restorePairs(ctx, stage, "SELECT repo_id, id FROM commits WHERE retained=1 AND (repo_id, id) > (?, ?) ORDER BY repo_id, id LIMIT ?", afterRepo, afterCommit, restorePageObjects)
		if err != nil {
			return storageFailure("listing retained commits", err)
		}
		if len(commits) == 0 {
			break
		}
		afterRepo, afterCommit = commits[len(commits)-1].key, commits[len(commits)-1].id
		for _, cm := range commits {
			source, found, err := restoreFirst(ctx, stage, `SELECT e.source FROM snapshot_objects o
				JOIN object_edges e ON e.storage_key=o.storage_key AND e.source=o.id
				LEFT JOIN snapshot_objects t ON t.repo_id=o.repo_id AND t.commit_id=o.commit_id AND t.storage_key=o.storage_key AND t.id=e.target
				WHERE o.repo_id=? AND o.commit_id=?
				AND (t.id IS NULL OR t.kind<>e.kind OR (e.kind=1 AND e.expected_length IS NOT t.size_bytes))
				ORDER BY e.source LIMIT 1`, cm.key, cm.id)
			if err != nil {
				return storageFailure("checking a retained commit's edges", err)
			}
			if found {
				return refuseImage("an edge of a retained snapshot does not name a matching member: " + source)
			}
			r.p.Scanned++
		}
		if err := r.emit(false); err != nil {
			return err
		}
	}
	afterKey, afterID := "", ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := r.structuredPage(ctx, stage, afterKey, afterID)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		afterKey, afterID = page[len(page)-1].key, page[len(page)-1].rec.ID
		for _, o := range page {
			if err := r.structured(ctx, s, o.key, o.rec); err != nil {
				return err
			}
			r.p.Scanned++
			r.p.Bytes += o.rec.Size
			r.unreported += o.rec.Size
		}
		if err := r.emit(false); err != nil {
			return err
		}
	}
}

// restoreObject is a structured inventory object with its namespace.
type restoreObject struct {
	key string
	rec ObjectRecord
}

// structuredPage reads the next page of structured objects that a retained
// snapshot holds, after the cursor, cut at a byte bound; the rows are
// closed before it returns.
func (r *restoreRun) structuredPage(ctx context.Context, stage *sql.DB, afterKey, afterID string) ([]restoreObject, error) {
	rows, err := stage.QueryContext(ctx, `SELECT o.storage_key, o.id, o.kind, o.size_bytes, o.payload FROM objects o WHERE o.kind<>1 AND (o.storage_key, o.id) > (?, ?)
		AND EXISTS (SELECT 1 FROM snapshot_objects s JOIN commits c ON c.repo_id=s.repo_id AND c.id=s.commit_id AND c.retained=1
			WHERE s.storage_key=o.storage_key AND s.id=o.id)
		ORDER BY o.storage_key, o.id LIMIT ?`, afterKey, afterID, restorePageObjects)
	if err != nil {
		return nil, storageFailure("listing retained structured objects", err)
	}
	defer rows.Close()
	var page []restoreObject
	var bytes int64
	for rows.Next() {
		var o restoreObject
		if err := rows.Scan(&o.key, &o.rec.ID, &o.rec.Kind, &o.rec.Size, &o.rec.Payload); err != nil {
			return nil, storageFailure("listing retained structured objects", err)
		}
		page = append(page, o)
		if bytes += o.rec.Size; bytes >= restorePagePayload {
			break
		}
	}
	return page, errors.Join(rows.Err(), rows.Close())
}

// structured requires one structured inventory object to be its identifier's
// canonical bytes and to carry exactly the edges those bytes declare.
func (r *restoreRun) structured(ctx context.Context, s *Store, key string, rec ObjectRecord) error {
	edges, err := PrepareMetadata(rec)
	if err != nil {
		return refuseImage("a retained structured object is not its identifier's bytes: " + rec.ID)
	}
	stored, err := s.objectEdges(ctx, key, rec.ID)
	if err != nil {
		return storageFailure("reading a structured object's edges", err)
	}
	if !sameEdges(edges, stored) {
		return refuseImage("a retained structured object's edges differ from its bytes: " + rec.ID)
	}
	return nil
}

// blocks hashes every Block that a retained snapshot holds against its
// identifier on the open volume, streamed, by descriptor, without following
// a symlink. A Block that is absent, of another type or length, or of other
// bytes refuses the image; a volume in doubt or a cancelled context ends the
// scan. The rows of a page are closed before any file is opened.
func (r *restoreRun) blocks(ctx context.Context, stage *sql.DB) error {
	if err := r.phase(restorePhaseBlocks); err != nil {
		return err
	}
	afterKey, afterID := "", ""
	for {
		rows, err := stage.QueryContext(ctx, `SELECT o.storage_key, o.id, o.size_bytes FROM objects o WHERE o.kind=1 AND (o.storage_key, o.id) > (?, ?)
			AND EXISTS (SELECT 1 FROM snapshot_objects s JOIN commits c ON c.repo_id=s.repo_id AND c.id=s.commit_id AND c.retained=1
				WHERE s.storage_key=o.storage_key AND s.id=o.id AND s.kind=1)
			ORDER BY o.storage_key, o.id LIMIT ?`, afterKey, afterID, restorePageObjects)
		if err != nil {
			return storageFailure("listing the Blocks of retained snapshots", err)
		}
		var page []verifyObject
		for rows.Next() {
			var o verifyObject
			if err := rows.Scan(&o.key, &o.id, &o.size); err != nil {
				rows.Close()
				return storageFailure("listing the Blocks of retained snapshots", err)
			}
			page = append(page, o)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return storageFailure("listing the Blocks of retained snapshots", err)
		}
		if len(page) == 0 {
			return nil
		}
		afterKey, afterID = page[len(page)-1].key, page[len(page)-1].id
		for _, o := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			problem, err := r.c.examineBlock(ctx, o, true)
			if err != nil {
				return err
			}
			if problem != nil {
				return maintenanceError(problem.code(), problem.id, "a retained snapshot's "+problem.String(), errors.Join(ErrVerifyProblems, ErrBackupInvalid))
			}
			r.p.Scanned++
			r.p.Bytes += o.size
			r.unreported += o.size
			if err := r.emit(false); err != nil {
				return err
			}
		}
	}
}

// check requires the stage to be whole and quiet: integrity_check says ok,
// foreign_key_check nothing, no operational row of the kinds the restore
// dropped remains, every retained commit has its repository, every ledger
// equals its derivation, the volume binding is the live one and the schema
// the latest.
func (r *restoreRun) check(ctx context.Context, stage *sql.DB, stagePath string, live liveFacts) error {
	if err := r.phase(restorePhaseCheck); err != nil {
		return err
	}
	lines, violations, err := (&Store{path: stagePath}).integrityCheck(ctx)
	if err != nil {
		return storageFailure("checking the restore stage", err)
	}
	if len(lines) != 1 || lines[0] != "ok" || violations > 0 {
		return refuseImage(fmt.Sprintf("restore stage failed integrity_check with %d foreign key violations; first line: %s", violations, firstLine(lines)))
	}
	for _, q := range []struct{ what, sql string }{
		{"an unfinished session", "SELECT 'x' FROM sessions WHERE state IN ('CREATED','RESERVED','UPLOADING','VERIFYING') LIMIT 1"},
		{"a lease", "SELECT 'x' FROM leases LIMIT 1"},
		{"staged data", "SELECT 'x' FROM staged_objects LIMIT 1"},
		{"a manifest part", "SELECT 'x' FROM manifest_parts LIMIT 1"},
		{"a Block write journal entry", "SELECT 'x' FROM block_intents LIMIT 1"},
		{"a collection claim", "SELECT 'x' FROM gc_claims LIMIT 1"},
		{"a pending lifecycle intent", "SELECT 'x' FROM lifecycle_intents LIMIT 1"},
		{"a live token", "SELECT 'x' FROM tokens WHERE revoked=0 LIMIT 1"},
		{"a retained commit without its repository", "SELECT 'x' FROM commits c WHERE c.retained=1 AND NOT EXISTS (SELECT 1 FROM repositories r WHERE r.id=c.repo_id) LIMIT 1"},
	} {
		_, found, err := restoreFirst(ctx, stage, q.sql)
		if err != nil {
			return storageFailure("checking the restore stage", err)
		}
		if found {
			return refuseImage("restore stage still holds " + q.what)
		}
	}
	if err := (&Store{db: stage}).eachAccount(ctx, func(key, _ string) error {
		want, got, err := expectedLedger(ctx, stage, key)
		if err != nil {
			return storageFailure("deriving a restored ledger", err)
		}
		if skewed(want, got) {
			return maintenanceError(JobErrLedger, "", "a restored ledger differs from its references", ErrBackupInvalid)
		}
		return nil
	}); err != nil {
		return err
	}
	var version, application int64
	if err := stage.QueryRowContext(ctx, "SELECT application_id, user_version FROM pragma_application_id, pragma_user_version").Scan(&application, &version); err != nil {
		return storageFailure("reading the stage schema version", err)
	}
	if version != migrations.Latest || application != ragApplicationID {
		return refuseImage("backup image was written by another schema version")
	}
	var volumeID string
	var layout int64
	if err := stage.QueryRowContext(ctx, "SELECT id, layout_version FROM data_volume WHERE singleton=1").Scan(&volumeID, &layout); err != nil {
		return storageFailure("reading the stage volume binding", err)
	}
	if !live.bound || volumeID != live.volumeID || layout != 1 {
		return maintenanceError(JobErrVolume, "", "backup image is bound to another data volume", fmt.Errorf("%w: %w", ErrBackupInvalid, ErrVolume))
	}
	return nil
}
