//go:build linux

package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/migrations"
	"rag.local/nas/pkg/adminapi"
)

type imageProgress = adminapi.MaintenanceProgress

// CreateBackup uses a dedicated read transaction on the WAL database, so job
// checkpoints and other clients can write through the live pool during a copy.
func (c Catalog) CreateBackup(ctx context.Context, id, dest string, report func(imageProgress) error) (p imageProgress, err error) {
	p.Phase = "copy"
	if !validBackupID(id) {
		return p, transaction.ErrInvalid
	}
	created := time.Now().UnixNano()
	notify := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if report != nil {
			return report(p)
		}
		return nil
	}
	reg, err := openBackupRegistry(ctx, c)
	if err != nil {
		return p, err
	}
	defer reg.Close()
	dir, err := reg.imageDir(dest)
	if err != nil {
		return p, err
	}
	defer dir.Close()
	src, err := openReadonly(c.Store.path)
	if err != nil {
		return p, err
	}
	defer src.Close()
	reader, err := src.Conn(ctx)
	if err != nil {
		return p, err
	}
	defer reader.Close()
	if _, err = reader.ExecContext(ctx, "BEGIN"); err != nil {
		return p, err
	}
	defer reader.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	var size int64
	if err = reader.QueryRowContext(ctx, "SELECT page_count*page_size FROM pragma_page_count,pragma_page_size").Scan(&size); err != nil {
		return p, err
	}
	if size <= 0 || size > math.MaxInt64/4 {
		return p, ErrBackupInvalid
	}
	release, err := c.reserveBackupSpace(ctx, dir, uint64(size)*2)
	if err != nil {
		return p, err
	}
	defer release()
	releaseRegistry, err := c.reserveBackupSpace(ctx, reg.dir, uint64(size)*2)
	if err != nil {
		return p, err
	}
	defer releaseRegistry()
	if err = reg.beginImageScratch(ctx, id, dest, dir); err != nil {
		return p, err
	}
	defer func() {
		cleanup := reg.endImageScratch(context.WithoutCancel(ctx), id)
		if cleanup != nil && err != nil {
			err = errors.Join(err, cleanup)
		}
	}()
	stage, err := openNamedImage(dir, backupStageName(id))
	if err != nil {
		return p, err
	}
	defer stage.Close()
	path := imagePath(dir, backupStageName(id))
	if err = notify(); err != nil {
		return p, err
	}
	if err = writeImage(ctx, path, reader, func(n int64) error { p.Bytes = n; return notify() }); err != nil {
		return p, err
	}
	// Release the snapshot before hashing, enumerating references and publishing.
	if _, err = reader.ExecContext(ctx, "ROLLBACK"); err != nil {
		return p, err
	}
	db, err := openImmutableImage(path)
	if err != nil {
		return p, err
	}
	defer db.Close()
	if err = checkNewImage(ctx, db); err != nil {
		return p, err
	}
	p.Phase = "hash"
	n, sum, err := imageDigest(ctx, stage, func(n int64) error { p.Bytes = size + n; return notify() })
	if err != nil {
		return p, err
	}
	if n != size {
		return p, ErrBackupInvalid
	}
	p.Phase = "references"
	if err = notify(); err != nil {
		return p, err
	}
	err = reg.recordChecked(ctx, RegistryEntry{ID: id, CreatedNS: created, Bytes: n, SHA256: sum, Dest: dest}, func(yield func(string, string, int64) error) error {
		return SnapshotBlockRefs(ctx, db, func(k, id string, s int64) error {
			if err := yield(k, id, s); err != nil {
				return err
			}
			p.Scanned++
			if p.Scanned%backupRefPage == 0 {
				return notify()
			}
			return ctx.Err()
		})
	})
	if err != nil {
		return p, err
	}
	p.Phase = "publish"
	if err = notify(); err != nil {
		return p, errors.Join(err, reg.Discard(context.WithoutCancel(ctx), id))
	}
	if err = c.requireVolume(ctx); err != nil {
		return p, err
	}
	// Before the final name can become visible every referenced Block must be
	// protected even if publishing or recording READY subsequently fails.
	tx, err := c.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	if err = reg.pinEntry(ctx, tx, id); err != nil {
		return p, err
	}
	if err = tx.Commit(); err != nil {
		return p, err
	}
	if err = reg.publish(dir, id); err != nil {
		return p, err
	}
	if err = reg.Ready(context.WithoutCancel(ctx), id); err != nil {
		return p, err
	}
	p.Phase = "done"
	return p, nil
}

func writeImage(ctx context.Context, path string, reader *sql.Conn, report func(int64) error) error {
	db, err := openMetadataFile(path, "mode=rw&_journal_mode=DELETE&_synchronous=FULL&_busy_timeout=3000")
	if err != nil {
		return err
	}
	defer db.Close()
	dst, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err = copySQLite(ctx, dst, reader, report); err != nil {
		return err
	}
	// Backup copies the source page header too. Store a standalone database
	// without WAL sidecars before reopening it immutable and hashing it.
	var mode string
	if err = dst.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return ErrBackupInvalid
	}
	return nil
}

func openImmutableImage(path string) (*sql.DB, error) {
	return openMetadataFile(path, "mode=ro&immutable=1&_query_only=on")
}

// imageVersion is the schema stamp in the header of a metadata image.
type imageVersion struct {
	application int
	version     int
}

// readImageVersion reads an image's schema stamp.
func readImageVersion(ctx context.Context, db *sql.DB) (imageVersion, error) {
	var v imageVersion
	err := db.QueryRowContext(ctx, "SELECT application_id,user_version FROM pragma_application_id,pragma_user_version").Scan(&v.application, &v.version)
	return v, err
}

// The version policy of an image stands apart from the checks every image
// takes whatever its version: the registry's digest and reference manifest,
// integrity_check and foreign_key_check. A new image is written only at the
// schema this build creates. A registered image is also accepted at
// imageOldest, the schema before accounts carried a language preference: a
// restore migrates such an image inside its private stage before anything
// else examines it, so every account of the restored generation holds none.
// An image of another application, older than that or newer than this build
// is refused. This build's own schema is always accepted.
const imageOldest = migrations.V11

// current requires the stamp of the live schema: the one this build writes
// and a restored stage must stand at.
func (v imageVersion) current() error {
	if v.application != ragApplicationID || v.version != migrations.Latest {
		return refuseImage("unexpected backup schema")
	}
	return nil
}

// registered requires the stamp of an image this build verifies or
// restores.
func (v imageVersion) registered() error {
	if v.application != ragApplicationID || v.version < imageOldest || v.version > migrations.Latest {
		return refuseImage("backup image was written by another schema version")
	}
	return nil
}

// checkImageIntegrity requires whole pages and nothing dangling.
func checkImageIntegrity(ctx context.Context, db *sql.DB) error {
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return refuseImage("image integrity check failed")
	}
	var violation int
	err := db.QueryRowContext(ctx, "SELECT 1 FROM pragma_foreign_key_check LIMIT 1").Scan(&violation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return refuseImage("image has a dangling reference")
}

// checkImage requires a registered image to stand verification: of an
// accepted schema version, whole and referencing nothing dangling.
func checkImage(ctx context.Context, db *sql.DB) error {
	v, err := readImageVersion(ctx, db)
	if err != nil {
		return err
	}
	if err := v.registered(); err != nil {
		return err
	}
	return checkImageIntegrity(ctx, db)
}

// checkNewImage requires the image a backup just wrote to be of the live
// schema, whole and referencing nothing dangling.
func checkNewImage(ctx context.Context, db *sql.DB) error {
	v, err := readImageVersion(ctx, db)
	if err != nil {
		return err
	}
	if err := v.current(); err != nil {
		return err
	}
	return checkImageIntegrity(ctx, db)
}
func imageDigest(ctx context.Context, f *os.File, report func(int64) error) (int64, string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			size += int64(n)
			if report != nil {
				if e := report(size); e != nil {
					return 0, "", e
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return size, hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return 0, "", err
		}
	}
}
func (c Catalog) verifiedImage(ctx context.Context, id string, report func(imageProgress) error, visit func(string) error) (adminapi.BackupInfo, error) {
	var info adminapi.BackupInfo
	if !validBackupID(id) {
		return info, transaction.ErrInvalid
	}
	reg, err := openBackupRegistry(ctx, c)
	if err != nil {
		return info, err
	}
	defer reg.Close()
	e, err := reg.Entry(ctx, id)
	if err != nil {
		return info, err
	}
	if e.State != BackupReady {
		return info, refuseImage("backup is not ready")
	}
	dir, err := reg.imageDir(e.Dest)
	if err != nil {
		return info, err
	}
	defer dir.Close()
	f, err := openBackupImage(dir, id)
	if err != nil {
		return info, refuseImage("backup image is unavailable")
	}
	defer f.Close()
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		_, present, err := entryStat(dir, backupImageName(id)+suffix)
		if err != nil || present {
			return info, refuseImage("backup image has unexpected SQLite sidecars")
		}
	}
	n, digest, err := imageDigest(ctx, f, func(n int64) error {
		if report != nil {
			return report(imageProgress{Phase: "hash", Bytes: n})
		}
		return nil
	})
	if err != nil {
		return info, err
	}
	if n != e.Bytes || digest != e.SHA256 {
		return info, refuseImage("backup image checksum mismatch")
	}
	path := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	db, err := openImmutableImage(path)
	if err != nil {
		return info, err
	}
	// Release the page cache before opening the restore stage. The pinned
	// image file stays open through the visit.
	if err = errors.Join(checkImage(ctx, db), db.Close()); err != nil {
		return info, err
	}
	if err = reg.verifyRefs(ctx, id); err != nil {
		return info, err
	}
	if visit != nil {
		if err = visit(path); err != nil {
			return info, err
		}
	}
	return adminapi.BackupInfo{ID: id, CreatedNS: e.CreatedNS, Bytes: n, State: BackupReady}, nil
}
func (c Catalog) VerifyBackup(ctx context.Context, id string, report func(imageProgress) error) (adminapi.BackupInfo, error) {
	return c.verifiedImage(ctx, id, report, nil)
}
func (c Catalog) withVerifiedBackup(ctx context.Context, id string, report func(imageProgress) error, visit func(string) error) error {
	_, err := c.verifiedImage(ctx, id, report, visit)
	return err
}

// RecoverBackupPins settles a publication interrupted between its two durable
// stores, then reconstructs protection before recovery of any GC claims.
func (c Catalog) RecoverBackupPins(ctx context.Context) error {
	reg, err := openBackupRegistry(ctx, c)
	if err != nil {
		return err
	}
	defer reg.Close()
	if err = reg.recoverImageScratch(ctx); err != nil {
		return err
	}
	if err = reg.VerifyRefs(ctx); err != nil {
		return err
	}
	entries, err := reg.Pending(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, err = reg.Settle(ctx, e.ID); err != nil {
			return err
		}
	}
	return reg.repinMetadata(ctx)
}
