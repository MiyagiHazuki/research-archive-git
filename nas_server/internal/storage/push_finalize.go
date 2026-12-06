//go:build linux

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/mattn/go-sqlite3"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/objectfmt"
)

const (
	// finalizeWriteScope is the repo:write bit of tokens.scopes.
	finalizeWriteScope = 2
	// finalizeBlockPage bounds the Block IDs held at once while keyset paging
	// a session's leases; the rows are closed before any Block is opened.
	finalizeBlockPage = 512
	// finalizeMetadataPage bounds the structured leases held at once. Each one
	// loads a single inventory payload of at most 4 MiB and its references.
	finalizeMetadataPage = 64
	// finalizeRevertTimeout bounds undoing the VERIFYING mark of an attempt
	// whose own request context has already been cancelled.
	finalizeRevertTimeout = 5 * time.Second

	// failureHeadConflict is the stored reason of a session FAILED on a
	// base_head that no longer matches.
	failureHeadConflict = "head_conflict"
)

var errFinalizeVolume = errors.New("finalize: data volume is required")

// finalizeError is a transaction.Error that also unwraps to a transaction
// sentinel, so a caller may match on the code with errors.As or on the class
// with errors.Is.
type finalizeError struct {
	err      *transaction.Error
	sentinel error
	detail   string
}

func (e *finalizeError) Error() string { return e.err.Code + ": " + e.detail }

func (e *finalizeError) Unwrap() error { return e.sentinel }

func (e *finalizeError) As(target any) bool {
	if t, ok := target.(**transaction.Error); ok {
		*t = e.err
		return true
	}
	return false
}

func finalizeRefuse(code string, sentinel error, detail string, details map[string]any) error {
	return &finalizeError{err: &transaction.Error{Code: code, Details: details}, sentinel: sentinel, detail: detail}
}

func finalizeIncomplete(object, reason string) error {
	return finalizeRefuse("incomplete", transaction.ErrIncomplete, reason+": "+object, map[string]any{"object": object, "reason": reason})
}

func finalizeConflict(detail string) error {
	return finalizeRefuse("state_conflict", transaction.ErrConflict, detail, nil)
}

// finalizeBusy reports a locked database as the transaction package's busy
// class; every other error passes through.
func finalizeBusy(err error) error {
	var sqlite sqlite3.Error
	if errors.As(err, &sqlite) && (sqlite.Code == sqlite3.ErrBusy || sqlite.Code == sqlite3.ErrLocked) {
		return finalizeRefuse("busy", transaction.ErrBusy, "metadata database is locked", nil)
	}
	return err
}

// FinalizePush completes a sealed push session for owner, authorized by the
// grant tokenID. It marks the session VERIFYING in a short transaction, then
// verifies every leased Block on the volume and every structured object of the
// inventory against its identifier and references with no transaction or row
// open, and finally settles HEAD, the commit record, the snapshot references
// and the quota ledger in one transaction that proves the inventory to be
// exactly what the session staged and checks the grant, the lease and
// base_head again at the compare-and-swap itself. Nothing is committed unless
// every leased object proved to be the bytes its ID names.
//
// A session that is already COMMITTED returns its stored result whatever HEAD
// is now; a FAILED one reports head_conflict again with the current HEAD. A
// stale base_head fails the session for good and releases its reservation.
// Any other failure decides nothing durable: the session returns to UPLOADING
// with its leases, so a retry or the expiry sweep can take it from there.
func (s *Store) FinalizePush(ctx context.Context, volume *Volume, owner, sid, tokenID string) (transaction.Session, error) {
	session, err := s.beginVerification(ctx, owner, sid, tokenID)
	if err != nil || session.State != sessionVerifying {
		return session, err
	}
	if err := s.verifyLeased(ctx, volume, session); err != nil {
		return session, errors.Join(err, s.revertVerification(sid))
	}
	session, err = s.settlePush(ctx, owner, sid, tokenID)
	if err != nil {
		// A settled or failed session is left as it is; one this attempt
		// left in VERIFYING returns to UPLOADING with its leases.
		err = errors.Join(err, s.revertVerification(sid))
	}
	return session, err
}

// RecoverVerification returns every push session found VERIFYING at startup
// to UPLOADING: the restart proves that no settlement is in flight, and a
// commit that was not written never changed HEAD. Leases stay in place, so
// the client can repeat the idempotent finalize.
func (s *Store) RecoverVerification(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return finalizeBusy(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET state=? WHERE state=? AND operation=?", sessionUploading, sessionVerifying, operationPush); err != nil {
		return err
	}
	return finalizeBusy(tx.Commit())
}

// authorizeWrite admits tokenID as an unrevoked, unexpired repo:write grant of
// the active account owner. All conditions are one lookup, so a missing,
// foreign, revoked or expired grant is indistinguishable to the caller.
func authorizeWrite(ctx context.Context, q rowQuerier, tokenID, owner string, now time.Time) error {
	var scopes int
	var expires string
	err := q.QueryRowContext(ctx, `SELECT t.scopes, t.expires_at FROM tokens t
		JOIN users u ON u.username = t.username AND u.status = 'active'
		WHERE t.id = ? AND t.username = ? AND t.revoked = 0`, tokenID, owner).Scan(&scopes, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return permissionDenied()
	}
	if err != nil {
		return err
	}
	// RFC 3339 with optional fractional seconds does not order as text, so
	// the stored moment is parsed before it is compared.
	at, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || scopes&finalizeWriteScope == 0 || !now.UTC().Before(at.UTC()) {
		return permissionDenied()
	}
	return nil
}

func permissionDenied() error {
	return finalizeRefuse("permission_denied", nil, "grant does not allow finalizing this session", nil)
}

func headConflict(latest any) error {
	return finalizeRefuse("head_conflict", transaction.ErrConflict, "base_head is not the current HEAD", map[string]any{"head": latest})
}

// beginVerification authorizes the call and the session, refuses one that is
// not ready, and durably marks it VERIFYING. Terminal states answer from
// their stored outcome without writing anything.
func (s *Store) beginVerification(ctx context.Context, owner, sid, tokenID string) (transaction.Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, finalizeBusy(err)
	}
	defer tx.Rollback()
	now := time.Now()
	if err := authorizeWrite(ctx, tx, tokenID, owner, now); err != nil {
		return transaction.Session{}, err
	}
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return transaction.Session{}, err
	}
	if session.Operation != operationPush {
		return transaction.Session{}, transaction.ErrNotFound
	}
	switch session.State {
	case sessionCommitted:
		return session, nil
	case sessionFailed:
		latest, _, err := repoHead(ctx, tx, owner, session.RepoID)
		if err != nil {
			return session, err
		}
		return session, headConflict(latest)
	case sessionReserved, sessionUploading, sessionVerifying:
		if !live(session, now.UnixNano()) {
			return session, finalizeConflict("session lease expired")
		}
	default:
		return session, finalizeConflict("session is " + session.State)
	}
	// Fast refusal before anything is verified: a Block the client has not
	// uploaded yet, or a structured object missing from the staging. The first
	// offender is named.
	for _, check := range []struct {
		reason string
		query  string
		args   []any
	}{
		{"leased Block is not in the inventory", `SELECT l.id FROM leases l
			LEFT JOIN objects o ON o.storage_key = l.storage_key AND o.id = l.id
			WHERE l.session = ? AND l.kind = 1 AND o.id IS NULL ORDER BY l.id LIMIT 1`, []any{sid}},
		{"leased object is not staged", `SELECT l.id FROM leases l
			LEFT JOIN staged_objects so ON so.session = l.session AND so.id = l.id
			WHERE l.session = ? AND l.kind > 1 AND so.id IS NULL ORDER BY l.id LIMIT 1`, []any{sid}},
		{"is the target but has no descriptor", `SELECT target FROM sessions WHERE id = ?
			AND NOT EXISTS (SELECT 1 FROM staged_objects WHERE session = ? AND id = sessions.target AND kind = 4)`, []any{sid, sid}},
	} {
		id, found, err := firstRow(ctx, tx, check.query, check.args...)
		if err != nil {
			return session, err
		}
		if found {
			return session, finalizeIncomplete(id, check.reason)
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET state=? WHERE id=?", sessionVerifying, sid); err != nil {
		return session, err
	}
	session.State = sessionVerifying
	return session, finalizeBusy(tx.Commit())
}

type leaseInfo struct {
	id   string
	kind int
}

// leaseKeyset pages the leases of sid in identifier order after cursor.
func (s *Store) leaseKeyset(ctx context.Context, sid, kinds, after string, limit int) ([]leaseInfo, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, kind FROM leases WHERE session=? AND "+kinds+" AND id>? ORDER BY id LIMIT ?", sid, after, limit)
	if err != nil {
		return nil, err
	}
	page := make([]leaseInfo, 0, limit)
	for rows.Next() {
		var l leaseInfo
		if err := rows.Scan(&l.id, &l.kind); err != nil {
			rows.Close()
			return nil, err
		}
		page = append(page, l)
	}
	err = rows.Err()
	rows.Close()
	return page, err
}

// verifyLeased reads every leased Block and every structured object of the
// session while no transaction is open, so the SQLite write lock is never
// held across the volume's I/O or a payload's hashing.
func (s *Store) verifyLeased(ctx context.Context, volume *Volume, session transaction.Session) error {
	if volume == nil {
		return errFinalizeVolume
	}
	after := ""
	for {
		page, err := s.leaseKeyset(ctx, session.ID, "kind = 1", after, finalizeBlockPage)
		if err != nil {
			return err
		}
		for _, l := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := verifyStoredBlock(ctx, volume, session.StorageKey, l.id); err != nil {
				return err
			}
		}
		if len(page) < finalizeBlockPage {
			break
		}
		after = page[len(page)-1].id
	}
	after = ""
	for {
		page, err := s.leaseKeyset(ctx, session.ID, "kind > 1", after, finalizeMetadataPage)
		if err != nil {
			return err
		}
		for _, l := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.verifyIndexed(ctx, session, l); err != nil {
				return err
			}
		}
		if len(page) < finalizeMetadataPage {
			return nil
		}
		after = page[len(page)-1].id
	}
}

// verifyStoredBlock hashes the stored Block under id through a descriptor it
// closes again. An indexed Block whose bytes are absent or corrupt leaves the
// snapshot incomplete; any other failure is I/O that a retry may clear.
func verifyStoredBlock(ctx context.Context, volume *Volume, key, id string) error {
	f, err := volume.OpenBlock(key, id)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return finalizeIncomplete(id, "Block is indexed but not stored")
		case errors.Is(err, ErrBlockCorrupt):
			return finalizeIncomplete(id, "stored Block failed verification: "+err.Error())
		}
		return fmt.Errorf("open block %s: %w", id, err)
	}
	verifyErr := verifyStored(ctx, f, id)
	closeErr := f.Close()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case verifyErr != nil:
		return finalizeIncomplete(id, "stored Block failed verification: "+verifyErr.Error())
	case closeErr != nil:
		return fmt.Errorf("close block %s: %w", id, closeErr)
	}
	return nil
}

// verifyIndexed proves one structured object of the inventory: its persisted
// bytes hash to the leased identifier under the leased kind, decode, and
// declare exactly the references the inventory holds for it. Reserve verified
// the same when it staged the bytes; this re-check guards the months between.
func (s *Store) verifyIndexed(ctx context.Context, session transaction.Session, l leaseInfo) error {
	var size int64
	var payload []byte
	err := s.db.QueryRowContext(ctx, "SELECT size_bytes, payload FROM objects WHERE storage_key=? AND id=?", session.StorageKey, l.id).Scan(&size, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return finalizeIncomplete(l.id, "object is leased but not in the inventory")
	}
	if err != nil {
		return err
	}
	if int64(len(payload)) != size {
		return finalizeIncomplete(l.id, "inventory length does not match its payload")
	}
	digest, err := objectfmt.PayloadID(objectfmt.Kind(l.kind), payload)
	if err != nil || digest.String() != l.id {
		return finalizeIncomplete(l.id, "inventory bytes do not hash to the identifier")
	}
	edges, err := payloadEdges(objectfmt.Kind(l.kind), payload)
	if err != nil {
		return finalizeIncomplete(l.id, "inventory bytes do not decode: "+err.Error())
	}
	stored, err := s.objectEdges(ctx, session.StorageKey, l.id)
	if err != nil {
		return err
	}
	if !sameEdges(edges, stored) {
		return finalizeIncomplete(l.id, "inventory references differ from its payload")
	}
	return nil
}

// payloadEdges lists the outgoing references of a canonical payload in wire
// order without hashing it again.
func payloadEdges(kind objectfmt.Kind, payload []byte) ([]Edge, error) {
	switch kind {
	case objectfmt.File:
		file, err := objectfmt.DecodeFile(payload)
		if err != nil {
			return nil, err
		}
		edges := make([]Edge, len(file.Blocks))
		for i, b := range file.Blocks {
			n := b.Length
			edges[i] = Edge{ID: b.ID.String(), Kind: int(objectfmt.Block), Length: &n}
		}
		return edges, nil
	case objectfmt.Tree:
		tree, err := objectfmt.DecodeTree(payload)
		if err != nil {
			return nil, err
		}
		edges := make([]Edge, len(tree.Entries))
		for i, e := range tree.Entries {
			edges[i] = Edge{ID: e.ID.String(), Kind: int(e.Kind)}
		}
		return edges, nil
	default:
		commit, err := objectfmt.DecodeCommit(payload)
		if err != nil {
			return nil, err
		}
		return []Edge{{ID: commit.Root.String(), Kind: int(objectfmt.Tree)}}, nil
	}
}

type storedEdge struct {
	ordinal int
	target  string
	kind    int
	length  sql.NullInt64
}

func (s *Store) objectEdges(ctx context.Context, key, source string) ([]storedEdge, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT ordinal, target, kind, expected_length FROM object_edges WHERE storage_key=? AND source=? ORDER BY ordinal", key, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var stored []storedEdge
	for rows.Next() {
		var e storedEdge
		if err := rows.Scan(&e.ordinal, &e.target, &e.kind, &e.length); err != nil {
			return nil, err
		}
		stored = append(stored, e)
	}
	return stored, rows.Err()
}

func sameEdges(edges []Edge, stored []storedEdge) bool {
	if len(edges) != len(stored) {
		return false
	}
	for i, e := range edges {
		g := stored[i]
		if g.ordinal != i || g.target != e.ID || g.kind != e.Kind || (g.length.Valid != (e.Length != nil)) || (e.Length != nil && g.length.Int64 != *e.Length) {
			return false
		}
	}
	return true
}

// settlePush is the one transaction that moves HEAD, records the commit and
// its snapshot, settles the ledger and stores the result. The grant and the
// lease are read again at the compare-and-swap itself, after the inventory
// was proven, so a token or a lease that ran out meanwhile commits nothing.
func (s *Store) settlePush(ctx context.Context, owner, sid, tokenID string) (transaction.Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, finalizeBusy(err)
	}
	defer tx.Rollback()
	if err := authorizeWrite(ctx, tx, tokenID, owner, time.Now()); err != nil {
		return transaction.Session{}, err
	}
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return transaction.Session{}, err
	}
	if session.Operation != operationPush {
		return transaction.Session{}, transaction.ErrNotFound
	}
	// A retry after a lost reply reads its stored result before HEAD is
	// compared, which may have moved on since.
	if session.State == sessionCommitted {
		return session, nil
	}
	if session.State != sessionVerifying {
		return session, finalizeConflict("session is " + session.State)
	}
	if !live(session, time.Now().UnixNano()) {
		return session, finalizeConflict("session lease expired")
	}
	commit, err := sealedCommit(ctx, tx, session, owner)
	if err != nil {
		return session, err
	}
	if err := verifyInventory(ctx, tx, session); err != nil {
		return session, err
	}
	summary, err := changeOf(ctx, tx, session)
	if err != nil {
		return session, err
	}
	record, err := json.Marshal(summary)
	if err != nil {
		return session, err
	}
	var parent any
	if len(commit.Parents) == 1 {
		parent = commit.Parents[0].String()
	}

	settled := time.Now()
	if err := authorizeWrite(ctx, tx, tokenID, owner, settled); err != nil {
		return session, err
	}
	if !live(session, settled.UnixNano()) {
		return session, finalizeConflict("session lease expired")
	}
	// Compare-and-swap: only the base this session was created against is
	// replaced. A HEAD that moved meanwhile fails the session for good.
	swapped, err := tx.ExecContext(ctx, "UPDATE repositories SET head=? WHERE id=? AND owner=? AND head IS ?", session.Target, session.RepoID, owner, session.BaseHead)
	if err != nil {
		return session, err
	}
	n, err := swapped.RowsAffected()
	if err != nil {
		return session, err
	}
	if n != 1 {
		latest, found, err := repoHead(ctx, tx, owner, session.RepoID)
		if err != nil {
			return session, err
		}
		if !found {
			return session, transaction.ErrNotFound
		}
		if err := failStale(ctx, tx, session); err != nil {
			return session, err
		}
		if err := finalizeBusy(tx.Commit()); err != nil {
			return session, err
		}
		failure := failureHeadConflict
		session.State, session.Failure = sessionFailed, &failure
		return session, headConflict(latest)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO commits(repo_id, id, storage_key, parent, root, author, time_ns, message, summary, retained)
		VALUES(?,?,?,?,?,?,?,?,?,1)`, session.RepoID, session.Target, session.StorageKey, parent, commit.Root.String(), commit.Author, commit.Time, commit.Message, string(record)); err != nil {
		return session, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_objects(repo_id, commit_id, storage_key, id, kind, size_bytes, units)
		SELECT ?, ?, storage_key, id, kind, size_bytes, units FROM leases WHERE session=?`, session.RepoID, session.Target, session.ID); err != nil {
		return session, err
	}
	if err := releaseLeases(ctx, tx, session.ID); err != nil {
		return session, err
	}
	if err := refreshQuota(ctx, tx, session.StorageKey); err != nil {
		return session, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET state=?, result=? WHERE id=? AND state=?", sessionCommitted, session.Target, session.ID, sessionVerifying)
	if err != nil {
		return session, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return session, err
	} else if n != 1 {
		return session, finalizeConflict("session left VERIFYING during finalize")
	}
	if err := finalizeBusy(tx.Commit()); err != nil {
		return session, err
	}
	session.State = sessionCommitted
	session.Result = &session.Target
	return session, nil
}

// sealedCommit decodes the target Commit from the bytes the inventory holds
// for it, which were verified against the identifier outside the transaction,
// and requires its parent and author to be the ones the session was created
// with and its root to be a leased Tree.
func sealedCommit(ctx context.Context, tx *sql.Tx, session transaction.Session, owner string) (objectfmt.CommitData, error) {
	var payload []byte
	err := tx.QueryRowContext(ctx, "SELECT payload FROM objects WHERE storage_key=? AND id=?", session.StorageKey, session.Target).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return objectfmt.CommitData{}, finalizeIncomplete(session.Target, "target commit is not in the inventory")
	}
	if err != nil {
		return objectfmt.CommitData{}, err
	}
	digest, err := objectfmt.PayloadID(objectfmt.Commit, payload)
	if err != nil || digest.String() != session.Target {
		return objectfmt.CommitData{}, finalizeIncomplete(session.Target, "inventory bytes do not hash to the target commit")
	}
	commit, err := objectfmt.DecodeCommit(payload)
	if err != nil {
		return objectfmt.CommitData{}, finalizeIncomplete(session.Target, "inventory bytes do not decode: "+err.Error())
	}
	if (len(commit.Parents) == 0) != (session.BaseHead == nil) || (len(commit.Parents) == 1 && commit.Parents[0].String() != *session.BaseHead) {
		return objectfmt.CommitData{}, finalizeIncomplete(session.Target, "parent is not the session's base_head")
	}
	if commit.Author != owner {
		return objectfmt.CommitData{}, finalizeIncomplete(session.Target, "author is not the session owner")
	}
	var roots int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM leases WHERE session=? AND id=? AND kind=?", session.ID, commit.Root.String(), objectfmt.Tree).Scan(&roots); err != nil {
		return objectfmt.CommitData{}, err
	}
	if roots != 1 {
		return objectfmt.CommitData{}, finalizeIncomplete(commit.Root.String(), "root Tree is not leased")
	}
	return commit, nil
}

// verifyInventory proves, at the durable point and without writing, that the
// inventory is exactly what the session staged: every leased Block is an
// identical inventory row, every structured object's persisted bytes equal its
// staged bytes, every staged reference stays inside the session with the
// expected kind and Block length, and the inventory holds exactly the staged
// references of every leased source, no fewer and no more. Each check stops
// at the first offender so the refusal names it.
func verifyInventory(ctx context.Context, tx *sql.Tx, session transaction.Session) error {
	sid, key := session.ID, session.StorageKey
	for _, check := range []struct {
		reason string
		query  string
		args   []any
	}{
		{"Block lease has no identical inventory row", `SELECT l.id FROM leases l
			LEFT JOIN objects o ON o.storage_key = l.storage_key AND o.id = l.id
			WHERE l.session = ? AND l.kind = 1 AND (o.id IS NULL OR o.kind <> 1 OR o.size_bytes <> l.size_bytes) ORDER BY l.id LIMIT 1`, []any{sid}},
		{"inventory bytes differ from the session's staging", `SELECT l.id FROM leases l
			LEFT JOIN staged_objects so ON so.session = l.session AND so.id = l.id
			LEFT JOIN objects o ON o.storage_key = l.storage_key AND o.id = l.id
			WHERE l.session = ? AND l.kind > 1 AND (so.id IS NULL OR o.id IS NULL OR so.kind <> l.kind OR o.kind <> l.kind
				OR o.size_bytes <> l.size_bytes OR o.payload <> so.payload) ORDER BY l.id LIMIT 1`, []any{sid}},
		{"declares a reference that does not match a lease of the session", `SELECT e.source FROM staged_edges e
			LEFT JOIN leases t ON t.session = e.session AND t.id = e.target
			WHERE e.session = ? AND (t.id IS NULL OR t.kind <> e.kind OR (e.kind = 1 AND e.expected_length IS NOT t.size_bytes))
			ORDER BY e.source, e.ordinal LIMIT 1`, []any{sid}},
		{"has staged references that the inventory does not hold", `SELECT e.source FROM staged_edges e
			JOIN leases l ON l.session = e.session AND l.id = e.source
			LEFT JOIN object_edges o ON o.storage_key = ? AND o.source = e.source AND o.ordinal = e.ordinal
			WHERE e.session = ? AND (o.source IS NULL OR o.target <> e.target OR o.kind <> e.kind OR o.expected_length IS NOT e.expected_length)
			ORDER BY e.source, e.ordinal LIMIT 1`, []any{key, sid}},
		{"has inventory references that the session did not stage", `SELECT o.source FROM object_edges o
			JOIN leases l ON l.storage_key = o.storage_key AND l.id = o.source AND l.session = ?
			LEFT JOIN staged_edges e ON e.session = ? AND e.source = o.source AND e.ordinal = o.ordinal
			WHERE e.source IS NULL ORDER BY o.source, o.ordinal LIMIT 1`, []any{sid, sid}},
	} {
		id, found, err := firstRow(ctx, tx, check.query, check.args...)
		if err != nil {
			return err
		}
		if found {
			return finalizeIncomplete(id, check.reason)
		}
	}
	return nil
}

// firstRow reads the first identifier a query yields; found is false when it
// yields none.
func firstRow(ctx context.Context, tx *sql.Tx, query string, args ...any) (id string, found bool, err error) {
	err = tx.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// changeSummary is the audit record of how a commit's snapshot differs from
// its parent's, as HISTORICAL_STORAGE §1 keeps beside every push. Objects are
// every snapshot object except the Commit itself, which is new to each commit;
// bytes are Block bytes, the logical quota. The parent's snapshot is compared
// by identifier, so a Block or Tree shared with either side is reused and
// nothing is counted twice. The shape is fixed, so the record stays bounded.
type changeSummary struct {
	Added   changeSet `json:"added"`
	Removed changeSet `json:"removed"`
	Reused  changeSet `json:"reused"`
	Present content   `json:"present"`
}

type changeSet struct {
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

type content struct {
	Files       int64 `json:"files"`
	Directories int64 `json:"directories"`
	Blocks      int64 `json:"blocks"`
	Bytes       int64 `json:"bytes"`
}

// changeOf computes the summary of session against its base. The base must be
// recorded with a retained snapshot: HEAD is never pruned, and a summary
// against a missing parent would misstate every object as added.
func changeOf(ctx context.Context, tx *sql.Tx, session transaction.Session) (changeSummary, error) {
	var s changeSummary
	sid, key := session.ID, session.StorageKey
	err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE kind = ?), count(*) FILTER (WHERE kind = ?), count(*) FILTER (WHERE kind = ?),
		COALESCE(sum(size_bytes) FILTER (WHERE kind = ?), 0) FROM leases WHERE session = ?`,
		objectfmt.File, objectfmt.Tree, objectfmt.Block, objectfmt.Block, sid).Scan(&s.Present.Files, &s.Present.Directories, &s.Present.Blocks, &s.Present.Bytes)
	if err != nil {
		return s, err
	}
	if session.BaseHead == nil {
		err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE kind <> ?), COALESCE(sum(size_bytes) FILTER (WHERE kind = ?), 0)
			FROM leases WHERE session = ?`, objectfmt.Commit, objectfmt.Block, sid).Scan(&s.Added.Objects, &s.Added.Bytes)
		return s, err
	}
	base := *session.BaseHead
	var retained int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM snapshot_objects WHERE repo_id=? AND commit_id=? AND storage_key=?", session.RepoID, base, key).Scan(&retained); err != nil {
		return s, err
	}
	if retained == 0 {
		return s, finalizeIncomplete(base, "base commit has no retained snapshot")
	}
	err = tx.QueryRowContext(ctx, `WITH base AS (SELECT id, kind, size_bytes FROM snapshot_objects WHERE repo_id = ? AND commit_id = ? AND storage_key = ?)
		SELECT
			(SELECT count(*) FROM leases l WHERE l.session = ? AND l.kind <> ? AND NOT EXISTS (SELECT 1 FROM base b WHERE b.id = l.id)),
			(SELECT COALESCE(sum(l.size_bytes), 0) FROM leases l WHERE l.session = ? AND l.kind = ? AND NOT EXISTS (SELECT 1 FROM base b WHERE b.id = l.id)),
			(SELECT count(*) FROM base b WHERE b.kind <> ? AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.session = ? AND l.id = b.id)),
			(SELECT COALESCE(sum(b.size_bytes), 0) FROM base b WHERE b.kind = ? AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.session = ? AND l.id = b.id)),
			(SELECT count(*) FROM leases l WHERE l.session = ? AND l.kind <> ? AND EXISTS (SELECT 1 FROM base b WHERE b.id = l.id)),
			(SELECT COALESCE(sum(l.size_bytes), 0) FROM leases l WHERE l.session = ? AND l.kind = ? AND EXISTS (SELECT 1 FROM base b WHERE b.id = l.id))`,
		session.RepoID, base, key,
		sid, objectfmt.Commit,
		sid, objectfmt.Block,
		objectfmt.Commit, sid,
		objectfmt.Block, sid,
		sid, objectfmt.Commit,
		sid, objectfmt.Block).Scan(&s.Added.Objects, &s.Added.Bytes, &s.Removed.Objects, &s.Removed.Bytes, &s.Reused.Objects, &s.Reused.Bytes)
	return s, err
}

// releaseLeases drops the session's leases and staging. The session row keeps
// its target, base, manifest hash and part count, which is all a retry of a
// committed or failed session needs.
func releaseLeases(ctx context.Context, tx *sql.Tx, sid string) error {
	for _, q := range []string{
		"DELETE FROM staged_edges WHERE session=?",
		"DELETE FROM staged_objects WHERE session=?",
		"DELETE FROM manifest_parts WHERE session=?",
		"DELETE FROM leases WHERE session=?",
	} {
		if _, err := tx.ExecContext(ctx, q, sid); err != nil {
			return err
		}
	}
	return nil
}

// failStale terminates a session whose base_head no longer matches. Nothing
// was committed: HEAD and history stay as they are, the reservation and the
// staging are released and the ledger is settled without a charge.
func failStale(ctx context.Context, tx *sql.Tx, session transaction.Session) error {
	if err := releaseLeases(ctx, tx, session.ID); err != nil {
		return err
	}
	if err := refreshQuota(ctx, tx, session.StorageKey); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE sessions SET state=?, failure=? WHERE id=? AND state=?", sessionFailed, failureHeadConflict, session.ID, sessionVerifying)
	return err
}

// revertVerification returns a session this attempt left in VERIFYING to
// UPLOADING, keeping its leases. A settled or failed session is untouched.
func (s *Store) revertVerification(sid string) error {
	ctx, cancel := context.WithTimeout(context.Background(), finalizeRevertTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return finalizeBusy(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE sessions SET state=? WHERE id=? AND state=?", sessionUploading, sid, sessionVerifying); err != nil {
		return err
	}
	return finalizeBusy(tx.Commit())
}

// repoHead reads the current HEAD of owner's repository. found is false when
// no repository of that owner carries the identifier.
func repoHead(ctx context.Context, q rowQuerier, owner, repoID string) (head any, found bool, err error) {
	var current sql.NullString
	err = q.QueryRowContext(ctx, "SELECT head FROM repositories WHERE owner=? AND id=?", owner, repoID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if current.Valid {
		return current.String, true, nil
	}
	return nil, true, nil
}
