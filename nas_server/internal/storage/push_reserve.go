//go:build linux

package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"time"

	"github.com/mattn/go-sqlite3"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
	"rag.local/nas/pkg/objectfmt"
)

// Physical admission estimates. PutBlock allocates a Block's whole extent in
// filesystem units before the first byte and each published Block also costs
// its directory entry; an interrupted writer leaves a temporary behind until
// the sweep. SQLite grows by the pages a transaction dirties, which the WAL
// holds a second time until a checkpoint.
const (
	allocationUnit uint64 = 4096
	sqliteRowBytes uint64 = 256
	// safetyNumerator/safetyDenominator is the slack kept for temporaries
	// and fragmentation on top of the rounded estimates.
	safetyNumerator   uint64 = 17
	safetyDenominator uint64 = 16

	// manifestDomain and a zero byte precede the raw part digests in the
	// manifest hash.
	manifestDomain = "rag-push-manifest-v1"
	// walkDepthCap lets the closure walk descend one level past the format's
	// maximum so an over-deep snapshot is reported by the depth check rather
	// than by the walk running out of bound; a cycle ends the same way.
	walkDepthCap = objectfmt.MaxDepth + 1

	// prepaidStates makes a lease a prepaid reservation: a push or restore
	// session that is still running. A pull lease is a read and never charges.
	prepaidStates = "s.operation IN ('push','restore') AND s.state IN ('RESERVED','UPLOADING','VERIFYING')"
	// candidateOrPrepaid is the set of leases whose Blocks may still have to be
	// written: those of the session being reserved and of every running push
	// or restore session, across every account on the volume.
	candidateOrPrepaid = `s.operation IN ('push','restore') AND (l.session = ? OR s.state IN ('RESERVED','UPLOADING','VERIFYING'))`
	// otherPrepaidLease matches a lease another running session of the same
	// namespace holds on the same object.
	otherPrepaidLease = `SELECT 1 FROM leases m JOIN sessions s ON s.id = m.session
	WHERE m.storage_key = l.storage_key AND m.id = l.id AND m.session <> l.session AND ` + prepaidStates
)

// reserveRefusal is a transaction.Error that also unwraps to a transaction
// sentinel, so a caller may match on the code with errors.As or on the class
// with errors.Is.
type reserveRefusal struct {
	err      *transaction.Error
	sentinel error
	detail   string
}

func (e *reserveRefusal) Error() string { return e.err.Code + ": " + e.detail }

func (e *reserveRefusal) Unwrap() error { return e.sentinel }

func (e *reserveRefusal) As(target any) bool {
	if t, ok := target.(**transaction.Error); ok {
		*t = e.err
		return true
	}
	return false
}

func refuse(code string, sentinel error, detail string, details map[string]any) error {
	return &reserveRefusal{err: &transaction.Error{Code: code, Details: details}, sentinel: sentinel, detail: detail}
}

func reserveInvalid(detail string, details map[string]any) error {
	return refuse("invalid", transaction.ErrInvalid, detail, details)
}

func reserveIncomplete(object, reason string) error {
	return refuse("incomplete", transaction.ErrIncomplete, reason+": "+object, map[string]any{"object": object, "reason": reason})
}

func reserveConflict(detail string, details map[string]any) error {
	return refuse("state_conflict", transaction.ErrConflict, detail, details)
}

func reserveInsufficient(details map[string]any) error {
	return refuse("insufficient_storage", nil, "physical capacity is insufficient", details)
}

// reserveBusy reports a locked metadata database as the transaction
// package's busy class; every other error passes through.
func reserveBusy(err error) error {
	if ClaimConflict(err) {
		return refuse("busy", transaction.ErrBusy, "block is being collected; retry reservation", nil)
	}
	var sqlite sqlite3.Error
	if errors.As(err, &sqlite) && (sqlite.Code == sqlite3.ErrBusy || sqlite.Code == sqlite3.ErrLocked) {
		return refuse("busy", transaction.ErrBusy, "metadata database is locked", nil)
	}
	return err
}

// Reserve seals the manifest of session sid against a disk observation the
// caller already holds. ReserveLive takes the observation inside the write
// transaction instead; the daemon uses that so a Block published between the
// statfs calls and the reservation is already paid for.
func (s *Store) Reserve(ctx context.Context, owner, sid string, in transaction.Seal, budget transaction.DiskBudget) (transaction.Session, error) {
	return s.ReserveLive(ctx, owner, sid, in, func() (transaction.DiskBudget, error) { return budget, nil })
}

// ReserveLive seals the manifest of push session sid and admits its snapshot
// in one SQLite write transaction. Every part and descriptor is verified, the
// structured payloads are staged into the inventory, the closure is recorded
// and leased, and the logical quota and the physical capacity are checked
// against everything else the volume still owes before the session becomes
// RESERVED. sample runs inside that transaction right before the physical
// check and before commit. Any refusal leaves nothing behind.
func (s *Store) ReserveLive(ctx context.Context, owner, sid string, in transaction.Seal, sample func() (transaction.DiskBudget, error)) (transaction.Session, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) || in.Parts < 1 || in.Parts > transaction.MaxParts || sample == nil {
		return transaction.Session{}, reserveInvalid("malformed reserve request", nil)
	}
	if !validObjectID(in.ManifestHash) {
		return transaction.Session{}, reserveInvalid("manifest_hash is not 64 lowercase hex digits", nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, reserveBusy(err)
	}
	defer tx.Rollback()
	session, err := reserveTx(ctx, tx, owner, sid, in, sample)
	if err != nil {
		return transaction.Session{}, reserveBusy(err)
	}
	if err := tx.Commit(); err != nil {
		return transaction.Session{}, reserveBusy(err)
	}
	return session, nil
}

func reserveTx(ctx context.Context, tx *sql.Tx, owner, sid string, in transaction.Seal, sample func() (transaction.DiskBudget, error)) (transaction.Session, error) {
	session, sealed, err := sealedSession(ctx, tx, owner, sid, in)
	if err != nil || sealed {
		return session, err
	}
	if err := verifySealParts(ctx, tx, sid, in); err != nil {
		return transaction.Session{}, err
	}
	staging, err := stageDescriptors(ctx, tx, session, owner)
	if err != nil {
		return transaction.Session{}, err
	}
	if err := verifyClosure(ctx, tx, session); err != nil {
		return transaction.Session{}, err
	}
	if err := admitReserve(ctx, tx, session, owner, staging, sample); err != nil {
		return transaction.Session{}, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE sessions SET state='RESERVED', manifest_hash=?, part_count=? WHERE id=? AND state='CREATED'`, in.ManifestHash, in.Parts, sid)
	if err != nil {
		return transaction.Session{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return transaction.Session{}, err
	} else if n != 1 {
		return transaction.Session{}, reserveConflict("session left CREATED during reserve", nil)
	}
	if err := refreshQuota(ctx, tx, session.StorageKey); err != nil {
		return transaction.Session{}, err
	}
	session.State = sessionReserved
	return session, nil
}

// sealedSession loads the session of an active owner inside tx and reports
// whether it is already sealed with exactly this seal, which is an idempotent
// retry that must change nothing. A live session whose lease has lapsed, a
// terminated one, or one sealed with another manifest is refused; a
// committed one answers with its stored seal.
func sealedSession(ctx context.Context, tx *sql.Tx, owner, sid string, in transaction.Seal) (transaction.Session, bool, error) {
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return transaction.Session{}, false, err
	}
	if session.Operation != "push" && session.Operation != "restore" {
		return transaction.Session{}, false, refuse("not_found", transaction.ErrNotFound, "operation does not reserve", nil)
	}
	switch session.State {
	case sessionCreated, sessionReserved, sessionUploading, sessionVerifying:
		if !live(session, time.Now().UnixNano()) {
			return transaction.Session{}, false, reserveConflict("session lease expired", nil)
		}
		if session.State == sessionCreated {
			return session, false, nil
		}
	case sessionCommitted:
	default:
		return transaction.Session{}, false, reserveConflict("session is "+session.State, nil)
	}
	var parts int
	var hash string
	if err := tx.QueryRowContext(ctx, `SELECT part_count, manifest_hash FROM sessions WHERE id=?`, sid).Scan(&parts, &hash); err != nil {
		return transaction.Session{}, false, err
	}
	if parts == in.Parts && hash == in.ManifestHash {
		return session, true, nil
	}
	return transaction.Session{}, false, reserveConflict("session is already sealed with another manifest", map[string]any{"parts": parts, "manifest_hash": hash})
}

// verifySealParts requires parts 0..N-1 exactly once, within the part bound,
// and the untyped SHA-256 over the domain, a zero byte and the raw body
// digests to equal the claimed manifest hash.
func verifySealParts(ctx context.Context, tx *sql.Tx, sid string, in transaction.Seal) error {
	rows, err := tx.QueryContext(ctx, `SELECT part, digest, size_bytes FROM manifest_parts WHERE session=? ORDER BY part`, sid)
	if err != nil {
		return err
	}
	defer rows.Close()
	hash := sha256.New()
	hash.Write([]byte(manifestDomain))
	hash.Write([]byte{0})
	count := 0
	for rows.Next() {
		if count&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var part int
		var digest []byte
		var size int64
		if err := rows.Scan(&part, &digest, &size); err != nil {
			return err
		}
		if part != count {
			return reserveInvalid("manifest parts must be numbered contiguously from 0", map[string]any{"part": part, "expected": count})
		}
		if len(digest) != 32 || size < 1 || size > transaction.MaxPartBytes {
			return reserveInvalid("stored manifest part is malformed", map[string]any{"part": part})
		}
		hash.Write(digest)
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != in.Parts {
		return reserveInvalid("parts must name every uploaded part", map[string]any{"uploaded": count, "claimed": in.Parts})
	}
	if hex.EncodeToString(hash.Sum(nil)) != in.ManifestHash {
		return reserveInvalid("manifest_hash does not cover the stored parts", nil)
	}
	return nil
}

// staging counts what stageDescriptors did, for the capacity estimates.
type staging struct {
	leases   int64 // snapshot objects leased, one row each
	edges    int64 // declared edges verified, as many index rows at most
	newBytes int64 // structured payload bytes new to the inventory
}

// stageDescriptors streams the session's descriptors once, in identifier
// order, holding one payload at a time. A Block descriptor must carry no
// payload; a File, Tree or Commit must hash to its identifier under its kind,
// decode canonically and declare exactly the references its part recorded.
// Only then do its bytes enter the inventory through insertObject. Every
// descriptor becomes a lease of one unit plus one per Tree entry. The target
// Commit is checked against the session request: the author is the owner and
// its single parent is the base the session was created against, or none for
// an empty repository.
func stageDescriptors(ctx context.Context, tx *sql.Tx, session transaction.Session, owner string) (staging, error) {
	var st staging
	key, sid := session.StorageKey, session.ID
	var count, fresh int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM staged_objects WHERE session=?`, sid).Scan(&count); err != nil {
		return st, err
	}
	if count > transaction.MaxSnapshotObjects {
		return st, reserveInvalid("snapshot has more descriptors than the limit", map[string]any{"objects": count, "limit": transaction.MaxSnapshotObjects})
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(size_bytes),0) FROM staged_objects d
		WHERE d.session=? AND d.kind<>1 AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=? AND o.id=d.id)`, sid, key).Scan(&fresh, &st.newBytes); err != nil {
		return st, err
	}
	lease, err := tx.PrepareContext(ctx, `INSERT INTO leases(session,storage_key,id,kind,size_bytes,units) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return st, err
	}
	defer lease.Close()
	rows, err := tx.QueryContext(ctx, `SELECT id, kind, size_bytes, payload FROM staged_objects WHERE session=?`, sid)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	target := false
	for rows.Next() {
		if st.leases&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return st, err
			}
		}
		var id string
		var kind int
		var size int64
		var payload []byte
		if err := rows.Scan(&id, &kind, &size, &payload); err != nil {
			return st, err
		}
		units, edges, err := inspectDescriptor(id, kind, size, payload)
		if err != nil {
			return st, err
		}
		if len(edges) > 0 || kind != int(objectfmt.Block) {
			if kind == int(objectfmt.Commit) && id == session.Target {
				if err := verifyTargetCommit(payload, owner, session.BaseHead); err != nil {
					return st, err
				}
				target = true
			}
			if err := verifyStagedEdges(ctx, tx, sid, id, edges); err != nil {
				return st, err
			}
			if err := insertObject(ctx, tx, key, ObjectRecord{ID: id, Kind: kind, Size: size, Payload: payload}, edges); err != nil {
				return st, err
			}
			st.edges += int64(len(edges))
		}
		if _, err := lease.ExecContext(ctx, sid, key, id, kind, size, units); err != nil {
			return st, err
		}
		st.leases++
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if !target {
		return st, reserveIncomplete(session.Target, "target commit has no descriptor")
	}
	return st, nil
}

// inspectDescriptor validates one staged descriptor on its own and returns
// the object slots it occupies and the references its payload declares.
func inspectDescriptor(id string, kind int, size int64, payload []byte) (int, []Edge, error) {
	if !validObjectID(id) {
		return 0, nil, reserveInvalid("descriptor identifier is not 64 lowercase hex digits", nil)
	}
	switch objectfmt.Kind(kind) {
	case objectfmt.Block:
		if len(payload) != 0 || size < 1 || size > objectfmt.MaxBlockBytes {
			return 0, nil, reserveInvalid("block descriptor is malformed", map[string]any{"object": id})
		}
		return 1, nil, nil
	case objectfmt.File, objectfmt.Tree, objectfmt.Commit:
		if int64(len(payload)) != size || size < 1 || size > objectfmt.MaxPayloadBytes {
			return 0, nil, reserveInvalid("structured descriptor size does not match its payload", map[string]any{"object": id})
		}
		digest, err := objectfmt.PayloadID(objectfmt.Kind(kind), payload)
		if err != nil || digest.String() != id {
			return 0, nil, reserveInvalid("descriptor payload does not hash to its identifier", map[string]any{"object": id})
		}
		edges, units, err := stagedEdgesOf(objectfmt.Kind(kind), payload)
		if err != nil {
			return 0, nil, reserveInvalid("descriptor payload is not canonical: "+err.Error(), map[string]any{"object": id})
		}
		return units, edges, nil
	default:
		return 0, nil, reserveInvalid("descriptor has an unknown kind", map[string]any{"object": id, "kind": kind})
	}
}

// stagedEdgesOf lists the outgoing references of a canonical payload and the
// object slots it occupies: one for its typed identifier plus one per Tree
// entry, the directory row that entry costs every snapshot sharing it.
func stagedEdgesOf(kind objectfmt.Kind, payload []byte) ([]Edge, int, error) {
	switch kind {
	case objectfmt.File:
		file, err := objectfmt.DecodeFile(payload)
		if err != nil {
			return nil, 0, err
		}
		edges := make([]Edge, len(file.Blocks))
		for i, b := range file.Blocks {
			n := b.Length
			edges[i] = Edge{ID: b.ID.String(), Kind: int(objectfmt.Block), Length: &n}
		}
		return edges, 1, nil
	case objectfmt.Tree:
		tree, err := objectfmt.DecodeTree(payload)
		if err != nil {
			return nil, 0, err
		}
		edges := make([]Edge, len(tree.Entries))
		for i, e := range tree.Entries {
			edges[i] = Edge{ID: e.ID.String(), Kind: int(e.Kind)}
		}
		return edges, 1 + len(tree.Entries), nil
	default:
		commit, err := objectfmt.DecodeCommit(payload)
		if err != nil {
			return nil, 0, err
		}
		return []Edge{{ID: commit.Root.String(), Kind: int(objectfmt.Tree)}}, 1, nil
	}
}

// verifyTargetCommit checks the claims the target Commit makes about itself
// against the session request.
func verifyTargetCommit(payload []byte, owner string, base *string) error {
	commit, err := objectfmt.DecodeCommit(payload)
	if err != nil {
		return reserveInvalid("target commit is not canonical", nil)
	}
	switch {
	case commit.Author != owner:
		return reserveInvalid("commit author is not the session owner", nil)
	case base == nil && len(commit.Parents) != 0:
		return reserveInvalid("commit names a parent but the session has no base_head", nil)
	case base != nil && (len(commit.Parents) != 1 || commit.Parents[0].String() != *base):
		return reserveInvalid("commit parent is not the session base_head", map[string]any{"base_head": *base})
	}
	return nil
}

// verifyStagedEdges requires the references the part upload recorded for a
// descriptor to be exactly those of its payload, in order, kind and length.
func verifyStagedEdges(ctx context.Context, tx *sql.Tx, sid, id string, edges []Edge) error {
	rows, err := tx.QueryContext(ctx, `SELECT ordinal, target, kind, expected_length FROM staged_edges WHERE session=? AND source=? ORDER BY ordinal`, sid, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	ordinal := 0
	for rows.Next() {
		var at int
		var target string
		var kind int
		var length sql.NullInt64
		if err := rows.Scan(&at, &target, &kind, &length); err != nil {
			return err
		}
		if at != ordinal || ordinal >= len(edges) {
			return reserveInvalid("staged references differ from the payload", map[string]any{"object": id})
		}
		e := edges[ordinal]
		if e.ID != target || e.Kind != kind || length.Valid != (e.Length != nil) || (e.Length != nil && length.Int64 != *e.Length) {
			return reserveInvalid("staged references differ from the payload", map[string]any{"object": id})
		}
		ordinal++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if ordinal != len(edges) {
		return reserveInvalid("staged references differ from the payload", map[string]any{"object": id})
	}
	return nil
}

// verifyClosure walks the snapshot from the target Commit over the edges the
// session declared. The walk is SQLite-backed and deduplicated, so a shared
// subtree costs one visit however many parents point at it and no manifest
// can make it exponential; it stops one level past the depth limit, which
// also ends any cycle. Every reached object must be a descriptor of this
// session, each edge's expected kind and Block length must match the target
// descriptor, no Tree may sit deeper than the format allows, and every
// descriptor must be reached.
func verifyClosure(ctx context.Context, tx *sql.Tx, session transaction.Session) error {
	sid := session.ID
	// A refusal rolls the transaction back together with the temporary table.
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS temp.reach`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE reach(id TEXT PRIMARY KEY NOT NULL, kind INTEGER NOT NULL, depth INTEGER NOT NULL) WITHOUT ROWID`); err != nil {
		return err
	}
	// Keep the current walk row on the outside of this SQLite join. With
	// edges first, every visited object can rescan the entire session instead
	// of seeking its (session, source) prefix in the primary key.
	if _, err := tx.ExecContext(ctx, `INSERT INTO reach(id, kind, depth)
		SELECT id, max(kind), max(depth) FROM (
			WITH RECURSIVE walk(id, kind, depth) AS (
				SELECT id, kind, 0 FROM leases WHERE session=? AND id=?
				UNION
				SELECT e.target, e.kind, w.depth + (e.kind = 3)
				FROM walk w CROSS JOIN staged_edges e ON e.session = ? AND e.source = w.id
				WHERE w.depth < ?
			) SELECT id, kind, depth FROM walk) GROUP BY id`, sid, session.Target, sid, walkDepthCap); err != nil {
		return err
	}
	var object string
	err := tx.QueryRowContext(ctx, `SELECT id FROM reach WHERE NOT EXISTS (SELECT 1 FROM leases WHERE session=? AND id=reach.id) ORDER BY id LIMIT 1`, sid).Scan(&object)
	if err == nil {
		return reserveIncomplete(object, "reachable object has no descriptor")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var expectedKind, actualKind int
	err = tx.QueryRowContext(ctx, `SELECT e.target, e.kind, l.kind FROM staged_edges e JOIN leases l ON l.session = e.session AND l.id = e.target
		WHERE e.session=? AND e.source IN (SELECT id FROM reach) AND (e.kind <> l.kind OR (e.kind = 1 AND e.expected_length IS NOT l.size_bytes))
		ORDER BY e.source, e.ordinal LIMIT 1`, sid).Scan(&object, &expectedKind, &actualKind)
	if err == nil {
		return reserveInvalid("edge does not match its target descriptor", map[string]any{"object": object, "expected_kind": expectedKind, "kind": actualKind})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var depth int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(max(depth),0) FROM reach WHERE kind=?`, int(objectfmt.Tree)).Scan(&depth); err != nil {
		return err
	}
	if depth > objectfmt.MaxDepth {
		return reserveInvalid("snapshot exceeds the maximum Tree depth or contains a cycle", map[string]any{"max_depth": objectfmt.MaxDepth})
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM leases WHERE session=? AND NOT EXISTS (SELECT 1 FROM reach WHERE id=leases.id) ORDER BY id LIMIT 1`, sid).Scan(&object)
	if err == nil {
		return reserveInvalid("descriptor is not reachable from the target commit", map[string]any{"object": object})
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE temp.reach`)
	return err
}

// reserveLedger is the account's limits and counters as stored.
type reserveLedger struct {
	limit                        int64
	maxObjects                   sql.NullInt64
	used, reserved               int64
	usedObjects, reservedObjects int64
}

// reservation is what one candidate adds to its account's ledger.
type reservation struct {
	bytes int64 // distinct Blocks neither retained nor leased by another session
	units int64 // distinct objects neither retained nor leased by another session
	refs  int64 // one per leased reference
}

// admitReserve checks the logical quota and the physical capacity inside the
// transaction. Reservations serialize on the database write lock, so the
// counters read here already include every earlier reservation and a
// concurrent one cannot slip in between the check and the commit.
//
// Logical bytes are charged once per distinct Block across the retained
// snapshots and the running leases of the account. Objects are charged as
// the slots of each distinct object, one plus its Tree entries, once across
// that same union, plus one slot per reference: every retained snapshot row
// and every running lease is a row, and a permanent Commit record keeps one
// slot once its object is no longer referenced.
//
// Physical capacity is checked against everything the volume still owes, not
// only this session: the distinct unpublished Blocks of every running push
// or restore lease of every account together with the candidate, and the
// rows every pending snapshot still writes at finalize. The sampled free
// space has not been consumed by those writes yet, so a reservation that
// fits only when they are ignored would oversell the disk.
func admitReserve(ctx context.Context, tx *sql.Tx, session transaction.Session, owner string, st staging, sample func() (transaction.DiskBudget, error)) error {
	sid := session.ID
	var r reservation
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes),0) FROM leases l
		WHERE l.session=? AND l.kind=1
		AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
		AND NOT EXISTS (`+otherPrepaidLease+`)`, sid).Scan(&r.bytes)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(units),0) FROM leases l
		WHERE l.session=?
		AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
		AND NOT EXISTS (`+otherPrepaidLease+`)`, sid).Scan(&r.units)
	if err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM leases WHERE session=?`, sid).Scan(&r.refs); err != nil {
		return err
	}
	var l reserveLedger
	err = tx.QueryRowContext(ctx, `SELECT u.quota_bytes, u.max_objects, q.used_bytes, q.reserved_bytes, q.used_objects, q.reserved_objects
		FROM users u JOIN quota_usage q ON q.username = u.username WHERE u.username=? AND u.status='active'`, owner).
		Scan(&l.limit, &l.maxObjects, &l.used, &l.reserved, &l.usedObjects, &l.reservedObjects)
	if errors.Is(err, sql.ErrNoRows) {
		return errLedgerMissing
	}
	if err != nil {
		return err
	}
	shortBytes, over := quotaShortage(l.limit, l.used, l.reserved, r.bytes)
	shortObjects := int64(0)
	if l.maxObjects.Valid {
		var objectsOver bool
		shortObjects, objectsOver = quotaShortage(l.maxObjects.Int64, l.usedObjects, l.reservedObjects, r.units+r.refs)
		over = over || objectsOver
	}
	if over {
		var maxObjects any
		if l.maxObjects.Valid {
			maxObjects = l.maxObjects.Int64
		}
		return refuse("quota_exceeded", nil, "logical quota is insufficient", map[string]any{
			"limit_bytes": l.limit, "used_bytes": l.used, "reserved_bytes": l.reserved, "requested_bytes": r.bytes, "shortage_bytes": shortBytes,
			"max_objects": maxObjects, "used_objects": l.usedObjects, "reserved_objects": l.reservedObjects, "requested_objects": r.units + r.refs, "shortage_objects": shortObjects,
		})
	}

	dataRounded, missing, pendingRows, pendingSessions, err := pendingPhysical(ctx, tx, sid)
	if err != nil {
		return err
	}
	budget, err := sample()
	if err != nil {
		return err
	}
	dataNeed, sysNeed, err := physicalNeeds(dataRounded, missing, st.newBytes, st.leases+st.edges+pendingRows+pendingSessions)
	if err != nil {
		return err
	}
	credit, err := creditAllocated(ctx, tx, sid, budget)
	if err != nil {
		return err
	}
	if credit > uint64(dataRounded) {
		return ErrVolume
	}
	return admitPhysicalSpace(budget, sysNeed, dataNeed-credit)
}

// pendingPhysical totals outstanding commitments. A blank candidate includes
// only sessions already admitted, as needed before allocating backup space.
func pendingPhysical(ctx context.Context, tx *sql.Tx, sid string) (dataRounded, missing, pendingRows, pendingSessions int64, err error) {
	// Every Block a pending snapshot may still have to write, once.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(((size_bytes+?)/?)*?),0), COUNT(*) FROM (
		SELECT l.storage_key, l.id, MAX(l.size_bytes) AS size_bytes FROM leases l JOIN sessions s ON s.id = l.session
		WHERE `+candidateOrPrepaid+` AND l.kind=1
		AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
		GROUP BY l.storage_key, l.id)`, allocationUnit-1, allocationUnit, allocationUnit, sid).Scan(&dataRounded, &missing); err != nil {
		return 0, 0, 0, 0, err
	}
	// Each pending session's leases become snapshot rows and it adds a commit record.
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(n),0), COUNT(*) FROM (
		SELECT count(*) AS n FROM leases l JOIN sessions s ON s.id = l.session
		WHERE `+candidateOrPrepaid+` GROUP BY l.session)`, sid).Scan(&pendingRows, &pendingSessions); err != nil {
		return 0, 0, 0, 0, err
	}
	return
}

// quotaShortage is how far limit falls short of the counters plus the
// request, and whether it does. A negative counter or an overflowing sum
// fails closed.
func quotaShortage(limit int64, vals ...int64) (int64, bool) {
	var total int64
	for _, v := range vals {
		if v < 0 || total > math.MaxInt64-v {
			return math.MaxInt64, true
		}
		total += v
	}
	if total <= limit {
		return 0, false
	}
	return total - limit, true
}

// physicalNeeds estimates the bytes still to be allocated, rounded to
// filesystem units: every pending unpublished Block its whole extent plus a
// directory entry, and twice the SQLite bytes this transaction writes plus
// the rows every pending snapshot writes at finalize, for the pages the WAL
// holds as well. An estimate outside uint64 is reported as insufficient.
func physicalNeeds(dataRounded, missing, newBytes, rows int64) (dataNeed, sysNeed uint64, err error) {
	if dataRounded < 0 || missing < 0 || newBytes < 0 || rows < 0 {
		return 0, 0, reserveInsufficient(map[string]any{"reason": "capacity estimate is negative"})
	}
	var ok bool
	if dataNeed, ok = scalePhysical(uint64(dataRounded) + uint64(missing)*allocationUnit); !ok {
		return 0, 0, reserveInsufficient(map[string]any{"reason": "data capacity estimate overflows"})
	}
	if sysNeed, ok = scalePhysical(2 * (uint64(newBytes) + uint64(rows)*sqliteRowBytes)); !ok {
		return 0, 0, reserveInsufficient(map[string]any{"reason": "system capacity estimate overflows"})
	}
	return dataNeed, sysNeed, nil
}

// scalePhysical applies the safety slack and rounds up to an allocation unit.
func scalePhysical(n uint64) (uint64, bool) {
	if n > math.MaxUint64/safetyNumerator {
		return 0, false
	}
	n = n * safetyNumerator / safetyDenominator
	if n > math.MaxUint64-(allocationUnit-1) {
		return 0, false
	}
	return (n + allocationUnit - 1) / allocationUnit * allocationUnit, true
}

// admitPhysicalSpace requires each device to keep its margin besides the
// need. A system and a data path on one mount draw from one pool, so the
// tighter observation and the larger margin apply to the sum. The zero
// budget means no observation and is refused.
func admitPhysicalSpace(b transaction.DiskBudget, sysNeed, dataNeed uint64) error {
	if b == (transaction.DiskBudget{}) {
		return reserveInsufficient(map[string]any{"reason": "disk budget is unknown"})
	}
	if b.SameDevice {
		need, ok := addUint64(sysNeed, dataNeed)
		if !ok {
			need = math.MaxUint64
		}
		return checkDeviceSpace("shared", min(b.SystemAvailable, b.DataAvailable), max(b.SystemMargin, b.DataMargin), need)
	}
	if err := checkDeviceSpace("system", b.SystemAvailable, b.SystemMargin, sysNeed); err != nil {
		return err
	}
	return checkDeviceSpace("data", b.DataAvailable, b.DataMargin, dataNeed)
}

func checkDeviceSpace(device string, available, margin, need uint64) error {
	required, ok := addUint64(margin, need)
	if !ok {
		required = math.MaxUint64
	}
	if available >= required {
		return nil
	}
	return reserveInsufficient(map[string]any{
		"device": device, "requested_bytes": need, "margin_bytes": margin, "available_bytes": available, "shortage_bytes": required - available,
	})
}

func addUint64(a, b uint64) (uint64, bool) {
	if a > math.MaxUint64-b {
		return 0, false
	}
	return a + b, true
}

// refreshQuota recomputes the ledger of the namespace's account from the
// tables themselves, so every settle, release and prune lands on the same
// numbers. Bytes: the distinct Blocks of the retained snapshots are used and
// the distinct Blocks of the running push and restore leases that no snapshot
// holds yet are reserved; a shared Block is charged once across both.
// Objects: each distinct object's slots, one plus its Tree entries, once
// across that same union, plus one slot per snapshot row and per running
// lease, plus one per permanent Commit record without a live reference.
// Pull leases are reads. An account that no longer exists has no ledger.
func refreshQuota(ctx context.Context, tx *sql.Tx, key string) error {
	var username sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT username FROM namespaces WHERE storage_key=?`, key).Scan(&username); err != nil {
		return err
	}
	if !username.Valid {
		return nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE quota_usage SET
		used_bytes = (SELECT COALESCE(SUM(size_bytes),0) FROM (
			SELECT id, MAX(size_bytes) AS size_bytes FROM snapshot_objects WHERE storage_key=?1 AND kind=1 GROUP BY id)),
		reserved_bytes = (SELECT COALESCE(SUM(size_bytes),0) FROM (
			SELECT l.id, MAX(l.size_bytes) AS size_bytes FROM leases l JOIN sessions s ON s.id = l.session
			WHERE l.storage_key=?1 AND l.kind=1 AND `+prepaidStates+`
			AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
			GROUP BY l.id)),
		used_objects = (SELECT COALESCE(SUM(units),0) FROM (
			SELECT id, MAX(units) AS units FROM snapshot_objects WHERE storage_key=?1 GROUP BY id))
			+ (SELECT COUNT(*) FROM snapshot_objects WHERE storage_key=?1)
			+ (SELECT COUNT(*) FROM commits c WHERE c.storage_key=?1
			AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=c.storage_key AND o.id=c.id)),
		reserved_objects = (SELECT COALESCE(SUM(units),0) FROM (
			SELECT l.id, MAX(l.units) AS units FROM leases l JOIN sessions s ON s.id = l.session
			WHERE l.storage_key=?1 AND `+prepaidStates+`
			AND NOT EXISTS (SELECT 1 FROM snapshot_objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
			GROUP BY l.id))
			+ (SELECT COUNT(*) FROM leases l JOIN sessions s ON s.id = l.session
			WHERE l.storage_key=?1 AND `+prepaidStates+`)
		WHERE username=?2`, key, username.String)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errLedgerMissing
	}
	return nil
}

// Missing pages the Block IDs a sealed session still has to upload, in
// identifier order, starting after the cursor. A Block is present once its
// inventory row exists. limit is 1..repository.MaxPageSize+1 so a handler can
// detect a following page. A session that is not sealed has nothing to
// upload, one whose lease lapsed may not continue, and a committed one has
// nothing left.
func (s *Store) Missing(ctx context.Context, owner, sid, after string, limit int) ([]string, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) || limit < 1 || limit > repository.MaxPageSize+1 {
		return nil, reserveInvalid("malformed missing request", nil)
	}
	if after != "" && !validObjectID(after) {
		return nil, reserveInvalid("cursor is not an object identifier", nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, reserveBusy(err)
	}
	defer tx.Rollback()
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return nil, err
	}
	if session.Operation == "pull" {
		return nil, refuse("not_found", transaction.ErrNotFound, "a pull uploads nothing", nil)
	}
	switch session.State {
	case sessionReserved, sessionUploading, sessionVerifying:
		if !live(session, time.Now().UnixNano()) {
			return nil, reserveConflict("session lease expired", nil)
		}
	case sessionCommitted:
	default:
		return nil, reserveConflict("session is "+session.State+" and has nothing to upload", nil)
	}
	rows, err := tx.QueryContext(ctx, `SELECT l.id FROM leases l
		WHERE l.session=? AND l.kind=1 AND l.id > ?
		AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
		ORDER BY l.id LIMIT ?`, sid, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return ids, tx.Commit()
}
