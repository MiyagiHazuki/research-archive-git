//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/migrations"
	"rag.local/nas/pkg/adminapi"
)

// Phases of a database restore as its job record shows them. The switch is
// silent: from acquiring the sole metadata connection until the restored
// generation is live no checkpoint is written, so a crash never leaves a
// restore that already committed looking interrupted, and one that did not
// commit still shows the record of the old generation.
const (
	restorePhaseStage     = "restore_stage"
	restorePhaseInventory = "restore_inventory"
	restorePhaseBlocks    = "restore_blocks"
	restorePhaseSanitize  = "restore_sanitize"
	restorePhaseCheck     = "restore_check"
	restorePhaseSwitch    = "restore_switch"
)

const (
	// restoreStagePrefix names the private stage image of one restore job
	// beside the live database, on the metadata device, so that the final
	// replacement writes into the same filesystem and inode and a leftover
	// names the job that wrote it.
	restoreStagePrefix = ".restore-stage-"
	// restoreReportBytes and restoreReportEvery bound the work between two
	// checkpoints of a streamed copy or hash.
	restoreReportBytes int64 = 32 << 20
	restoreReportEvery       = time.Second
	// restoreConfirmTimeout bounds the checks and the checkpoint that settle
	// the outcome once the replacement committed, on a context of their own.
	restoreConfirmTimeout = 2 * time.Minute
)

// ErrRestoreStage reports a stage entry that is not the daemon's own private
// regular file: a symlink, a hard link, another owner or a mode that grants
// anything to group or other. Startup fails closed on it.
var ErrRestoreStage = errors.New("restore stage entry is not a private regular file of the daemon")

// restoreStagePath is the stage of job jobID beside the database at dbPath.
func restoreStagePath(dbPath, jobID string) string { return dbPath + restoreStagePrefix + jobID }

// RestoreBackup replaces the live metadata database with the verified image
// of backupID, in place, as job jobID. The caller holds the daemon's
// exclusive maintenance admission: nothing else touches the metadata or the
// volume while it runs. The image is verified by the backup registry
// (withVerifiedBackup) and copied through the SQLite backup API into a
// private stage file beside the live database, on the metadata device,
// whose space reserveBackupSpace admits first. The stage then becomes a
// database of the live kind (WAL, synchronous FULL, the live page size, the
// latest schema, bound to the open volume) and is cleaned of everything the
// old generation captured that must not come back: every token is revoked,
// every unfinished session is ABORTED with its staging, manifest and leases
// gone, the Block write journal and the backup pins are cleared, a pending
// lifecycle intent is completed by the existing recovery, a collector's
// claim is resolved against the volume, and an indexed Block nothing holds
// whose file has since been removed leaves the inventory so no later push
// skips its upload. The pins are rebuilt from the registry, union of every
// registered READY or PENDING backup, with detached namespace rows for
// identifiers the image does not know. Every retained commit is then proven
// against the inventory and the volume (edges, structured payloads, and a
// streamed hash of each Block), and the stage passes integrity_check,
// foreign_key_check and the ledger derivation before anything live changes.
//
// The switch, inside withRestoreCutover, takes the pool's sole connection,
// attaches the stage and, in one write transaction, carries over the live
// job history, the audit trail and the schedule binding, stamps
// restore_generation with the job and ends the restore's own job record as
// done. The stage is then copied over main through the backup API from a
// dedicated read connection: one destination transaction committed with
// FULL durability, so the file is the old database or the new one whatever
// interrupts it, and the record the new generation carries says the restore
// completed. The job manager's own FinishJob finds that record and accepts
// it. A failure, or a cancellation before the replacement begins, leaves the
// live database as it was; the stage file is removed in either case.
//
// The progress callback receives checkpoints while the stage is built and
// verified, and never while the live connection is held. Bytes counts the
// image copied and the Blocks hashed; Scanned counts the objects examined;
// Candidates the operational rows resolved. A failure is a MaintenanceError
// of a fixed code: refused with ErrBackupInvalid for an image that does not
// stand verification, object_missing or object_corrupt for a Block, volume
// for the volume or its binding, storage for I/O, ledger for a skewed
// ledger; the callback's own error comes back unchanged.
func (c Catalog) RestoreBackup(ctx context.Context, jobID, backupID string, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error) {
	p := adminapi.MaintenanceProgress{Phase: restorePhaseStage}
	if report == nil {
		report = func(adminapi.MaintenanceProgress) error { return nil }
	}
	r := &restoreRun{c: c, jobID: jobID, p: p, report: report}
	stop := func(err error) (adminapi.MaintenanceProgress, error) { return unwrapped(r.p, "restore stopped", err) }
	if c.Store == nil {
		return stop(errNoStore)
	}
	if !validJobID(jobID) {
		return stop(transaction.ErrInvalid)
	}
	if c.Volume == nil {
		return stop(maintenanceError(JobErrVolume, "", ErrNoDataVolume.Error(), ErrNoDataVolume))
	}
	if err := c.requireVolume(ctx); err != nil {
		return stop(err)
	}
	err := c.withVerifiedBackup(ctx, backupID, r.imageProgress, func(imagePath string) error {
		return r.restore(ctx, imagePath)
	})
	if err == nil {
		r.p.Phase = MaintenancePhaseDone
	}
	return stop(err)
}

// restoreRun is one restore in progress: its catalog, its job, the running
// progress and the checkpoint pacing.
type restoreRun struct {
	c          Catalog
	jobID      string
	p          adminapi.MaintenanceProgress
	report     func(adminapi.MaintenanceProgress) error
	since      time.Time
	unreported int64
}

// emit writes a checkpoint at a phase boundary or once a bounded amount of
// work has passed since the last one. The callback's own error comes back as
// reportError.
func (r *restoreRun) emit(force bool) error {
	if !force && time.Since(r.since) < restoreReportEvery && r.unreported < restoreReportBytes {
		return nil
	}
	r.since, r.unreported = time.Now(), 0
	if err := r.report(r.p); err != nil {
		return reportError{err}
	}
	return nil
}

// phase enters a phase and reports it.
func (r *restoreRun) phase(phase string) error {
	r.p.Phase = phase
	return r.emit(true)
}

// imageProgress forwards the image verification's own checkpoints.
func (r *restoreRun) imageProgress(q adminapi.MaintenanceProgress) error {
	if q.Phase != "" {
		r.p.Phase = q.Phase
	}
	r.p.Scanned, r.p.Bytes = max(r.p.Scanned, q.Scanned), max(r.p.Bytes, q.Bytes)
	if err := r.report(r.p); err != nil {
		return reportError{err}
	}
	return nil
}

// restore runs the whole work on the verified image at imagePath, with the
// stage removed again whichever way it ends.
func (r *restoreRun) restore(ctx context.Context, imagePath string) error {
	c := r.c
	info, err := os.Stat(imagePath)
	if err != nil {
		return storageFailure("sizing the backup image", err)
	}
	if info.Size() > math.MaxInt64/4 {
		return maintenanceError(JobErrStorage, "", "backup image size is out of range", nil)
	}
	// The stage image, the stage's own log and the live log that receives the
	// finished stage all live on the metadata device.
	want := uint64(3*info.Size()) + (64 << 20)
	dir, err := os.Open(filepath.Dir(c.Store.path))
	if err != nil {
		return storageFailure("opening the metadata directory", err)
	}
	defer dir.Close()
	release, err := c.reserveBackupSpace(ctx, dir, want)
	if err != nil {
		return maintenanceError(JobErrVolume, "", "restore staging space: "+failureClass(err), fmt.Errorf("%w: %w", ErrVolume, err))
	}
	defer release()
	live, err := c.liveFacts(ctx)
	if err != nil {
		return err
	}
	stagePath := restoreStagePath(c.Store.path, r.jobID)
	if err := c.clearStage(stagePath); err != nil {
		return err
	}
	// A leftover stage is harmless to the next restore, which clears it; the
	// restored database stands regardless, so removal is not reported.
	defer c.removeStage(stagePath)
	if err := prepareFile(stagePath); err != nil {
		return storageFailure("creating the restore stage", err)
	}
	stage, err := openStage(stagePath)
	if err != nil {
		return storageFailure("opening the restore stage", err)
	}
	defer stage.Close()
	if err := r.copyImage(ctx, stage, imagePath, live); err != nil {
		return err
	}
	if err := r.sanitize(ctx, stage, live); err != nil {
		return err
	}
	if err := r.validate(ctx, stage, stagePath, live); err != nil {
		return err
	}
	return r.cutover(ctx, stagePath)
}

// liveFacts is what the live database contributes to the stage: its page
// size, which the backup API requires the stage to share, and the volume
// the metadata is bound to, which the image must name too.
type liveFacts struct {
	pageSize int64
	volumeID string
	layout   int64
	bound    bool
}

func (c Catalog) liveFacts(ctx context.Context) (liveFacts, error) {
	var f liveFacts
	if err := c.Store.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&f.pageSize); err != nil {
		return f, storageFailure("reading the live page size", err)
	}
	id, layout, bound, err := c.Store.volumeBinding(ctx)
	if err != nil {
		return f, storageFailure("reading the live volume binding", err)
	}
	f.volumeID, f.layout, f.bound = id, layout, bound
	return f, nil
}

// copyImage fills the fresh stage from the verified image through the
// backup API, reporting the bytes copied, and then makes the stage a
// database of the live kind: WAL with FULL durability, the live page size
// and the latest schema. An image one version back is migrated inside the
// stage, by the daemon's own migration, before anything else examines it;
// the image connection is read-only and the source file is never written.
func (r *restoreRun) copyImage(ctx context.Context, stage *sql.DB, imagePath string, live liveFacts) error {
	if err := r.phase(restorePhaseStage); err != nil {
		return err
	}
	image, err := openImmutableImage(imagePath)
	if err != nil {
		return storageFailure("opening the backup image", err)
	}
	defer image.Close()
	src, err := image.Conn(ctx)
	if err != nil {
		return storageFailure("opening the backup image connection", err)
	}
	defer src.Close()
	dst, err := stage.Conn(ctx)
	if err != nil {
		return storageFailure("opening the restore stage connection", err)
	}
	var copied int64
	err = copySQLite(ctx, dst, src, func(cumulative int64) error {
		// The hook reports cumulative bytes; only the delta is new work.
		if cumulative > copied {
			r.p.Bytes += cumulative - copied
			r.unreported += cumulative - copied
			copied = cumulative
		}
		return r.emit(false)
	})
	// The stage admits one connection at a time and the migration below runs
	// on the pool: the borrowed connection goes back first, whichever way
	// the copy ended.
	dst.Close()
	if err != nil {
		return storageFailure("copying the backup image into the stage", err)
	}
	var mode string
	var sync, fk, pageSize int64
	if err := stage.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return storageFailure("reading the stage journal mode", err)
	}
	if !strings.EqualFold(mode, "wal") {
		if err := stage.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
			return storageFailure("setting the stage journal mode", err)
		}
		if !strings.EqualFold(mode, "wal") {
			return maintenanceError(JobErrStorage, "", "restore stage did not enter WAL mode", nil)
		}
	}
	for _, q := range []struct {
		name, pragma string
		dst          *int64
	}{
		{"synchronous", "PRAGMA synchronous", &sync},
		{"foreign keys", "PRAGMA foreign_keys", &fk},
		{"page size", "PRAGMA page_size", &pageSize},
	} {
		if err := stage.QueryRowContext(ctx, q.pragma).Scan(q.dst); err != nil {
			return storageFailure("reading the stage "+q.name, err)
		}
	}
	if sync != 2 {
		if err := stage.QueryRowContext(ctx, "PRAGMA synchronous=FULL").Scan(&sync); err != nil {
			return storageFailure("setting the stage durability", err)
		}
		if sync != 2 {
			return maintenanceError(JobErrStorage, "", "restore stage did not accept FULL durability", nil)
		}
	}
	if fk != 1 {
		return maintenanceError(JobErrStorage, "", "restore stage does not enforce foreign keys", nil)
	}
	if pageSize != live.pageSize {
		return refuseImage("backup image page size differs from the live database")
	}
	stamp, err := readImageVersion(ctx, stage)
	if err != nil {
		return storageFailure("reading the stage schema version", err)
	}
	if err := stamp.registered(); err != nil {
		return err
	}
	if stamp.version != migrations.Latest {
		// Only the private stage is migrated, with the daemon's own steps, so
		// the sanitize pass, the validation and the cutover all see the live
		// schema; the image the registry holds stays as it was written.
		if err := (&Store{db: stage}).migrate(ctx); err != nil {
			return storageFailure("migrating the restore stage", err)
		}
	}
	if stamp, err = readImageVersion(ctx, stage); err != nil {
		return storageFailure("reading the stage schema version", err)
	}
	return stamp.current()
}

// cutover is the final replacement, under the daemon's restore cutover: the
// sole metadata connection is taken inside it and released before it
// returns, and nothing is reported while it is held.
func (r *restoreRun) cutover(ctx context.Context, stagePath string) error {
	r.p.Phase = restorePhaseSwitch
	return r.c.withRestoreCutover(ctx, func() error {
		conn, err := r.c.Store.db.Conn(ctx)
		if err != nil {
			return storageFailure("acquiring the metadata connection", err)
		}
		defer conn.Close()
		return r.transplant(ctx, conn, stagePath)
	})
}

// transplant carries the operational tables of the live database into the
// attached stage inside one write transaction on the sole metadata
// connection, then replaces main with the finished stage through the online
// backup API: one destination transaction, committed with the connection's
// FULL durability, so the file is the old database or the new one whatever
// interrupts it. No pool call and no report happens here.
func (r *restoreRun) transplant(ctx context.Context, conn *sql.Conn, stagePath string) error {
	var mode string
	var sync int
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return storageFailure("reading the live journal mode", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&sync); err != nil {
		return storageFailure("reading the live durability", err)
	}
	if !strings.EqualFold(mode, "wal") || sync != 2 {
		return maintenanceError(JobErrStorage, "", "live metadata connection is not WAL with FULL durability", nil)
	}
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS stage", stagePath); err != nil {
		return storageFailure("attaching the restore stage", err)
	}
	attached := true
	defer func() {
		if attached {
			// The transaction is over by now; the detach only releases the file.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "DETACH DATABASE stage")
		}
	}()
	if err := r.carry(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "DETACH DATABASE stage"); err != nil {
		return storageFailure("detaching the restore stage", err)
	}
	attached = false
	// The last point where a cancellation still leaves everything as it was.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.replace(ctx, conn, stagePath); err != nil {
		return err
	}
	// The replacement filled the live log; a checkpoint keeps it bounded. A
	// busy outcome is left to the next one. The outcome is settled, so the
	// checkpoint waits for no caller.
	checkpoint, cancelCheckpoint := context.WithTimeout(context.Background(), restoreConfirmTimeout)
	defer cancelCheckpoint()
	_, _ = conn.ExecContext(checkpoint, "PRAGMA wal_checkpoint(PASSIVE)")
	return nil
}

// carry moves the job history, the audit trail and the schedule binding of
// the live database into the stage and ends the restore's own job record
// there, so the record the restored generation carries says the restore
// completed whatever happens to the process afterwards. The registry
// binding is the live one; the image's is not brought back.
func (r *restoreRun) carry(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	for _, q := range []struct{ what, sql string }{
		{"clearing the staged job history", "DELETE FROM stage.jobs"},
		{"copying the job history", `INSERT INTO stage.jobs(id,action,state,user,started_ns,finished_ns,cancel_requested,phase,scanned,bytes,candidates,candidate_bytes,reclaimed,reclaimed_bytes,problems,error)
			SELECT id,action,state,user,started_ns,finished_ns,cancel_requested,phase,scanned,bytes,candidates,candidate_bytes,reclaimed,reclaimed_bytes,problems,error FROM main.jobs`},
		{"clearing the staged audit trail", "DELETE FROM stage.admin_audit"},
		{"copying the audit trail", `INSERT INTO stage.admin_audit(time_ns,uid,gid,action,target,outcome,cutover_event)
			SELECT time_ns,uid,gid,action,target,outcome,cutover_event FROM main.admin_audit`},
	} {
		if _, err := tx.ExecContext(ctx, q.sql); err != nil {
			return storageFailure(q.what, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE stage.backup_control SET
		registry_id=(SELECT registry_id FROM main.backup_control WHERE singleton=1),
		next_due_ns=(SELECT next_due_ns FROM main.backup_control WHERE singleton=1),
		restore_generation=? WHERE singleton=1`, r.jobID); err != nil {
		return storageFailure("binding the restored schedule", err)
	}
	final := r.p
	final.Phase = MaintenancePhaseDone
	// The record must be the manager's own: the job this worker runs, still
	// running. Without a row, or with one of another action or an ended
	// state, the caller is not that worker and nothing is published.
	var action, state string
	err = tx.QueryRowContext(ctx, "SELECT action, state FROM main.jobs WHERE id=?", r.jobID).Scan(&action, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return maintenanceError(JobErrStorage, "", "restore job is not recorded in the live database", nil)
	}
	if err != nil {
		return storageFailure("reading the restore record", err)
	}
	if action != ActionBackupRestore || state != JobRunning {
		return maintenanceError(JobErrStorage, "", "live job record is not a running restore", nil)
	}
	done, err := tx.ExecContext(ctx, `UPDATE stage.jobs SET state='done', finished_ns=?, cancel_requested=0, phase=?, scanned=?, bytes=?, candidates=?, candidate_bytes=?, reclaimed=?, reclaimed_bytes=?, problems=?, error=''
		WHERE id=? AND state='running'`, time.Now().UnixNano(), final.Phase, final.Scanned, final.Bytes, final.Candidates, final.CandidateBytes, final.Reclaimed, final.ReclaimedBytes, final.Problems, r.jobID)
	if err != nil {
		return storageFailure("ending the restore record", err)
	}
	if n, err := done.RowsAffected(); err != nil {
		return storageFailure("ending the restore record", err)
	} else if n != 1 {
		return maintenanceError(JobErrStorage, "", "restore job record left RUNNING during the switch", nil)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA stage.foreign_key_check")
	if err != nil {
		return storageFailure("checking the attached stage", err)
	}
	violations := 0
	for rows.Next() {
		violations++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return storageFailure("checking the attached stage", err)
	}
	if violations > 0 {
		return refuseImage("restore stage has dangling references")
	}
	if err := tx.Commit(); err != nil {
		return reserveBusy(err)
	}
	return nil
}

// replace copies the finished stage over main through the online backup API
// from a dedicated read connection. The copy is one destination transaction:
// a failure, or a cancellation its progress hook notices between steps,
// rolls it back and leaves the live database as it was. A cancellation that
// lands after the last step cannot undo the commit; the confirmation then
// runs on a context of its own and a committed generation is reported as
// the success it is, so the record the manager keeps matches the database.
func (r *restoreRun) replace(ctx context.Context, conn *sql.Conn, stagePath string) error {
	src, err := openStage(stagePath)
	if err != nil {
		return storageFailure("opening the restore stage for replacement", err)
	}
	defer src.Close()
	reader, err := src.Conn(ctx)
	if err != nil {
		return storageFailure("opening the restore stage connection", err)
	}
	defer reader.Close()
	err = copySQLite(ctx, conn, reader, func(int64) error { return ctx.Err() })
	if err != nil {
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			return storageFailure("replacing the metadata database", err)
		}
		// Canceled during the copy: committed or rolled back, never half.
		// confirm decides which, on a context the cancellation does not reach.
		if cerr := r.confirm(conn); cerr != nil {
			return storageFailure("replacing the metadata database", err)
		}
		return nil
	}
	return r.confirm(conn)
}

// confirm proves the live file now carries the restored generation: the
// generation stamp, the schema, the durability, the restore's own record,
// and that the pages are whole and reference nothing dangling. It runs on
// a bounded context of its own: once the replacement committed, the
// outcome is settled and a canceled caller must still learn it truly.
func (r *restoreRun) confirm(conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), restoreConfirmTimeout)
	defer cancel()
	var generation, mode string
	var version, sync int64
	if err := conn.QueryRowContext(ctx, "SELECT restore_generation FROM backup_control WHERE singleton=1").Scan(&generation); err != nil {
		return storageFailure("reading the restored generation", err)
	}
	if generation != r.jobID {
		return maintenanceError(JobErrStorage, "", "restored database does not carry the restore generation", nil)
	}
	for _, q := range []struct {
		name, pragma string
		dst          any
	}{
		{"schema version", "PRAGMA user_version", &version},
		{"durability", "PRAGMA synchronous", &sync},
		{"journal mode", "PRAGMA journal_mode", &mode},
	} {
		if err := conn.QueryRowContext(ctx, q.pragma).Scan(q.dst); err != nil {
			return storageFailure("reading the restored "+q.name, err)
		}
	}
	if version != migrations.Latest || sync != 2 || !strings.EqualFold(mode, "wal") {
		return maintenanceError(JobErrStorage, "", "restored database does not stand as the live kind", nil)
	}
	for _, pragma := range []string{"PRAGMA foreign_key_check", diagnoseIntegrityPragma} {
		rows, err := conn.QueryContext(ctx, pragma)
		if err != nil {
			return storageFailure("checking the restored database", err)
		}
		var first string
		n := 0
		fk := pragma == "PRAGMA foreign_key_check"
		for rows.Next() {
			n++
			if n == 1 && !fk {
				if err := rows.Scan(&first); err != nil {
					rows.Close()
					return storageFailure("checking the restored database", err)
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return storageFailure("checking the restored database", err)
		}
		if fk && n > 0 || !fk && (n != 1 || first != "ok") {
			return maintenanceError(JobErrStorage, "", "restored database failed its integrity check", nil)
		}
	}
	var state string
	err := conn.QueryRowContext(ctx, "SELECT state FROM jobs WHERE id=?", r.jobID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != JobDone) {
		return maintenanceError(JobErrStorage, "", "restored database does not record the restore as done", nil)
	}
	if err != nil {
		return storageFailure("reading the restore record", err)
	}
	return nil
}

// openStage opens the stage as the daemon opens its own database: foreign
// keys on, WAL with FULL durability and immediate write transactions, one
// connection at a time.
func openStage(path string) (*sql.DB, error) {
	db, err := openMetadataFile(path, "_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_busy_timeout=5000&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// openReadonly opens a verified image for reading only.
func openReadonly(path string) (*sql.DB, error) {
	db, err := openMetadataFile(path, "mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func openMetadataFile(path, query string) (*sql.DB, error) {
	if path == "" {
		return nil, errors.New("empty metadata database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: query}
	return sql.Open("sqlite3", u.String())
}

// clearStage removes what a crashed earlier restore left at the stage path,
// provided every entry there is the daemon's own private regular file;
// anything else at the name is refused. The directory sync makes the removal
// durable before the new stage takes the name.
func (c Catalog) clearStage(stagePath string) error {
	changed, err := removeStageFiles(stagePath)
	if err != nil {
		return maintenanceError(JobErrStorage, "", "clearing the restore stage: "+failureClass(err), err)
	}
	if !changed {
		return nil
	}
	dir, err := os.Open(filepath.Dir(stagePath))
	if err != nil {
		return storageFailure("opening the metadata directory", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return storageFailure("syncing the metadata directory", err)
	}
	return nil
}

// removeStage removes the stage and its sidecars once every connection to
// it is closed; SQLite has checkpointed and dropped the log itself by then.
// A failure is not reported: the next restore clears the name again.
func (c Catalog) removeStage(stagePath string) {
	changed, err := removeStageFiles(stagePath)
	if err != nil || !changed {
		return
	}
	if dir, err := os.Open(filepath.Dir(stagePath)); err == nil {
		dir.Sync()
		dir.Close()
	}
}

// removeStageFiles unlinks the stage's log, shared memory and image, in
// that order, only when each is the daemon's own private regular file: a
// regular file of the daemon account, with no grant to group or other and
// a single link. changed says whether anything was removed.
func removeStageFiles(stagePath string) (changed bool, err error) {
	for _, suffix := range []string{"-wal", "-shm", ""} {
		st, present, err := adminLstat(stagePath + suffix)
		if err != nil {
			return changed, err
		}
		if !present {
			continue
		}
		if err := privateStageEntry(&st); err != nil {
			return changed, err
		}
		if err := os.Remove(stagePath + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// privateStageEntry requires st to be a regular file of the daemon account
// that nothing else links and that grants nothing to group or other.
func privateStageEntry(st *syscall.Stat_t) error {
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Uid != uint32(os.Geteuid()) || st.Mode&0077 != 0 || st.Nlink != 1 {
		return ErrRestoreStage
	}
	return nil
}

// RecoverRestoreStage removes, at startup before the job records are
// recovered, the stage images a restore of this database left behind. A
// stage is recognized by its name beside the database, which carries the
// job that wrote it, and is removed only when the job record attributes it
// to a backup.restore this daemon admitted: a job still running lost its
// worker before the replacement committed, a done one whose generation the
// metadata carries committed and only missed the removal, and a failed or
// canceled one never committed. A name the records do not attribute, or
// that is not a job identifier, is left alone. Every entry removed must be
// the daemon's own private regular file (ErrRestoreStage otherwise) and the
// directory is synced once anything left.
func (c Catalog) RecoverRestoreStage(ctx context.Context) error {
	if c.Store == nil {
		return errNoStore
	}
	dir, err := os.Open(filepath.Dir(c.Store.path))
	if err != nil {
		return storageFailure("opening the metadata directory", err)
	}
	defer dir.Close()
	base := filepath.Base(c.Store.path) + restoreStagePrefix
	changed := false
	for {
		entries, readErr := dir.ReadDir(64)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return storageFailure("reading the metadata directory", readErr)
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, base) {
				continue
			}
			id := strings.TrimPrefix(name, base)
			if strings.HasSuffix(id, "-wal") || strings.HasSuffix(id, "-shm") {
				id = id[:len(id)-4]
			}
			if !validJobID(id) {
				continue
			}
			ours, err := c.restoreStageAttributed(ctx, id)
			if err != nil {
				return err
			}
			if !ours {
				continue
			}
			st, present, err := entryStat(dir, name)
			if err != nil {
				return storageFailure("examining a restore stage entry", err)
			}
			if !present {
				continue
			}
			if err := privateStageEntry(&st); err != nil {
				return err
			}
			if err := syscall.Unlinkat(int(dir.Fd()), name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return storageFailure("removing a restore stage entry", err)
			}
			changed = true
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if !changed {
		return nil
	}
	if err := dir.Sync(); err != nil {
		return storageFailure("syncing the metadata directory", err)
	}
	return nil
}

// restoreStageAttributed reports whether the job record id names a restore
// this daemon admitted. Every state is a restore that either never
// committed (running, failed, canceled) or committed and only missed the
// removal (done), and in each case the stage is this daemon's to remove.
func (c Catalog) restoreStageAttributed(ctx context.Context, id string) (bool, error) {
	var action string
	err := c.Store.db.QueryRowContext(ctx, "SELECT action FROM jobs WHERE id=?", id).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storageFailure("reading a restore job record", err)
	}
	return action == ActionBackupRestore, nil
}

// refuseImage is the typed refusal of an image that does not stand as a
// restore source.
func refuseImage(detail string) error {
	return maintenanceError(JobErrRefused, "", detail, ErrBackupInvalid)
}
