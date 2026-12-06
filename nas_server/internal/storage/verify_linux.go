//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/mattn/go-sqlite3"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/migrations"
	"rag.local/nas/pkg/adminapi"
)

// Phases of a maintenance job as Verify and Repair report them through the
// progress callback: a fast or deep verification, the ledger pass of a
// repair, the volume pass that a confirmed repair cleans as it scans, and
// the final report.
const (
	MaintenancePhaseVerify     = "verify"
	MaintenancePhaseVerifyDeep = "verify_deep"
	MaintenancePhaseLedger     = "ledger"
	MaintenancePhaseScan       = "scan"
	MaintenancePhaseClean      = "clean"
	MaintenancePhaseDone       = "done"
)

// Job failure codes as the job manager records them. They repeat admin's
// allowlist, which storage does not import; a MaintenanceError carries one
// of them and the daemon maps it into the job record.
const (
	JobErrVolume        = "volume"
	JobErrStorage       = "storage"
	JobErrLedger        = "ledger"
	JobErrObjectMissing = "object_missing"
	JobErrObjectCorrupt = "object_corrupt"
	JobErrRefused       = "refused"
)

// Data volume conditions as Diagnose reports them and maintenance requires
// them. Unconfigured is a daemon without a data volume whose metadata holds
// no binding, a legitimate metadata-only deployment; BoundAbsent is a daemon
// without a data volume although its metadata is bound to one, so its Blocks
// cannot be served. The marker states re-derive, through the open root
// descriptor, what OpenVolume admitted at startup; the device states re-read
// the filesystem UUID udev recorded for the root descriptor's device when one
// is configured, and a volume is refused until it again names it; and
// LayoutInsecure is a users directory another account could write below.
const (
	VolumeOK               = "ok"
	VolumeUnconfigured     = "unconfigured"
	VolumeBoundAbsent      = "bound_absent"
	VolumeRootInsecure     = "root_insecure"
	VolumeMarkerMissing    = "marker_missing"
	VolumeMarkerUnreadable = "marker_unreadable"
	VolumeMarkerInsecure   = "marker_insecure"
	VolumeMarkerMismatch   = "marker_mismatch"
	VolumeDeviceMissing    = "device_missing"
	VolumeDeviceUnreadable = "device_unreadable"
	VolumeDeviceInsecure   = "device_insecure"
	VolumeUUIDUnknown      = "uuid_unknown"
	VolumeUUIDMismatch     = "uuid_mismatch"
	VolumeBindingMismatch  = "binding_mismatch"
	VolumeLayoutInsecure   = "layout_insecure"
)

// Problem kinds of a verification, as the detail for the job manager names
// them.
const (
	problemMissing     = "missing"
	problemSize        = "size"
	problemHash        = "hash"
	problemType        = "type"
	problemUnreachable = "unreachable"
	problemUnopenable  = "unopenable"
	problemUnreadable  = "unreadable"
)

const (
	// verifyPageObjects and verifyPageBytes bound one keyset page of the
	// inventory. The rows are closed before any Block is opened, so a large
	// account never holds the pool's one connection across volume I/O.
	verifyPageObjects = 512
	verifyPageBytes   = 64 << 20
	// diagnoseIntegrityPragma bounds the lines integrity_check returns and
	// diagnoseIntegrityWidth each line; diagnoseForeignKeyRows bounds the
	// violations foreign_key_check counts before it stops reading.
	diagnoseIntegrityPragma = "PRAGMA integrity_check(16)"
	diagnoseIntegrityWidth  = 200
	diagnoseForeignKeyRows  = 1000
	// diagnoseExamples bounds the account names a ledger diagnosis lists and
	// maintenanceDetailWidth the description a MaintenanceError carries.
	diagnoseExamples       = 8
	maintenanceDetailWidth = 512
)

var (
	// ErrNoDataVolume reports a maintenance action that needs the data volume
	// while the daemon runs without one. Nothing was examined or changed.
	ErrNoDataVolume = errors.New("data volume is not open")
	// ErrVerifyProblems is the cause of the error Verify returns when it found
	// problems; the error also carries MaintenanceDetail for the job manager.
	ErrVerifyProblems = errors.New("verification found problems")
	// jobCodes is every code a MaintenanceError may carry.
	jobCodes = []string{JobErrVolume, JobErrStorage, JobErrLedger, JobErrObjectMissing, JobErrObjectCorrupt, JobErrRefused}
)

// MaintenanceDetail is carried by the error of a maintenance job that failed
// for a reason the job record may name. Code is one of the JobErr codes,
// Object the validated 32 or 64 hexadecimal digit identifier of the one
// object the failure is about, or empty, and MaintenanceFailure a bounded
// description for the administrator. None carries a path, a payload or a
// raw operating-system message; the daemon turns Code and Object into its
// job record and a nonzero exit for a synchronous call.
type MaintenanceDetail interface {
	Code() string
	Object() string
	MaintenanceFailure() string
}

// MaintenanceError is the typed failure of a maintenance scan, built only by
// maintenanceError so its content is allowlisted by construction. Error
// shows the code, the object and the description; Unwrap reaches the cause,
// a sentinel such as ErrVerifyProblems or ErrVolume or the raw I/O error,
// for errors.Is and errors.As.
type MaintenanceError struct {
	code   string
	object string
	detail string
	cause  error
}

// maintenanceError builds the typed failure: an unknown code becomes storage
// and an identifier that is not 32 or 64 hexadecimal digits is dropped.
func maintenanceError(code, object, detail string, cause error) *MaintenanceError {
	if !slices.Contains(jobCodes, code) {
		code = JobErrStorage
	}
	if !validHex(object, 32) && !validHex(object, 64) {
		object = ""
	}
	return &MaintenanceError{code: code, object: object, detail: bounded(detail, maintenanceDetailWidth), cause: cause}
}

func (e *MaintenanceError) Error() string {
	s := e.code
	if e.object != "" {
		s += ":" + e.object
	}
	return s + ": " + e.detail
}

func (e *MaintenanceError) Code() string               { return e.code }
func (e *MaintenanceError) Object() string             { return e.object }
func (e *MaintenanceError) MaintenanceFailure() string { return e.Error() }
func (e *MaintenanceError) Unwrap() error              { return e.cause }

// reportError wraps the error the progress callback returned, so the scan
// hands it back to the caller as it was, whatever its class.
type reportError struct{ err error }

func (e reportError) Error() string { return e.err.Error() }

func (e reportError) Unwrap() error { return e.err }

// storageFailure leaves a typed maintenance failure, a transaction refusal,
// a context error and the callback's own error as they are and names anything
// else a storage failure whose description is the error's class, so a raw
// error never reaches a job record while its cause stays reachable.
func storageFailure(what string, err error) error {
	var me *MaintenanceError
	var te *transaction.Error
	var re reportError
	switch {
	case err == nil, errors.As(err, &me), errors.As(err, &te), errors.As(err, &re),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return maintenanceError(JobErrStorage, "", what+": "+failureClass(err), err)
}

// unwrapped hands the callback's own error back and everything else to
// storageFailure.
func unwrapped(p adminapi.MaintenanceProgress, what string, err error) (adminapi.MaintenanceProgress, error) {
	var re reportError
	if errors.As(err, &re) {
		return p, re.err
	}
	return p, storageFailure(what, err)
}

// verifyObject is one indexed Block as a keyset page holds it.
type verifyObject struct {
	key  string
	id   string
	size int64
}

// verifyProblem is one indexed Block that is not what the index says.
type verifyProblem struct {
	kind      string
	key, id   string
	want, got int64  // a length mismatch: the indexed and the stored length
	detail    string // the file type of a foreign entry, or the error class
}

// code is the job code of the problem: a Block that is not stored is missing,
// one that is stored but is not the indexed bytes is corrupt, and one whose
// directory chain cannot be entered is a storage failure about that Block.
func (p verifyProblem) code() string {
	switch p.kind {
	case problemMissing:
		return JobErrObjectMissing
	case problemUnreachable:
		return JobErrStorage
	}
	return JobErrObjectCorrupt
}

func (p verifyProblem) String() string {
	name := "block " + p.id + " in namespace " + p.key
	switch p.kind {
	case problemMissing:
		return name + " is indexed but not stored"
	case problemSize:
		return fmt.Sprintf("%s holds %d bytes; the index says %d", name, p.got, p.want)
	case problemHash:
		return name + " does not hash to its identifier"
	case problemType:
		return name + " is a " + p.detail + ", not a regular file"
	case problemUnreachable:
		return name + " is unreachable: " + p.detail
	case problemUnopenable:
		return name + " could not be opened: " + p.detail
	case problemUnreadable:
		return name + " could not be read: " + p.detail
	}
	return p.kind + ": " + name
}

// Verify examines every indexed Block, of one account when user is named and
// of every account otherwise, against the data volume. Fast mode opens each
// Block by descriptor and compares its length with the index, which tells a
// missing Block from one of another length; deep mode also hashes the bytes
// through verifyStored, which tells a same-length corruption. The inventory
// is paged by keyset in pages bounded by count and bytes and every row is
// closed before a file is touched, so no SQLite connection or transaction
// spans volume I/O. report runs after every object with the running
// progress, Bytes being the logical volume examined so far so the caller may
// pace the job, and its error ends the scan; the context is observed between
// objects and between reads. A problem is counted and the scan goes on; at
// the end Problems says how many and the error, a MaintenanceError whose
// code is that of the first problem in inventory order and whose object is
// that Block, is nil only when none was found. A cancelled or interrupted
// scan returns its progress. An unknown account is auth.ErrUserNotFound, a
// malformed one transaction.ErrInvalid, a daemon without a volume or a
// volume that no longer stands as it was admitted a volume failure. Nothing
// is written.
func (c Catalog) Verify(ctx context.Context, user string, deep bool, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error) {
	p := adminapi.MaintenanceProgress{Phase: MaintenancePhaseVerify}
	if deep {
		p.Phase = MaintenancePhaseVerifyDeep
	}
	if c.Store == nil {
		return p, errNoStore
	}
	stop := func(err error) (adminapi.MaintenanceProgress, error) {
		return unwrapped(p, "verification stopped", err)
	}
	if c.Volume == nil {
		return stop(maintenanceError(JobErrVolume, "", ErrNoDataVolume.Error(), ErrNoDataVolume))
	}
	scope := ""
	if user != "" {
		if !adminapi.ValidUsername(user) {
			return p, adminInvalid("username is malformed", nil)
		}
		key, err := adminAccountKey(ctx, c.Store.db, user)
		if err != nil {
			return p, err
		}
		scope = key
	}
	if err := c.requireVolume(ctx); err != nil {
		return stop(err)
	}
	emit := func() error {
		if report == nil {
			return nil
		}
		if err := report(p); err != nil {
			return reportError{err}
		}
		return nil
	}
	var first verifyProblem
	var missing int64
	afterKey, afterID := "", ""
	for {
		page, more, err := c.verifyPage(ctx, scope, afterKey, afterID)
		if err != nil {
			return stop(err)
		}
		for _, o := range page {
			if err := ctx.Err(); err != nil {
				return stop(err)
			}
			problem, err := c.examineBlock(ctx, o, deep)
			if err != nil {
				return stop(err)
			}
			if problem != nil {
				if p.Problems == 0 {
					first = *problem
				}
				if problem.kind == problemMissing {
					missing++
				}
				p.Problems++
			}
			p.Scanned++
			p.Bytes += o.size
			if err := emit(); err != nil {
				return stop(err)
			}
		}
		if len(page) == 0 || !more {
			break
		}
		afterKey, afterID = page[len(page)-1].key, page[len(page)-1].id
	}
	p.Phase = MaintenancePhaseDone
	if err := emit(); err != nil {
		return stop(err)
	}
	if p.Problems > 0 {
		detail := fmt.Sprintf("verification found %d problems (%d missing, %d corrupt or unreadable); first: %s", p.Problems, missing, p.Problems-missing, first)
		return p, maintenanceError(first.code(), first.id, detail, ErrVerifyProblems)
	}
	return p, nil
}

// verifyPage reads the page of indexed Blocks after the cursor, in inventory
// order and within one account when key is set. The page is bounded by count
// and by logical bytes and its rows are closed before it returns. more says
// that the inventory may continue past the page.
func (c Catalog) verifyPage(ctx context.Context, key, afterKey, afterID string) (page []verifyObject, more bool, err error) {
	query := "SELECT storage_key, id, size_bytes FROM objects WHERE kind = 1 AND (storage_key, id) > (?, ?)"
	args := []any{afterKey, afterID}
	if key != "" {
		query += " AND storage_key = ?"
		args = append(args, key)
	}
	rows, err := c.Store.db.QueryContext(ctx, query+" ORDER BY storage_key, id LIMIT ?", append(args, verifyPageObjects)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var bytes int64
	for rows.Next() {
		var o verifyObject
		if err := rows.Scan(&o.key, &o.id, &o.size); err != nil {
			return nil, false, err
		}
		page = append(page, o)
		bytes += o.size
		if bytes >= verifyPageBytes {
			return page, true, rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return page, len(page) == verifyPageObjects, nil
}

// examineBlock compares one indexed Block with what the volume stores under
// its name, by descriptor and without following a symlink. A name that is
// absent, of another type, of another length or, in deep mode, of other
// bytes is a problem; the directory chain that is not ours is ErrVolume and
// ends the scan, as does a cancelled context.
func (c Catalog) examineBlock(ctx context.Context, o verifyObject, deep bool) (*verifyProblem, error) {
	dir, err := c.Volume.blockDir(o.key, o.id, false)
	if errors.Is(err, fs.ErrNotExist) {
		return &verifyProblem{kind: problemMissing, key: o.key, id: o.id}, nil
	}
	if err != nil {
		if errors.Is(err, ErrVolume) {
			return nil, err
		}
		return &verifyProblem{kind: problemUnreachable, key: o.key, id: o.id, detail: errnoName(err)}, nil
	}
	defer dir.Close()
	st, present, err := entryStat(dir, o.id)
	if err != nil {
		return &verifyProblem{kind: problemUnreachable, key: o.key, id: o.id, detail: errnoName(err)}, nil
	}
	if !present {
		return &verifyProblem{kind: problemMissing, key: o.key, id: o.id}, nil
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return &verifyProblem{kind: problemType, key: o.key, id: o.id, detail: fileTypeName(st.Mode)}, nil
	}
	if st.Size != o.size {
		return &verifyProblem{kind: problemSize, key: o.key, id: o.id, want: o.size, got: st.Size}, nil
	}
	if !deep {
		return nil, nil
	}
	f, err := openRegular(dir, o.id)
	if errors.Is(err, fs.ErrNotExist) {
		return &verifyProblem{kind: problemMissing, key: o.key, id: o.id}, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &verifyProblem{kind: problemUnopenable, key: o.key, id: o.id, detail: errnoName(err)}, nil
	}
	verifyErr := verifyStored(ctx, f, o.id)
	closeErr := f.Close()
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case verifyErr != nil:
		leaf := leafError(verifyErr)
		if errors.Is(leaf, ErrBlockCorrupt) {
			return &verifyProblem{kind: problemHash, key: o.key, id: o.id}, nil
		}
		return &verifyProblem{kind: problemUnreadable, key: o.key, id: o.id, detail: errnoName(leaf)}, nil
	case closeErr != nil:
		return &verifyProblem{kind: problemUnreadable, key: o.key, id: o.id, detail: errnoName(leafError(closeErr))}, nil
	}
	return nil, nil
}

// markerCheck is the volume as its marker says it stands now.
type markerCheck struct {
	state string
	mode  string // the marker's permission bits as four octal digits, once it is a regular file
	err   error  // the operating-system cause of an unreadable marker
}

// marker re-reads the volume marker through the open root descriptor with
// the checks OpenVolume made, so a volume unmounted or replaced under the
// daemon is told from the one it opened. With a filesystem UUID configured
// the device behind the descriptor is checked first, as it was at startup,
// so a record that no longer names it refuses the volume before the marker
// is read. Nothing follows a symlink and no device or FIFO is opened for
// reading.
func (v *Volume) marker() markerCheck {
	// A detached mount or renamed directory still has a valid descriptor and
	// marker. Check the configured path still resolves to the same directory.
	current, err := openAbsoluteDirectory(v.path)
	if err != nil {
		return markerCheck{state: VolumeBindingMismatch, err: err}
	}
	cur, err := current.Stat()
	current.Close()
	if err != nil {
		return markerCheck{state: VolumeBindingMismatch, err: err}
	}
	opened, err := v.root.Stat()
	if err != nil {
		return markerCheck{state: VolumeRootInsecure, err: err}
	}
	if !os.SameFile(cur, opened) {
		return markerCheck{state: VolumeBindingMismatch}
	}
	if err := privateDirectory(v.root); err != nil {
		c := markerCheck{state: VolumeRootInsecure}
		if !errors.Is(err, ErrVolume) {
			c.err = err
		}
		return c
	}
	if v.uuid != "" {
		if state, err := CheckFilesystemUUID(UdevDataDir, v.root, v.uuid); err != nil {
			return markerCheck{state: state, err: errnoCause(err)}
		}
	}
	const oPath = 0x200000 // Linux O_PATH; fileAt also sets O_NOFOLLOW
	f, err := fileAt(v.root, VolumeMarker, oPath, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return markerCheck{state: VolumeMarkerMissing}
		}
		return markerCheck{state: VolumeMarkerUnreadable, err: err}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return markerCheck{state: VolumeMarkerUnreadable, err: err}
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() < 32 || st.Size() > 33 {
		return markerCheck{state: VolumeMarkerInsecure, mode: fmt.Sprintf("%04o", st.Mode().Perm())}
	}
	marker, err := fileAt(v.root, VolumeMarker, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return markerCheck{state: VolumeMarkerMissing}
		}
		return markerCheck{state: VolumeMarkerUnreadable, err: err}
	}
	defer marker.Close()
	raw, err := io.ReadAll(io.LimitReader(marker, 34))
	if err != nil {
		return markerCheck{state: VolumeMarkerUnreadable, mode: fmt.Sprintf("%04o", st.Mode().Perm()), err: err}
	}
	if string(raw) != v.id && string(raw) != v.id+"\n" {
		return markerCheck{state: VolumeMarkerMismatch, mode: fmt.Sprintf("%04o", st.Mode().Perm())}
	}
	return markerCheck{state: VolumeOK, mode: fmt.Sprintf("%04o", st.Mode().Perm())}
}

// volumeBinding reads the metadata's durable volume binding. bound is false
// when the metadata holds none, which is not a fault: the binding guards a
// restore and only a mismatch with an open volume refuses maintenance.
func (s *Store) volumeBinding(ctx context.Context) (id string, layout int64, bound bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT id, layout_version FROM data_volume WHERE singleton=1").Scan(&id, &layout)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	return id, layout, err == nil, err
}

// requireVolume checks the open volume as maintenance needs it: the marker
// re-read through the root descriptor must name the volume the daemon opened
// and the metadata binding, when there is one, must name it too. A volume in
// doubt is a volume failure and nothing below it is examined or cleaned.
// Without a volume the call passes and the caller decides what it can still
// do.
func (c Catalog) requireVolume(ctx context.Context) error {
	if c.Volume == nil {
		return nil
	}
	check := c.Volume.marker()
	if check.err != nil {
		return maintenanceError(JobErrVolume, "", "data volume is "+check.state+": "+errnoName(check.err), ErrVolume)
	}
	if check.state != VolumeOK {
		return maintenanceError(JobErrVolume, "", "data volume is "+check.state, ErrVolume)
	}
	id, layout, bound, err := c.Store.volumeBinding(ctx)
	if err != nil {
		return maintenanceError(JobErrStorage, "", "volume binding unreadable: "+failureClass(err), err)
	}
	if bound && (id != c.Volume.id || layout != 1) {
		return maintenanceError(JobErrVolume, "", "metadata is bound to another data volume", ErrVolume)
	}
	return nil
}

// ledger is an account's counters as the stored row holds them and as
// refreshQuota derives them. The stored ones are invalid when the account
// has no ledger row.
type ledger struct {
	usedBytes, reservedBytes, usedObjects, reservedObjects sql.NullInt64
}

// ledgerExpected derives an account's counters with the expressions of
// refreshQuota, without writing, and reads the stored row beside them.
const ledgerExpected = `SELECT
	(SELECT COALESCE(SUM(size_bytes),0) FROM (SELECT id, MAX(size_bytes) AS size_bytes FROM snapshot_objects WHERE storage_key=?1 AND kind=1 GROUP BY id)),
	(SELECT COALESCE(SUM(size_bytes),0) FROM (SELECT l.id, MAX(l.size_bytes) AS size_bytes FROM leases l JOIN sessions s ON s.id = l.session
		WHERE l.storage_key=?1 AND l.kind=1 AND ` + prepaidStates + `
		AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id) GROUP BY l.id)),
	(SELECT COALESCE(SUM(units),0) FROM (SELECT id, MAX(units) AS units FROM snapshot_objects WHERE storage_key=?1 GROUP BY id))
		+ (SELECT COUNT(*) FROM snapshot_objects WHERE storage_key=?1)
		+ (SELECT COUNT(*) FROM commits c WHERE c.storage_key=?1 AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=c.storage_key AND o.id=c.id)),
	(SELECT COALESCE(SUM(units),0) FROM (SELECT l.id, MAX(l.units) AS units FROM leases l JOIN sessions s ON s.id = l.session
		WHERE l.storage_key=?1 AND ` + prepaidStates + `
		AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id) GROUP BY l.id))
		+ (SELECT COUNT(*) FROM leases l JOIN sessions s ON s.id = l.session WHERE l.storage_key=?1 AND ` + prepaidStates + `),
	q.used_bytes, q.reserved_bytes, q.used_objects, q.reserved_objects
	FROM namespaces n LEFT JOIN quota_usage q ON q.username = n.username WHERE n.storage_key=?1`

// expectedLedger compares an account's ledger with what its durable
// references say, read-only.
func expectedLedger(ctx context.Context, q rowQuerier, key string) (want, got ledger, err error) {
	err = q.QueryRowContext(ctx, ledgerExpected, key).Scan(&want.usedBytes, &want.reservedBytes, &want.usedObjects, &want.reservedObjects,
		&got.usedBytes, &got.reservedBytes, &got.usedObjects, &got.reservedObjects)
	return want, got, err
}

// skewed reports whether the stored counters differ from the derived ones or
// are missing altogether.
func skewed(want, got ledger) bool {
	return !got.usedBytes.Valid || !got.reservedBytes.Valid || !got.usedObjects.Valid || !got.reservedObjects.Valid ||
		want.usedBytes.Int64 != got.usedBytes.Int64 || want.reservedBytes.Int64 != got.reservedBytes.Int64 ||
		want.usedObjects.Int64 != got.usedObjects.Int64 || want.reservedObjects.Int64 != got.reservedObjects.Int64
}

// eachAccount visits every bound account's namespace key and name in storage
// order, one lookup at a time, so no row is held while one is visited.
func (s *Store) eachAccount(ctx context.Context, visit func(key, name string) error) error {
	var after string
	for {
		var key, name string
		err := s.db.QueryRowContext(ctx, "SELECT storage_key, username FROM namespaces WHERE username IS NOT NULL AND storage_key > ? ORDER BY storage_key LIMIT 1", after).Scan(&key, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(key, name); err != nil {
			return err
		}
		after = key
	}
}

// Diagnose reports the daemon's health without changing anything: the schema
// version, SQLite's settings, integrity and file privacy, the data volume's
// marker, binding and space, the quota ledgers against their durable
// references, and the intents that recovery owns. The report is returned with
// a nil error whenever it was produced, ok false included; the caller turns
// an unhealthy report into its own refusal. Each section keeps its evidence
// and its own ok flag even when its check failed, in which case error names
// the failure's class. Nothing is repaired here: a ledger skew is reported,
// never refreshed, and integrity_check only reads. A failed check's detail,
// and the problems list beside it, are sentences from the catalog rendered in
// the reader's language (i18n.FromContext, English by default) over the
// section's own facts: error classes, integrity lines, states, counts and
// identifiers are the only text inserted; no path, payload or credential is
// reported.
func (c Catalog) Diagnose(ctx context.Context) (map[string]any, error) {
	if c.Store == nil {
		return nil, errNoStore
	}
	lang := i18n.FromContext(ctx)
	schema := c.diagnoseSchema(ctx)
	sqlite, sysDev := c.diagnoseSQLite(ctx)
	volume := c.diagnoseVolume(ctx, sysDev)
	ledger := c.diagnoseLedger(ctx)
	intents := c.diagnoseIntents(ctx)
	problems := []string{}
	checks := []adminapi.DiagnosticCheck{}
	add := func(name string, ok bool, why finding) {
		check := adminapi.DiagnosticCheck{Check: name, Status: "ok"}
		if !ok {
			check.Status = "fail"
			check.Detail = i18n.Text(lang, why.key, why.args...)
			problems = append(problems, i18n.Text(lang, "doctor.problem", "check", name, "detail", check.Detail))
		}
		checks = append(checks, check)
	}
	add("schema", schema.OK, schema.finding())
	add("sqlite", sqlite.OK, sqlite.finding())
	add("volume", volume.OK, volume.finding())
	add("ledger", ledger.OK, ledger.finding())
	add("intents", intents.OK, intents.finding())
	return map[string]any{
		"ok": len(problems) == 0, "schema": schema, "sqlite": sqlite, "volume": volume,
		"ledger": ledger, "intents": intents, "problems": problems, "checks": checks,
	}, nil
}

// ragApplicationID is the application_id every ragd database carries.
const ragApplicationID = 0x52414744 // RAGD

// SchemaDiagnosis is the metadata schema against the one this build runs.
type SchemaDiagnosis struct {
	OK            bool   `json:"ok"`
	ApplicationID int64  `json:"application_id"`
	Version       int64  `json:"user_version"`
	Latest        int64  `json:"latest_version"`
	Error         string `json:"error,omitempty"`
}

// finding is the narrative of one unhealthy check: a stable message key
// with the section's own facts as named arguments, for Diagnose to render in
// the reader's language. The section beside it keeps the facts themselves.
type finding struct {
	key  string
	args []any
}

func (d SchemaDiagnosis) finding() finding {
	if d.Error != "" {
		return finding{"doctor.schema.unreadable", []any{"class", d.Error}}
	}
	return finding{"doctor.schema.mismatch", []any{"version", d.Version, "application_id", d.ApplicationID, "latest_version", migrations.Latest, "build_application_id", ragApplicationID}}
}

func (c Catalog) diagnoseSchema(ctx context.Context) SchemaDiagnosis {
	d := SchemaDiagnosis{Latest: migrations.Latest}
	err := c.Store.db.QueryRowContext(ctx, "SELECT application_id, user_version FROM pragma_application_id, pragma_user_version").Scan(&d.ApplicationID, &d.Version)
	if err != nil {
		d.Error = failureClass(err)
		return d
	}
	d.OK = d.ApplicationID == ragApplicationID && d.Version == migrations.Latest
	return d
}

// SQLiteDiagnosis is the metadata database: its durability settings, what
// integrity_check and foreign_key_check read, the privacy of its file and
// directory, and the space of its device.
type SQLiteDiagnosis struct {
	OK                   bool         `json:"ok"`
	JournalMode          string       `json:"journal_mode"`
	Synchronous          int64        `json:"synchronous"`
	IntegrityCheck       []string     `json:"integrity_check"`
	ForeignKeyViolations int64        `json:"foreign_key_violations"`
	FileMode             string       `json:"file_mode,omitempty"`
	DirectoryMode        string       `json:"directory_mode,omitempty"`
	Private              bool         `json:"private"`
	Space                *DeviceSpace `json:"space"`
	Error                string       `json:"error,omitempty"`
	IntegrityError       string       `json:"integrity_error,omitempty"`
	fileMissing          bool         // local rendering fact; preserve the existing JSON error field
}

func (d SQLiteDiagnosis) finding() finding {
	switch {
	case d.fileMissing:
		return finding{key: "doctor.sqlite.file_missing"}
	case d.Error != "":
		return finding{"doctor.sqlite.unreadable", []any{"class", d.Error}}
	case d.IntegrityError != "":
		return finding{"doctor.sqlite.integrity_unreadable", []any{"class", d.IntegrityError}}
	case len(d.IntegrityCheck) == 0:
		return finding{key: "doctor.sqlite.integrity_empty"}
	case len(d.IntegrityCheck) != 1 || d.IntegrityCheck[0] != "ok":
		return finding{"doctor.sqlite.integrity_lines", []any{"lines", len(d.IntegrityCheck), "first", d.IntegrityCheck[0]}}
	case d.ForeignKeyViolations > 0:
		return finding{"doctor.sqlite.foreign_keys", []any{"count", d.ForeignKeyViolations}}
	case !d.Private:
		return finding{key: "doctor.sqlite.not_private"}
	case !strings.EqualFold(d.JournalMode, "wal") || d.Synchronous != 2:
		return finding{"doctor.sqlite.settings", []any{"journal_mode", d.JournalMode, "synchronous", d.Synchronous}}
	}
	return finding{key: "doctor.unhealthy"}
}

// diagnoseSQLite reads the settings and the privacy of the metadata file and
// runs the integrity checks on a private read-only connection, so the pool's
// one connection stays free for requests. It also returns the device the
// database is on, for the same-device check of the volume.
func (c Catalog) diagnoseSQLite(ctx context.Context) (d SQLiteDiagnosis, sysDev uint64) {
	d.IntegrityCheck = []string{}
	st, present, err := adminLstat(c.Store.path)
	switch {
	case err != nil:
		d.Error = failureClass(err)
	case !present:
		d.fileMissing = true
		d.Error = "database file is missing" // existing structured value, independent of reader language
	default:
		sysDev = uint64(st.Dev)
		d.FileMode = fmt.Sprintf("%04o", st.Mode&0777)
		d.Private = st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Mode&0077 == 0
		if dir, present, err := adminLstat(filepath.Dir(c.Store.path)); err != nil {
			d.Error = failureClass(err)
		} else if present {
			d.DirectoryMode = fmt.Sprintf("%04o", dir.Mode&0777)
			d.Private = d.Private && dir.Mode&syscall.S_IFMT == syscall.S_IFDIR && dir.Mode&0022 == 0
		} else {
			d.Private = false
		}
		if space, err := adminPathSpace(c.Store.path); err == nil {
			d.Space = &space
		}
	}
	mode, sync, err := c.Store.Durability(ctx)
	if err != nil {
		d.Error = failureClass(err)
	}
	d.JournalMode, d.Synchronous = mode, int64(sync)
	lines, violations, err := c.Store.integrityCheck(ctx)
	d.IntegrityCheck, d.ForeignKeyViolations = lines, violations
	if err != nil {
		d.IntegrityError = failureClass(err)
	}
	d.OK = d.Error == "" && d.IntegrityError == "" && d.Private && strings.EqualFold(d.JournalMode, "wal") && d.Synchronous == 2 &&
		len(d.IntegrityCheck) == 1 && d.IntegrityCheck[0] == "ok" && d.ForeignKeyViolations == 0
	return d, sysDev
}

// integrityCheck runs PRAGMA integrity_check and PRAGMA foreign_key_check on
// a private read-only connection to the same file and closes it again.
// Nothing is written: a corruption is reported, never repaired.
func (s *Store) integrityCheck(ctx context.Context) (lines []string, violations int64, err error) {
	u := url.URL{Scheme: "file", Path: s.path, RawQuery: "mode=ro&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, 0, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, diagnoseIntegrityPragma)
	if err != nil {
		return nil, 0, err
	}
	lines = []string{}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return nil, 0, err
		}
		lines = append(lines, integrityLine(line))
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, 0, err
	}
	rows, err = db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return lines, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		violations++
		if violations >= diagnoseForeignKeyRows {
			break
		}
	}
	return lines, violations, rows.Err()
}

// firstLine is the first integrity line of a report, or "nothing" without one.
func firstLine(lines []string) string {
	if len(lines) == 0 {
		return "nothing"
	}
	return lines[0]
}

// integrityLine admits one line of integrity_check into the report. SQLite
// composes its lines of fixed phrases, schema object names and numbers (page,
// rowid), never of row values; the line is still cut to its width and kept
// only while it is plain text of the kind those phrases use, so a database
// corrupted into producing anything else shows "[non-text line]" instead.
func integrityLine(line string) string {
	line = bounded(line, diagnoseIntegrityWidth)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" _.:/%()<>+=,;'*-[]#", c) >= 0 {
			continue
		}
		return "[non-text line]"
	}
	return line
}

// VolumeDiagnosis is the data volume: whether one is open, how its marker
// stands, the metadata binding and the space of its device. With no volume
// open, Unconfigured with no binding is healthy and BoundAbsent is not. The
// device fields name the block device the kernel reports for the open root
// and, when udev's record for it can be read and is canonical, the filesystem
// UUID it carries: what an operator pins, or the wrong disk's UUID on a
// mismatch. A record that cannot be trusted names nothing.
type VolumeDiagnosis struct {
	OK             bool         `json:"ok"`
	Configured     bool         `json:"configured"`
	State          string       `json:"state"`
	ID             string       `json:"id,omitempty"`
	FilesystemUUID string       `json:"filesystem_uuid,omitempty"`
	Device         string       `json:"device,omitempty"`
	DeviceUUID     string       `json:"device_uuid,omitempty"`
	Bound          bool         `json:"bound"`
	BoundID        *string      `json:"bound_id"`
	Layout         int64        `json:"layout_version,omitempty"`
	MarkerMode     string       `json:"marker_mode,omitempty"`
	RootMode       string       `json:"root_mode,omitempty"`
	SameDevice     bool         `json:"same_device"`
	Space          *DeviceSpace `json:"space"`
	Error          string       `json:"error,omitempty"`
}

func (d VolumeDiagnosis) finding() finding {
	if d.Error != "" {
		return finding{"doctor.volume.state_error", []any{"state", d.State, "error", d.Error}}
	}
	switch d.State {
	case VolumeUnconfigured, VolumeBoundAbsent, VolumeRootInsecure, VolumeMarkerMissing, VolumeMarkerUnreadable,
		VolumeMarkerInsecure, VolumeMarkerMismatch, VolumeDeviceMissing, VolumeDeviceUnreadable, VolumeDeviceInsecure,
		VolumeUUIDUnknown, VolumeUUIDMismatch, VolumeBindingMismatch, VolumeLayoutInsecure:
		return finding{"doctor.volume.state." + d.State, nil}
	}
	return finding{"doctor.volume.state.unknown", []any{"state", d.State}}
}

// diagnoseVolume reads the binding and, with a volume open, its marker, root
// and device through the open descriptors.
func (c Catalog) diagnoseVolume(ctx context.Context, sysDev uint64) VolumeDiagnosis {
	d := VolumeDiagnosis{State: VolumeUnconfigured}
	id, layout, bound, err := c.Store.volumeBinding(ctx)
	if err != nil {
		d.Error = failureClass(err)
	}
	if bound {
		d.Bound, d.BoundID, d.Layout = true, &id, layout
	}
	if c.Volume == nil {
		if bound {
			d.State = VolumeBoundAbsent
		}
		d.OK = err == nil && !bound
		return d
	}
	d.Configured, d.ID = true, c.Volume.id
	d.FilesystemUUID = c.Volume.uuid
	check := c.Volume.marker()
	d.State, d.MarkerMode = check.state, check.mode
	if check.err != nil {
		d.Error = errnoName(check.err)
	}
	device, uuid, _, devErr := deviceRecord(UdevDataDir, c.Volume.root)
	d.Device = device
	if devErr == nil {
		d.DeviceUUID = uuid
	}
	var data syscall.Stat_t
	if err := syscall.Fstat(int(c.Volume.root.Fd()), &data); err == nil {
		d.RootMode = fmt.Sprintf("%04o", data.Mode&0777)
		d.SameDevice = sysDev != 0 && uint64(data.Dev) == sysDev
	}
	var fsst syscall.Statfs_t
	if err := syscall.Fstatfs(int(c.Volume.root.Fd()), &fsst); err == nil {
		if space, err := adminDeviceSpace(&fsst); err == nil {
			d.Space = &space
		}
	}
	if d.State == VolumeOK && bound && (id != c.Volume.id || layout != 1) {
		d.State = VolumeBindingMismatch
	}
	if d.State == VolumeOK {
		if users, err := fileAt(c.Volume.root, "users", syscall.O_RDONLY|syscall.O_DIRECTORY, 0); err == nil {
			err = privateDirectory(users)
			users.Close()
			if err != nil {
				d.State = VolumeLayoutInsecure
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			d.State = VolumeLayoutInsecure
			d.Error = errnoName(err)
		}
	}
	d.OK = err == nil && check.err == nil && d.Error == "" && d.State == VolumeOK
	return d
}

// LedgerDiagnosis is every account's quota counters against the durable
// references refreshQuota derives them from. Examples names a few skewed
// accounts; nothing is refreshed here.
type LedgerDiagnosis struct {
	OK       bool     `json:"ok"`
	Accounts int64    `json:"accounts"`
	Skewed   int64    `json:"skewed"`
	Examples []string `json:"examples"`
	Error    string   `json:"error,omitempty"`
}

func (d LedgerDiagnosis) finding() finding {
	switch {
	case d.Error != "":
		return finding{"doctor.ledger.unreadable", []any{"class", d.Error}}
	case d.Skewed == 1 && len(d.Examples) == 1:
		return finding{"doctor.ledger.skewed_one", []any{"account", d.Examples[0]}}
	}
	return finding{"doctor.ledger.skewed_many", []any{"skewed", d.Skewed, "accounts", d.Accounts}}
}

func (c Catalog) diagnoseLedger(ctx context.Context) LedgerDiagnosis {
	d := LedgerDiagnosis{OK: true, Examples: []string{}}
	err := c.Store.eachAccount(ctx, func(key, name string) error {
		d.Accounts++
		want, got, err := expectedLedger(ctx, c.Store.db, key)
		if err != nil {
			return err
		}
		if skewed(want, got) {
			d.Skewed++
			if len(d.Examples) < diagnoseExamples {
				d.Examples = append(d.Examples, name)
			}
		}
		return nil
	})
	if err != nil {
		d.Error = failureClass(err)
	}
	d.OK = err == nil && d.Skewed == 0
	return d
}

// IntentsDiagnosis counts what recovery owns: Block writes a crash
// journaled, those of them no session leases any more, lifecycle scopes
// still pending and the sessions in flight. A pending lifecycle intent while
// the daemon is online means startup recovery did not finish.
type IntentsDiagnosis struct {
	OK             bool   `json:"ok"`
	Block          int64  `json:"block_intents"`
	UnleasedBlock  int64  `json:"unleased_block_intents"`
	Lifecycle      int64  `json:"lifecycle_intents"`
	ActiveSessions int64  `json:"active_sessions"`
	Error          string `json:"error,omitempty"`
}

func (d IntentsDiagnosis) finding() finding {
	if d.Error != "" {
		return finding{"doctor.intents.unreadable", []any{"class", d.Error}}
	}
	if d.Lifecycle == 1 {
		return finding{"doctor.intents.pending_one", []any{"count", d.Lifecycle}}
	}
	return finding{"doctor.intents.pending", []any{"count", d.Lifecycle}}
}

func (c Catalog) diagnoseIntents(ctx context.Context) IntentsDiagnosis {
	d := IntentsDiagnosis{OK: true}
	for _, q := range []struct {
		query string
		dst   *int64
	}{
		{"SELECT count(*) FROM block_intents", &d.Block},
		{"SELECT count(*) FROM block_intents b WHERE NOT EXISTS (SELECT 1 FROM leases l WHERE l.storage_key = b.storage_key AND l.id = b.id)", &d.UnleasedBlock},
		{"SELECT count(*) FROM lifecycle_intents", &d.Lifecycle},
		{"SELECT count(*) FROM sessions WHERE state IN " + activeStatesIn, &d.ActiveSessions},
	} {
		if err := c.Store.db.QueryRowContext(ctx, q.query).Scan(q.dst); err != nil {
			d.Error = failureClass(err)
			d.OK = false
		}
	}
	d.OK = d.OK && d.Lifecycle == 0
	return d
}

// entryStat is what the filesystem holds for name below dir, read through an
// O_PATH descriptor so no symlink is followed and no device or FIFO is
// opened; present is false for a name that vanished since the directory was
// read.
func entryStat(dir *os.File, name string) (st syscall.Stat_t, present bool, err error) {
	const oPath = 0x200000 // Linux O_PATH; fileAt also sets O_NOFOLLOW
	f, err := fileAt(dir, name, oPath, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, false, nil
		}
		return st, true, err
	}
	defer f.Close()
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, false, nil
		}
		return st, true, err
	}
	return st, true, nil
}

// fileTypeName names the type of a directory entry that is not a regular
// file.
func fileTypeName(mode uint32) string {
	switch mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		return "directory"
	case syscall.S_IFLNK:
		return "symlink"
	case syscall.S_IFIFO:
		return "fifo"
	case syscall.S_IFSOCK:
		return "socket"
	case syscall.S_IFCHR, syscall.S_IFBLK:
		return "device"
	}
	return "file"
}

// sqliteCodeName names a SQLite primary result code. The driver's own text is
// SQLite's message, which may carry detail, so the name is built here.
func sqliteCodeName(code sqlite3.ErrNo) string {
	switch code {
	case sqlite3.ErrError:
		return "SQLITE_ERROR"
	case sqlite3.ErrInternal:
		return "SQLITE_INTERNAL"
	case sqlite3.ErrPerm:
		return "SQLITE_PERM"
	case sqlite3.ErrAbort:
		return "SQLITE_ABORT"
	case sqlite3.ErrBusy:
		return "SQLITE_BUSY"
	case sqlite3.ErrLocked:
		return "SQLITE_LOCKED"
	case sqlite3.ErrNomem:
		return "SQLITE_NOMEM"
	case sqlite3.ErrReadonly:
		return "SQLITE_READONLY"
	case sqlite3.ErrInterrupt:
		return "SQLITE_INTERRUPT"
	case sqlite3.ErrIoErr:
		return "SQLITE_IOERR"
	case sqlite3.ErrCorrupt:
		return "SQLITE_CORRUPT"
	case sqlite3.ErrNotFound:
		return "SQLITE_NOTFOUND"
	case sqlite3.ErrFull:
		return "SQLITE_FULL"
	case sqlite3.ErrCantOpen:
		return "SQLITE_CANTOPEN"
	case sqlite3.ErrProtocol:
		return "SQLITE_PROTOCOL"
	case sqlite3.ErrEmpty:
		return "SQLITE_EMPTY"
	case sqlite3.ErrSchema:
		return "SQLITE_SCHEMA"
	case sqlite3.ErrTooBig:
		return "SQLITE_TOOBIG"
	case sqlite3.ErrConstraint:
		return "SQLITE_CONSTRAINT"
	case sqlite3.ErrMismatch:
		return "SQLITE_MISMATCH"
	case sqlite3.ErrMisuse:
		return "SQLITE_MISUSE"
	case sqlite3.ErrNoLFS:
		return "SQLITE_NOLFS"
	case sqlite3.ErrAuth:
		return "SQLITE_AUTH"
	case sqlite3.ErrFormat:
		return "SQLITE_FORMAT"
	case sqlite3.ErrRange:
		return "SQLITE_RANGE"
	case sqlite3.ErrNotADB:
		return "SQLITE_NOTADB"
	case sqlite3.ErrNotice:
		return "SQLITE_NOTICE"
	case sqlite3.ErrWarning:
		return "SQLITE_WARNING"
	}
	return "SQLITE_" + strconv.Itoa(int(code))
}

// errnoName names the operating-system error anywhere in err's chain, or the
// context state, or "error": a bounded class that carries no path.
func errnoName(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errnoLabel(errno)
	}
	return failureClass(err)
}

// errnoLabel is the name of an errno this daemon may meet, or "errno N" for
// any other: a fixed label, never the system's message.
func errnoLabel(errno syscall.Errno) string {
	switch errno {
	case syscall.EACCES:
		return "EACCES"
	case syscall.EAGAIN:
		return "EAGAIN"
	case syscall.EBADF:
		return "EBADF"
	case syscall.EBUSY:
		return "EBUSY"
	case syscall.EDEADLK:
		return "EDEADLK"
	case syscall.EDQUOT:
		return "EDQUOT"
	case syscall.EEXIST:
		return "EEXIST"
	case syscall.EFAULT:
		return "EFAULT"
	case syscall.EFBIG:
		return "EFBIG"
	case syscall.EINTR:
		return "EINTR"
	case syscall.EINVAL:
		return "EINVAL"
	case syscall.EIO:
		return "EIO"
	case syscall.EISDIR:
		return "EISDIR"
	case syscall.ELOOP:
		return "ELOOP"
	case syscall.EMFILE:
		return "EMFILE"
	case syscall.EMLINK:
		return "EMLINK"
	case syscall.ENAMETOOLONG:
		return "ENAMETOOLONG"
	case syscall.ENFILE:
		return "ENFILE"
	case syscall.ENOBUFS:
		return "ENOBUFS"
	case syscall.ENODATA:
		return "ENODATA"
	case syscall.ENODEV:
		return "ENODEV"
	case syscall.ENOENT:
		return "ENOENT"
	case syscall.ENOMEM:
		return "ENOMEM"
	case syscall.ENOSPC:
		return "ENOSPC"
	case syscall.ENOTDIR:
		return "ENOTDIR"
	case syscall.ENOTEMPTY:
		return "ENOTEMPTY"
	case syscall.ENOTSUP:
		return "ENOTSUP"
	case syscall.ENXIO:
		return "ENXIO"
	case syscall.EOVERFLOW:
		return "EOVERFLOW"
	case syscall.EPERM:
		return "EPERM"
	case syscall.EPIPE:
		return "EPIPE"
	case syscall.EROFS:
		return "EROFS"
	case syscall.ESTALE:
		return "ESTALE"
	case syscall.ETXTBSY:
		return "ETXTBSY"
	case syscall.EXDEV:
		return "EXDEV"
	}
	return "errno " + strconv.Itoa(int(errno))
}

// failureClass names an error's class without its text, which may carry a
// path or a statement: the SQLite result code with its system errno, an
// errno, a context state or "error".
func failureClass(err error) string {
	var sqlite sqlite3.Error
	if errors.As(err, &sqlite) {
		name := sqliteCodeName(sqlite.Code)
		if sqlite.ExtendedCode != sqlite.Code.Extend(0) {
			name += "/" + strconv.Itoa(int(sqlite.ExtendedCode))
		}
		if sqlite.SystemErrno != 0 {
			name += "/" + errnoLabel(sqlite.SystemErrno)
		}
		return name
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errnoLabel(errno)
	}
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, fs.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, fs.ErrPermission):
		return "EACCES"
	}
	return "error"
}

// leafError unwraps err to its deepest cause.
func leafError(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// bounded cuts s to n bytes; the texts it bounds are ASCII classes, hex
// identifiers and SQLite messages.
func bounded(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
