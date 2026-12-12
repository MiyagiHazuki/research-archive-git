//go:build linux

package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"syscall"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// The backup registry is the data volume's own record of its metadata
// images: their identity, size and digest, the private directory a custom
// one lives in, and the set of Blocks each depends on. It lives outside the
// metadata database because that database is what a restore replaces: an
// older image knows nothing of backups taken after it, and without the
// registry their reference sets would lose their protection against the
// collector. The metadata binds itself to the registry by a digest of the
// registry's volume, nonce and entries; the digest is written in a defined
// order around every change, so the next start tells a registry that is
// missing, replaced by another or altered from one the metadata may trust,
// and fails closed on it. A metadata that holds no binding yet, a brand-new
// system disk, takes the registry of its own volume as it finds it, after
// checking its schema and integrity, or gets a new one.

// Backup states as the registry stores them. A pending entry is an image
// whose publication or protection was not completed; only ready entries are
// listed, verified and restored.
const (
	BackupPending = "pending"
	BackupReady   = "ready"

	// registryApplicationID (RAGB) and registryVersion stamp the registry
	// database independently of the metadata's schema.
	registryApplicationID = 0x52414742
	registryVersion       = 1
	// registryDigestDomain separates the binding digest and refsDigestDomain the
	// per-entry reference manifest from every other use of SHA-256.
	registryDigestDomain = "rag-backup-registry-v1"
	refsDigestDomain     = "rag-backup-refs-v1"

	// maxBackupPage bounds one listing and backupRefPage one streamed batch
	// of references between the two databases.
	maxBackupPage = 200
	backupRefPage = 512
)

// registrySchema is created whole in a new registry. refs is the reference
// set of an entry, the Blocks its image's retained snapshots depend on;
// the metadata copies it into its own protection points.
const registrySchema = `CREATE TABLE meta (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 nonce TEXT NOT NULL CHECK(length(nonce)=32 AND nonce NOT GLOB '*[^0-9a-f]*'),
 volume_id TEXT NOT NULL CHECK(length(volume_id)=32 AND volume_id NOT GLOB '*[^0-9a-f]*')
) STRICT;
CREATE TABLE entries (
 id TEXT PRIMARY KEY NOT NULL CHECK(length(id)=32 AND id NOT GLOB '*[^0-9a-f]*'),
 created_ns INTEGER NOT NULL CHECK(created_ns>0),
 dest TEXT NOT NULL DEFAULT '' CHECK(dest='' OR (length(dest)<=4096 AND substr(dest,1,1)='/' AND dest NOT GLOB '*[' || char(1) || '-' || char(31) || char(127) || ']*')),
 state TEXT NOT NULL CHECK(state IN ('pending','ready')),
 bytes INTEGER NOT NULL CHECK(bytes>0),
 sha256 TEXT NOT NULL CHECK(length(sha256)=64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
 published_ns INTEGER NOT NULL DEFAULT 0 CHECK(published_ns>=0),
 -- The reference set's count and ordered digest are written in the same
 -- transaction as the set itself and bound by the metadata, so a reference
 -- removed from a ready entry is told from the set that was recorded.
 refs_count INTEGER NOT NULL DEFAULT 0 CHECK(refs_count>=0),
 refs_sha256 TEXT NOT NULL DEFAULT '' CHECK(refs_sha256='' OR (length(refs_sha256)=64 AND refs_sha256 NOT GLOB '*[^0-9a-f]*'))
) STRICT;
-- The publication instant is stamped in the statement that makes an entry
-- ready, so it is durable with the state and never earlier than creation.
CREATE TRIGGER entries_published_insert AFTER INSERT ON entries WHEN NEW.state='ready' AND NEW.published_ns=0 BEGIN
 UPDATE entries SET published_ns=MAX(NEW.created_ns, CAST(unixepoch('subsec')*1000000000 AS INTEGER)) WHERE id=NEW.id;
END;
CREATE TRIGGER entries_published_update AFTER UPDATE OF state ON entries WHEN NEW.state='ready' AND (OLD.state<>'ready' OR NEW.published_ns=0) BEGIN
 UPDATE entries SET published_ns=MAX(NEW.created_ns, CAST(unixepoch('subsec')*1000000000 AS INTEGER)) WHERE id=NEW.id;
END;
CREATE TABLE refs (
 backup_id TEXT NOT NULL REFERENCES entries(id) ON DELETE CASCADE,
 storage_key TEXT NOT NULL CHECK(length(storage_key)=32 AND storage_key NOT GLOB '*[^0-9a-f]*'),
 id TEXT NOT NULL CHECK(length(id)=64 AND id NOT GLOB '*[^0-9a-f]*'),
 size_bytes INTEGER NOT NULL CHECK(size_bytes>0),
 PRIMARY KEY(backup_id,storage_key,id)
) STRICT, WITHOUT ROWID;
CREATE INDEX refs_by_object ON refs(storage_key,id);
CREATE INDEX entries_listing ON entries(state,created_ns,id);`

// backupRegistry is the open registry of one volume. dir stays open for as
// long as the database, whose path resolves through it. The daemon's job
// slot serializes writers; nothing here locks.
type backupRegistry struct {
	db     *sql.DB
	dir    *os.File
	c      Catalog
	volume string // the volume the registry names and belongs to
	nonce  string // this registry's binding nonce
}

// BackupRegistry is backupRegistry under its public name, for the daemon
// that holds the registry open and for callers outside this package.
type BackupRegistry = backupRegistry

// RegistryEntry is one image as the registry holds it. Dest is empty for the
// default directory and otherwise the validated custom directory; it never
// leaves the registry, not in a listing and not in an error. PublishedNS is
// stamped by the registry when the entry became ready and is 0 until then.
// RefsCount and RefsSHA256 manifest the reference set: its size and the
// digest of its rows in key order, written with the set and verified before
// the set is turned into protection points.
type RegistryEntry struct {
	ID          string
	CreatedNS   int64
	PublishedNS int64
	Bytes       int64
	SHA256      string
	RefsCount   int64
	RefsSHA256  string
	Dest        string
	State       string
}

// registryBinder is the metadata pool or transaction a binding write runs in.
type registryBinder interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// registryQuerier is the registry pool or transaction a reference stream
// reads from.
type registryQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// OpenBackupRegistry is openBackupRegistry under its public name.
func OpenBackupRegistry(ctx context.Context, c Catalog) (*BackupRegistry, error) {
	return openBackupRegistry(ctx, c)
}

// openBackupRegistry opens the registry of the verified data volume for c
// and binds it to the metadata. The registry is .rag-backups/registry.sqlite
// below the volume root, in a directory the daemon owns alone; it names its
// volume and a nonce, and the metadata's backup_control.registry_id holds a
// digest of those and of every entry, which this call verifies, or
// establishes when the metadata holds none yet. Without a volume there is no
// registry; a volume in doubt, a registry that is missing, unreadable, of
// another schema or volume, or not matching the binding fails the open
// closed, and nothing is created for a metadata that is already bound.
func openBackupRegistry(ctx context.Context, c Catalog) (*backupRegistry, error) {
	if c.Store == nil || c.Volume == nil {
		return nil, fmt.Errorf("%w: the backup registry lives on the data volume", ErrNoDataVolume)
	}
	if err := c.requireVolume(ctx); err != nil {
		return nil, err
	}
	id, layout, bound, err := c.Store.volumeBinding(ctx)
	if err != nil {
		return nil, storageFailure("backup binding unreadable", err)
	}
	if !bound || id != c.Volume.id || layout != 1 {
		return nil, fmt.Errorf("%w: the backup registry needs the metadata bound to this data volume", ErrVolume)
	}
	var binding string
	if err := c.Store.db.QueryRowContext(ctx, "SELECT registry_id FROM backup_control WHERE singleton=1").Scan(&binding); err != nil {
		return nil, storageFailure("backup binding unreadable", err)
	}
	if binding != "" && !validHex(binding, 32) {
		return nil, fmt.Errorf("%w: metadata backup binding is malformed", ErrBackupInvalid)
	}
	r := &backupRegistry{c: c, volume: c.Volume.id}
	if r.dir, err = openPrivateSubdir(c.Volume.root, backupRootName); err != nil {
		return nil, registryRefusal("registry directory", err)
	}
	created, err := r.openRegistryFile(binding != "")
	if err != nil {
		r.dir.Close()
		return nil, err
	}
	// Record holds its transaction while calling the reference producer.
	// Leave a second connection for a reader during that callback.
	if r.db, err = openSQLite(registryDSN(r.dir), 2); err != nil {
		r.dir.Close()
		return nil, fmt.Errorf("%w: registry not opened: %s", ErrBackupInvalid, failureClass(err))
	}
	if err = r.init(ctx); err != nil {
		r.Close()
		return nil, err
	}
	if err = r.bind(ctx, binding, created); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// Close closes the database before the directory descriptor its path
// resolves through.
func (r *backupRegistry) Close() error {
	if r == nil {
		return nil
	}
	var err error
	if r.db != nil {
		err = r.db.Close()
		r.db = nil
	}
	if r.dir != nil {
		err = errors.Join(err, r.dir.Close())
		r.dir = nil
	}
	return err
}

// openRegistryFile requires the registry database below the registry
// directory, or creates it private and empty when the metadata holds no
// binding yet; a symlink, a directory or a file another account can read is
// refused. It reports whether the file was created.
func (r *backupRegistry) openRegistryFile(required bool) (bool, error) {
	f, err := fileAt(r.dir, registryFileName, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		if required {
			return false, fmt.Errorf("%w: the bound registry is missing", ErrBackupInvalid)
		}
		f, err = fileAt(r.dir, registryFileName, syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL, registryMode)
		if err != nil {
			return false, registryRefusal("registry not created", err)
		}
		err = errors.Join(f.Sync(), r.dir.Sync())
		f.Close()
		if err != nil {
			return false, registryRefusal("registry not synced", err)
		}
		return true, nil
	default:
		return false, registryRefusal("registry not opened", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, registryRefusal("registry not examined", err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || !ownedByDaemon(st) {
		return false, fmt.Errorf("%w: registry is not a private regular file of the daemon account", ErrBackupInvalid)
	}
	return false, nil
}

// registryDSN is the registry's URI: through the open directory descriptor,
// with the metadata database's durability settings.
func registryDSN(dir *os.File) string {
	return (&url.URL{Scheme: "file", Path: imagePath(dir, registryFileName), RawQuery: "_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_busy_timeout=5000&_txlock=immediate"}).String()
}

// init requires an existing registry to carry this build's stamp and to name
// this volume, and creates schema, nonce and volume in a file that carries
// neither stamp nor tables, which a file this call created does.
func (r *backupRegistry) init(ctx context.Context) error {
	var version, application int
	if err := errors.Join(r.pragma(ctx, "user_version", &version), r.pragma(ctx, "application_id", &application)); err != nil {
		return fmt.Errorf("%w: registry is not a database: %s", ErrBackupInvalid, failureClass(err))
	}
	if version == 0 && application == 0 {
		if err := r.create(ctx); err != nil {
			return err
		}
	} else if application != registryApplicationID || version != registryVersion {
		return fmt.Errorf("%w: registry is not of this schema", ErrBackupInvalid)
	}
	if err := r.checkDurability(ctx); err != nil {
		return err
	}
	var volume string
	if err := r.db.QueryRowContext(ctx, "SELECT volume_id, nonce FROM meta WHERE singleton=1").Scan(&volume, &r.nonce); err != nil {
		return fmt.Errorf("%w: registry has no binding row: %s", ErrBackupInvalid, failureClass(err))
	}
	if volume != r.volume {
		return fmt.Errorf("%w: registry belongs to another data volume", ErrBackupInvalid)
	}
	if !validHex(r.nonce, 32) {
		return fmt.Errorf("%w: registry nonce is malformed", ErrBackupInvalid)
	}
	return nil
}

// pragma reads one integer pragma of the registry.
func (r *backupRegistry) pragma(ctx context.Context, name string, into *int) error {
	return r.db.QueryRowContext(ctx, "PRAGMA "+name).Scan(into)
}

// create installs the schema, a fresh nonce and the volume in an empty
// registry within one immediate transaction; a concurrent opener that lost
// the race finds the stamp set and commits nothing. A file that is not
// empty yet carries no stamp is not a registry.
func (r *backupRegistry) create(ctx context.Context) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version, application int
	if err := errors.Join(tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version), tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application)); err != nil {
		return err
	}
	if version == registryVersion && application == registryApplicationID {
		return nil
	}
	var objects int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'").Scan(&objects); err != nil {
		return err
	}
	if objects != 0 {
		return fmt.Errorf("%w: file is not a backup registry", ErrBackupInvalid)
	}
	nonce, err := registryNonce()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, registrySchema); err != nil {
		return registryWrite("registry schema not created", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA application_id = 0x52414742"); err != nil {
		return registryWrite("registry not stamped", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 1"); err != nil {
		return registryWrite("registry not stamped", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO meta(singleton,nonce,volume_id) VALUES(1,?,?)", nonce, r.volume); err != nil {
		return registryWrite("registry binding not created", err)
	}
	if err := tx.Commit(); err != nil {
		return registryWrite("registry not committed", err)
	}
	r.nonce = nonce
	return nil
}

// checkDurability requires the live connection to be in WAL mode with full
// sync, as the metadata database is.
func (r *backupRegistry) checkDurability(ctx context.Context) error {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var mode string
	var sync int
	if err := errors.Join(conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode), conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&sync)); err != nil {
		return fmt.Errorf("%w: registry settings unreadable: %s", ErrBackupInvalid, failureClass(err))
	}
	if !strings.EqualFold(mode, "wal") || sync != 2 {
		return fmt.Errorf("%w: registry is not in WAL mode with full sync", ErrBackupInvalid)
	}
	return nil
}

// bind verifies or establishes the metadata's binding. With a binding, the
// registry's digest must equal it, or equal it with the pending entries left
// out, which is how the metadata stands while a pending entry's publication
// is unfinished. Without one, an existing registry is integrity-checked,
// adopted and its protection points rebuilt in the metadata, which knew none
// of them; a newly created one is bound. Either way the metadata then holds
// the registry's digest.
func (r *backupRegistry) bind(ctx context.Context, binding string, created bool) error {
	current, err := r.digest(ctx, false, "")
	if err != nil {
		return err
	}
	if binding == "" {
		if !created {
			if err := r.integrity(ctx); err != nil {
				return err
			}
		}
		if err := r.c.Store.adoptRegistry(ctx, current); err != nil {
			return err
		}
		if created {
			return nil
		}
		return r.repinMetadata(ctx)
	}
	settled, err := r.digest(ctx, true, "")
	if err != nil {
		return err
	}
	if binding != current && binding != settled {
		return fmt.Errorf("%w: registry does not match the metadata's binding", ErrBackupInvalid)
	}
	return nil
}

// integrity requires integrity_check's single verdict to be ok.
func (r *backupRegistry) integrity(ctx context.Context) error {
	var verdict string
	if err := r.db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&verdict); err != nil {
		return fmt.Errorf("%w: registry not checked: %s", ErrBackupInvalid, failureClass(err))
	}
	if verdict != "ok" {
		return fmt.Errorf("%w: registry failed its integrity check", ErrBackupInvalid)
	}
	return nil
}

// adoptRegistry makes digest the metadata's binding where it holds none
// yet; a concurrent adoption of the same registry must have written the
// same digest, and anything else is refused.
func (s *Store) adoptRegistry(ctx context.Context, digest string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE backup_control SET registry_id=? WHERE singleton=1 AND registry_id=''", digest)
	if err != nil {
		return storageFailure("backup binding not written", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}
	var binding string
	if err := s.db.QueryRowContext(ctx, "SELECT registry_id FROM backup_control WHERE singleton=1").Scan(&binding); err != nil {
		return err
	}
	if binding != digest {
		return fmt.Errorf("%w: registry was adopted under another binding", ErrBackupInvalid)
	}
	return nil
}

// rebindRegistry writes digest into the metadata's binding inside q.
func (s *Store) rebindRegistry(ctx context.Context, q registryBinder, digest string) error {
	res, err := q.ExecContext(ctx, "UPDATE backup_control SET registry_id=? WHERE singleton=1", digest)
	if err != nil {
		return storageFailure("backup binding not written", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("metadata has no backup control row")
	}
	return nil
}

// digest is the value the metadata binds to: SHA-256 over the domain, the
// volume, the nonce and every entry's identifier, facts and reference
// manifest in identifier order, truncated to the 32 hexadecimal digits the
// metadata column holds. An entry's state is deliberately not part of it:
// publication and recovery move an entry between pending and ready while the
// metadata is advanced around the change, and a state the metadata never saw
// would fail the next start. The manifest is part of it, so a reference set
// altered together with its manifest is still refused. settled leaves the
// pending entries out, and exclude one entry, the two forms a change leaves
// the binding in while it is in flight.
func (r *backupRegistry) digest(ctx context.Context, settled bool, exclude string) (string, error) {
	query := "SELECT id, created_ns, bytes, sha256, dest, refs_count, refs_sha256, state FROM entries WHERE 1"
	args := []any{}
	if settled {
		query += " AND state='ready'"
	}
	if exclude != "" {
		query += " AND id<>?"
		args = append(args, exclude)
	}
	rows, err := r.db.QueryContext(ctx, query+" ORDER BY id", args...)
	if err != nil {
		return "", fmt.Errorf("%w: registry entries unreadable: %s", ErrBackupInvalid, failureClass(err))
	}
	defer rows.Close()
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", registryDigestDomain, r.volume, r.nonce)
	for rows.Next() {
		var e RegistryEntry
		if err := rows.Scan(&e.ID, &e.CreatedNS, &e.Bytes, &e.SHA256, &e.Dest, &e.RefsCount, &e.RefsSHA256, &e.State); err != nil {
			return "", fmt.Errorf("%w: registry entry unreadable: %s", ErrBackupInvalid, failureClass(err))
		}
		if !validEntryFacts(e) {
			return "", fmt.Errorf("%w: registry entry is malformed", ErrBackupInvalid)
		}
		fmt.Fprintf(h, "%s\x00%d\x00%d\x00%s\x00%s\x00%d\x00%s\x00", e.ID, e.CreatedNS, e.Bytes, e.SHA256, e.Dest, e.RefsCount, e.RefsSHA256)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("%w: registry entries unreadable: %s", ErrBackupInvalid, failureClass(err))
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// advance sets the metadata's binding to the registry as it now stands.
func (r *backupRegistry) advance(ctx context.Context) error {
	d, err := r.digest(ctx, false, "")
	if err != nil {
		return err
	}
	return r.c.Store.rebindRegistry(ctx, r.c.Store.db, d)
}

// rebind is advance inside a metadata transaction the caller owns.
func (r *backupRegistry) rebind(ctx context.Context, tx *sql.Tx) error {
	d, err := r.digest(ctx, false, "")
	if err != nil {
		return err
	}
	return r.c.Store.rebindRegistry(ctx, tx, d)
}

// advancePast sets the metadata's binding to the registry without the
// pending entry id, the first step of removing it.
func (r *backupRegistry) advancePast(ctx context.Context, id string) error {
	d, err := r.digest(ctx, false, id)
	if err != nil {
		return err
	}
	return r.c.Store.rebindRegistry(ctx, r.c.Store.db, d)
}

// Record enters a complete image in progress as a pending entry together with
// the Blocks it depends on, which refs yields one page at a time, in one
// registry transaction that also records the set's manifest, its count and
// ordered digest, and then advances the metadata's binding to cover the
// entry. The destination is validated again and the stage is read back
// whole: the registry records the size and digest it saw itself, and a stage
// that differs from e is refused. State is set to pending whatever e says.
// One entry may be pending at a time; recovery resolves the earlier one
// first.
func (r *backupRegistry) Record(ctx context.Context, e RegistryEntry, refs func(yield func(storageKey, id string, size int64) error) error) error {
	if !validBackupID(e.ID) || e.CreatedNS <= 0 || e.Bytes <= 0 || !validHex(e.SHA256, 64) || refs == nil {
		return fmt.Errorf("%w: malformed backup entry", ErrBackupInvalid)
	}
	var pending string
	err := r.db.QueryRowContext(ctx, "SELECT id FROM entries WHERE state='pending' ORDER BY created_ns, id LIMIT 1").Scan(&pending)
	if err == nil {
		return refuse("conflict", transaction.ErrConflict, "a backup is pending", map[string]any{"backup": pending})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	dir, err := r.ImageDir(e.Dest)
	if err != nil {
		return err
	}
	defer dir.Close()
	stage, err := openNamedImage(dir, backupStageName(e.ID))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s missing", ErrBackupInvalid, backupStageName(e.ID))
	}
	if err != nil {
		return err
	}
	size, sum, err := hashImage(stage)
	stage.Close()
	if err != nil {
		return fmt.Errorf("%w: stage unreadable: %s", ErrBackupInvalid, failureClass(err))
	}
	if size != e.Bytes || sum != e.SHA256 {
		return fmt.Errorf("%w: stage does not match the entry", ErrBackupInvalid)
	}
	return r.recordChecked(ctx, e, refs)
}

// recordChecked consumes the verified stage descriptor's size and digest.
// backup.meta holds the maintenance slot throughout copying and publication.
func (r *backupRegistry) recordChecked(ctx context.Context, e RegistryEntry, refs func(func(string, string, int64) error) error) error {
	if !validBackupID(e.ID) || e.CreatedNS <= 0 || e.Bytes <= 0 || !validHex(e.SHA256, 64) || refs == nil {
		return ErrBackupInvalid
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var pending string
	err = tx.QueryRowContext(ctx, "SELECT id FROM entries WHERE state='pending' LIMIT 1").Scan(&pending)
	if err == nil {
		return refuse("conflict", transaction.ErrConflict, "a backup is pending", map[string]any{"backup": pending})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO entries(id,created_ns,dest,state,bytes,sha256) VALUES(?,?,?,'pending',?,?)", e.ID, e.CreatedNS, e.Dest, e.Bytes, e.SHA256); err != nil {
		return registryWrite("entry not recorded", err)
	}
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO refs(backup_id,storage_key,id,size_bytes) VALUES(?,?,?,?) ON CONFLICT(backup_id,storage_key,id) DO NOTHING")
	if err != nil {
		return registryWrite("references not prepared", err)
	}
	refErr := refs(func(storageKey, id string, size int64) error {
		if !validHex(storageKey, 32) || !validHex(id, 64) || size <= 0 {
			return fmt.Errorf("%w: malformed snapshot reference", ErrBackupInvalid)
		}
		_, err := stmt.ExecContext(ctx, e.ID, storageKey, id, size)
		return err
	})
	stmt.Close()
	if refErr != nil {
		return registryWrite("references not recorded", refErr)
	}
	// The manifest of the set just written, in the same transaction.
	count, manifest, err := refsManifest(ctx, tx, e.ID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE entries SET refs_count=?, refs_sha256=? WHERE id=?", count, manifest, e.ID); err != nil {
		return registryWrite("reference manifest not recorded", err)
	}
	if err := tx.Commit(); err != nil {
		return registryWrite("entry not committed", err)
	}
	return r.advance(ctx)
}

// refsManifest is the count and the SHA-256 of the reference rows of backup
// id in key order, each row as key, identifier and size: the digest the
// entry stores with the set and every later consumer recomputes.
func refsManifest(ctx context.Context, q registryQuerier, id string) (int64, string, error) {
	var afterKey, afterID string
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", refsDigestDomain, id)
	var count int64
	for {
		rows, err := q.QueryContext(ctx, refsStream, id, afterKey, afterID, backupRefPage)
		if err != nil {
			return 0, "", err
		}
		read := 0
		for rows.Next() {
			var key, ref string
			var size int64
			if err := rows.Scan(&key, &ref, &size); err != nil {
				rows.Close()
				return 0, "", err
			}
			read++
			if !validHex(key, 32) || !validHex(ref, 64) || size <= 0 {
				rows.Close()
				return 0, "", fmt.Errorf("%w: malformed snapshot reference", ErrBackupInvalid)
			}
			fmt.Fprintf(h, "%s\x00%s\x00%d\x00", key, ref, size)
			count++
			afterKey, afterID = key, ref
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return 0, "", err
		}
		if read < backupRefPage {
			return count, hex.EncodeToString(h.Sum(nil)), nil
		}
	}
}

// refsStream pages the reference rows of one backup in key order.
const refsStream = `SELECT storage_key, id, size_bytes FROM refs WHERE backup_id=? AND (storage_key, id) > (?, ?) ORDER BY storage_key, id LIMIT ?`

// verifyRefs recomputes the manifest of backup id from the registry's rows
// and requires it to equal the one recorded with the set, so a reference
// removed or altered since is refused before the set protects anything.
func (r *backupRegistry) verifyRefs(ctx context.Context, id string) error {
	e, err := r.Entry(ctx, id)
	if err != nil {
		return err
	}
	if e.RefsSHA256 == "" {
		return fmt.Errorf("%w: backup %s has no reference manifest", ErrBackupInvalid, id)
	}
	count, manifest, err := refsManifest(ctx, r.db, id)
	if err != nil {
		return err
	}
	if count != e.RefsCount || manifest != e.RefsSHA256 {
		return fmt.Errorf("%w: reference set of backup %s does not match its manifest", ErrBackupInvalid, id)
	}
	return nil
}

// VerifyRefs checks every entry's reference set against its manifest,
// streaming one page at a time, and names the first backup whose set does
// not match. The daemon runs it at startup before any pin is rebuilt; a
// listing needs none of it, since the metadata's binding already
// authenticates the manifests.
func (r *backupRegistry) VerifyRefs(ctx context.Context) error {
	return r.eachEntryID(ctx, false, func(id string) error { return r.verifyRefs(ctx, id) })
}

// Close each query before using the registry connection in visit. Only one
// key is needed between queries even when years of daily backups are kept.
func (r *backupRegistry) eachEntryID(ctx context.Context, readyOnly bool, visit func(string) error) error {
	q := "SELECT id FROM entries WHERE id>?"
	if readyOnly {
		q += " AND state='ready'"
	}
	q += " ORDER BY id LIMIT 1"
	var after string
	for {
		var id string
		err := r.db.QueryRowContext(ctx, q, after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(id); err != nil {
			return err
		}
		after = id
	}
}

// Ready completes a pending entry: one metadata transaction advances the
// binding to the registry as it stands and makes the entry's Blocks the GC's
// protection points, and the registry then marks the entry ready. The entry
// must already be bound, that is, the metadata's binding must include it as
// pending, which Record saw to: a pending entry the metadata never saw is
// refused rather than trusted. Interrupted anywhere, the next start accepts
// the binding and recovery finishes or discards the entry. An entry already
// ready is left as it is.
func (r *backupRegistry) Ready(ctx context.Context, id string) error {
	e, err := r.Entry(ctx, id)
	if err != nil {
		return err
	}
	if e.State == BackupReady {
		return nil
	}
	if err := r.requireBound(ctx); err != nil {
		return err
	}
	tx, err := r.c.Store.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := r.rebind(ctx, tx); err != nil {
		return err
	}
	if err := r.pinEntry(ctx, tx, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return r.setState(ctx, id, "UPDATE entries SET state='ready' WHERE id=? AND state='pending'", "entry not made ready")
}

// Discard removes a pending entry and its reference set, after advancing the
// metadata's binding past it. A ready entry is never discarded.
func (r *backupRegistry) Discard(ctx context.Context, id string) error {
	e, err := r.Entry(ctx, id)
	if err != nil {
		return err
	}
	if e.State == BackupReady {
		return refuse("conflict", transaction.ErrConflict, "backup is ready", map[string]any{"backup": id})
	}
	if err := r.advancePast(ctx, id); err != nil {
		return err
	}
	return r.setState(ctx, id, "DELETE FROM entries WHERE id=? AND state='pending'", "entry not discarded")
}

// requireBound requires the metadata's binding to be the digest of the
// registry as it stands, pending entries included: the state Record leaves
// after its own advance. A pending entry outside that binding was never
// recorded through the registry and must not be completed.
func (r *backupRegistry) requireBound(ctx context.Context) error {
	var binding string
	if err := r.c.Store.db.QueryRowContext(ctx, "SELECT registry_id FROM backup_control WHERE singleton=1").Scan(&binding); err != nil {
		return storageFailure("backup binding unreadable", err)
	}
	current, err := r.digest(ctx, false, "")
	if err != nil {
		return err
	}
	if binding != current {
		return fmt.Errorf("%w: a pending backup is not covered by the metadata's binding", ErrBackupInvalid)
	}
	return nil
}

// setState applies a registry change to the pending entry id and requires it to
// have matched: the publication trigger's own update counts among the rows
// an UPDATE reports, so any row means the entry was there.
func (r *backupRegistry) setState(ctx context.Context, id, query, what string) error {
	res, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return registryWrite(what, err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return refuse("conflict", transaction.ErrConflict, "backup is no longer pending", map[string]any{"backup": id})
	}
	return nil
}

// Settle ends a pending entry the way its job would have. With its published
// image present and hashing to the recorded digest the entry becomes ready,
// which requires the metadata's binding to cover it; with no image, or an
// image that fails the digest, the entry is discarded and the stage removed,
// an image that fails the digest being left for the administrator. It
// reports whether the entry became ready. A destination that cannot be
// opened changes nothing: the entry stays pending until the destination is
// back.
func (r *backupRegistry) Settle(ctx context.Context, id string) (bool, error) {
	e, err := r.Entry(ctx, id)
	if err != nil {
		return false, err
	}
	if e.State == BackupReady {
		return true, nil
	}
	dir, err := r.ImageDir(e.Dest)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	img, err := openBackupImage(dir, id)
	if errors.Is(err, fs.ErrNotExist) {
		if err := removeStage(dir, id); err != nil {
			return false, err
		}
		return false, r.Discard(ctx, id)
	}
	if err != nil {
		return false, err
	}
	size, sum, err := hashImage(img)
	img.Close()
	if err != nil {
		return false, fmt.Errorf("%w: image unreadable: %s", ErrBackupInvalid, failureClass(err))
	}
	if err := removeStage(dir, id); err != nil {
		return false, err
	}
	if size != e.Bytes || sum != e.SHA256 {
		return false, r.Discard(ctx, id)
	}
	if err := r.Ready(ctx, id); err != nil {
		return false, err
	}
	return true, nil
}

// entryColumns lists entries in the order scanEntry reads them.
const entryColumns = "id, created_ns, published_ns, bytes, sha256, refs_count, refs_sha256, dest, state"

// validEntryFacts requires the stored facts of an entry to be well formed.
func validEntryFacts(e RegistryEntry) bool {
	return validBackupID(e.ID) && e.CreatedNS > 0 && e.PublishedNS >= 0 && e.Bytes > 0 && validHex(e.SHA256, 64) &&
		e.RefsCount >= 0 && (e.RefsSHA256 == "" || validHex(e.RefsSHA256, 64)) && (e.Dest == "" || adminapi.ValidBackupDestination(e.Dest)) &&
		(e.State == BackupPending || e.State == BackupReady)
}

// scanEntry reads one entry and requires it well formed, so nothing the
// registry holds is handed on unchecked.
func scanEntry(row adminScanner) (RegistryEntry, error) {
	var e RegistryEntry
	if err := row.Scan(&e.ID, &e.CreatedNS, &e.PublishedNS, &e.Bytes, &e.SHA256, &e.RefsCount, &e.RefsSHA256, &e.Dest, &e.State); err != nil {
		return e, err
	}
	if !validEntryFacts(e) {
		return e, fmt.Errorf("%w: registry entry is malformed", ErrBackupInvalid)
	}
	return e, nil
}

// Entry answers the backup id as the registry holds it; an unknown backup is
// not found.
func (r *backupRegistry) Entry(ctx context.Context, id string) (RegistryEntry, error) {
	if !validBackupID(id) {
		return RegistryEntry{}, fmt.Errorf("%w: invalid backup identifier", ErrBackupInvalid)
	}
	e, err := scanEntry(r.db.QueryRowContext(ctx, "SELECT "+entryColumns+" FROM entries WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return RegistryEntry{}, refuse("not_found", transaction.ErrNotFound, "backup not found", nil)
	}
	return e, err
}

// Pending lists the pending entries, oldest first.
func (r *backupRegistry) Pending(ctx context.Context) ([]RegistryEntry, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT "+entryColumns+" FROM entries WHERE state='pending' ORDER BY created_ns, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []RegistryEntry{}
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// List lists the ready backups newest first, at most limit, after the backup
// after names, which must be a listed one; Next is the identifier the next
// page continues after, or empty. Pending entries are neither listed nor a
// position, and no destination leaves the registry. The page is bounded by
// limit and nothing else is held.
func (r *backupRegistry) List(ctx context.Context, after string, limit int) (adminapi.BackupPage, error) {
	page := adminapi.BackupPage{Backups: []adminapi.BackupInfo{}}
	if limit < 1 || limit > maxBackupPage || (after != "" && !validBackupID(after)) {
		return page, reserveInvalid("invalid backup listing", nil)
	}
	query := "SELECT id, created_ns, bytes FROM entries WHERE state='ready'"
	var args []any
	if after != "" {
		var created int64
		err := r.db.QueryRowContext(ctx, "SELECT created_ns FROM entries WHERE id=? AND state='ready'", after).Scan(&created)
		if errors.Is(err, sql.ErrNoRows) {
			return page, refuse("not_found", transaction.ErrNotFound, "backup not found", nil)
		}
		if err != nil {
			return page, err
		}
		query += " AND (created_ns, id) < (?, ?)"
		args = append(args, created, after)
	}
	rows, err := r.db.QueryContext(ctx, query+" ORDER BY created_ns DESC, id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var b adminapi.BackupInfo
		if err := rows.Scan(&b.ID, &b.CreatedNS, &b.Bytes); err != nil {
			return page, err
		}
		if !validBackupID(b.ID) || b.CreatedNS <= 0 || b.Bytes <= 0 {
			return page, fmt.Errorf("%w: registry entry is malformed", ErrBackupInvalid)
		}
		b.State = BackupReady
		page.Backups = append(page.Backups, b)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Backups) > limit {
		page.Backups = page.Backups[:limit]
		page.Next = page.Backups[limit-1].ID
	}
	return page, nil
}

// ListBackups lists the ready backups of the registry of the catalog's
// volume, newest first and in pages, through a registry opened and closed
// for the call, so the binding is verified each time and a registry that
// fails the open fails the listing. Pending entries are never listed and no
// destination leaves the registry.
func (c Catalog) ListBackups(ctx context.Context, after string, limit int) (adminapi.BackupPage, error) {
	if limit < 1 || limit > maxBackupPage || (after != "" && !validBackupID(after)) {
		return adminapi.BackupPage{}, reserveInvalid("invalid backup listing", nil)
	}
	r, err := openBackupRegistry(ctx, c)
	if err != nil {
		return adminapi.BackupPage{}, err
	}
	defer r.Close()
	return r.List(ctx, after, limit)
}

// pinEntry makes the Blocks of the entry id the GC's protection points in
// the metadata transaction tx, streaming the registry's reference set one
// page at a time. The set is first verified against the entry's manifest, so
// a reference removed or altered since it was recorded protects nothing and
// is refused before anything is written. A claim the collector still holds
// on one of the Blocks is released in the same transaction: the pin takes
// precedence and a later collection re-evaluates the Block against it. A
// namespace the metadata does not know, as after adoption onto a new system
// disk, is entered detached under the identifier the registry kept and is
// never assigned to an account.
func (r *backupRegistry) pinEntry(ctx context.Context, tx *sql.Tx, id string) error {
	if err := r.verifyRefs(ctx, id); err != nil {
		return err
	}
	var afterKey, afterID string
	for {
		rows, err := r.db.QueryContext(ctx, refsStream, id, afterKey, afterID, backupRefPage)
		if err != nil {
			return err
		}
		var batch [][2]string
		for rows.Next() {
			var ref [2]string
			var size int64
			if err := rows.Scan(&ref[0], &ref[1], &size); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, ref)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, ref := range batch {
			if _, err := tx.ExecContext(ctx, "INSERT INTO namespaces(storage_key, username) VALUES(?, NULL) ON CONFLICT(storage_key) DO NOTHING", ref[0]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM gc_claims WHERE storage_key=? AND id=?", ref[0], ref[1]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO backup_pins(backup_id,storage_key,id) VALUES(?,?,?) ON CONFLICT(backup_id,storage_key,id) DO NOTHING", id, ref[0], ref[1]); err != nil {
				return err
			}
		}
		afterKey, afterID = batch[len(batch)-1][0], batch[len(batch)-1][1]
		if len(batch) < backupRefPage {
			return nil
		}
	}
}

// Repin replaces every protection point of the metadata inside tx with the
// reference sets of all ready entries, as a restore needs once an older
// metadata is in place that knew none of the later backups.
func (r *backupRegistry) Repin(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM backup_pins"); err != nil {
		return err
	}
	return r.repin(ctx, tx)
}

// repinMetadata runs Repin in a metadata transaction of its own, as adoption
// does for a metadata that holds no protection point yet.
func (r *backupRegistry) repinMetadata(ctx context.Context) error {
	tx, err := r.c.Store.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := r.Repin(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *backupRegistry) repin(ctx context.Context, tx *sql.Tx) error {
	return r.eachEntryID(ctx, true, func(id string) error { return r.pinEntry(ctx, tx, id) })
}

// Restored completes a metadata restore inside tx: a fresh restore
// generation is recorded, the binding is set to the registry as it stands,
// and the protection points of every ready backup are re-established from
// the registry, which the older metadata knew nothing of.
func (r *backupRegistry) Restored(ctx context.Context, tx *sql.Tx) error {
	generation, err := registryNonce()
	if err != nil {
		return err
	}
	d, err := r.digest(ctx, false, "")
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE backup_control SET restore_generation=?, registry_id=? WHERE singleton=1", generation, d)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("metadata has no backup control row")
	}
	return r.Repin(ctx, tx)
}

// registryWrite names a failure to change the registry by its class, as a
// typed storage failure whose cause stays reachable.
func registryWrite(what string, err error) error {
	var me *MaintenanceError
	var re reportError
	if errors.As(err, &me) || errors.As(err, &re) {
		return err
	}
	return maintenanceError(JobErrStorage, "", what+": "+failureClass(err), err)
}

// registryRefusal names a filesystem failure around the registry's own
// files by its class only: no path reaches an error.
func registryRefusal(what string, err error) error {
	if errors.Is(err, errNotOwnerOnly) {
		return fmt.Errorf("%w: %s: %v", ErrBackupInvalid, what, errNotOwnerOnly)
	}
	return fmt.Errorf("%w: %s: %s", ErrBackupInvalid, what, failureClass(err))
}

// registryNonce is 16 random bytes as the 32 hexadecimal digits a registry
// nonce or a restore generation is written as.
func registryNonce() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
