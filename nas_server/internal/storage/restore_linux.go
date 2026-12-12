//go:build linux

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/mattn/go-sqlite3"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
	"rag.local/nas/pkg/objectfmt"
)

const (
	// operationRestore is sessions.operation of a restore. The quota ledger
	// already counts a RESERVED restore among the prepaid states.
	operationRestore = "restore"
	// restoreMessagePrefix begins the message of every restore Commit; the
	// source Commit's identifier follows, so a message is at most 72 bytes,
	// far below objectfmt.MaxMessageBytes.
	restoreMessagePrefix = "Restore "
)

var errRestoreVolume = errors.New("restore: data volume is required")

// Restore appends the snapshot of in.Commit to the owner's repository as a
// new immutable Commit, authorized by the repo:write grant tokenID. The
// idempotency key is bound to the source Commit and the base_head together:
// a retry repeats the stored outcome, a different request under the same key
// conflicts, and nothing is committed or charged twice.
//
// Admission is one SQLite write transaction under the volume's capacity lock.
// It checks the grant, the repository, the owner's session cap and that the
// source is a retained snapshot of this very repository and account; it then
// copies the source's membership into leases inside SQLite, its own Commit
// excepted, adds the new Commit, whose canonical bytes enter the inventory,
// and admits the logical quota and the physical capacity against everything
// else the volume owes before the session becomes RESERVED. A base_head that
// is not HEAD fails the session for good there, before a single Block is read.
//
// Every leased Block and structured object is then verified against its
// identifier with no transaction or row open, and a last transaction proves
// the membership to be exactly the source's and checks the source, the base,
// the grant and the lease again at the compare-and-swap, where HEAD, the
// permanent commit record, the snapshot references, the ledger and the result
// land together. The new Commit has the base as its parent, the source's root
// Tree as its root, the owner as its author, the session's creation instant as
// its time and a message naming the source, so a retry encodes the same bytes;
// the source may be HEAD itself. No Block is written: a restore only reads.
//
// A session left RESERVED by a crash or a refused verification is retried from
// its durable row until its lease lapses; a restore never enters VERIFYING. A
// source pruned while the session is RESERVED makes the settlement refuse with
// incomplete and leaves the session RESERVED with its leases, which a pruner
// must honor, until the client aborts it or it expires.
func (c Catalog) Restore(ctx context.Context, owner, repo, tokenID string, in transaction.RestoreRequest) (transaction.Session, error) {
	return c.RestoreWithPin(ctx, owner, repo, tokenID, in, nil)
}

// RestoreWithPin registers verification under the persisted session ID before
// reading its first block. Recovery/retry may have reused an existing ID.
func (c Catalog) RestoreWithPin(ctx context.Context, owner, repo, tokenID string, in transaction.RestoreRequest, pin func(context.Context, string) (context.Context, func(), error)) (transaction.Session, error) {
	if c.Volume == nil {
		return transaction.Session{}, errRestoreVolume
	}
	// The capacity lock covers the admission and its disk sample only; the
	// verification that follows hashes without holding it or any transaction.
	c.Volume.capacity.Lock()
	session, err := c.Store.restoreAdmit(ctx, owner, repo, tokenID, in, c.diskBudgetLocked)
	c.Volume.capacity.Unlock()
	if err != nil || session.State != sessionReserved {
		return session.Session, err
	}
	if pin != nil {
		var release func()
		ctx, release, err = pin(ctx, session.ID)
		if err != nil {
			return session.Session, err
		}
		defer release()
		current, err := c.Store.GetSession(ctx, owner, session.ID)
		if err != nil {
			return session.Session, err
		}
		if current.State != sessionReserved {
			return current, transaction.ErrConflict
		}
	}
	return c.Store.restoreFinish(ctx, c.Volume, owner, repo, tokenID, session)
}

// RestoreLive is Restore with the disk observation taken by sample inside the
// admission transaction instead of under the volume's capacity lock.
func (s *Store) RestoreLive(ctx context.Context, volume *Volume, owner, repo, tokenID string, in transaction.RestoreRequest, sample func() (transaction.DiskBudget, error)) (transaction.Session, error) {
	if sample == nil {
		return transaction.Session{}, reserveInvalid("malformed restore request", nil)
	}
	session, err := s.restoreAdmit(ctx, owner, repo, tokenID, in, sample)
	if err != nil || session.State != sessionReserved {
		return session.Session, err
	}
	return s.restoreFinish(ctx, volume, owner, repo, tokenID, session)
}

// restoreSession is a restore session together with the source Commit its key
// is bound to, which the shared session view does not carry.
type restoreSession struct {
	transaction.Session
	sourceCommit string
}

// validRestoreRequest applies to a restore what CreatePush applies to its
// key, base_head and identifiers.
func validRestoreRequest(owner, repo string, in transaction.RestoreRequest) bool {
	return adminapi.ValidUsername(owner) && repository.ValidID(repo) && idempotencyKeyPattern.MatchString(in.IdempotencyKey) &&
		validObjectID(in.Commit) && (in.BaseHead == nil || validObjectID(*in.BaseHead))
}

// restoreAdmit runs the admission transaction. A stale base is committed as
// the session's outcome inside; every other refusal leaves nothing behind.
func (s *Store) restoreAdmit(ctx context.Context, owner, repo, tokenID string, in transaction.RestoreRequest, sample func() (transaction.DiskBudget, error)) (restoreSession, error) {
	if !validRestoreRequest(owner, repo, in) {
		return restoreSession{}, reserveInvalid("malformed restore request", nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return restoreSession{}, reserveBusy(err)
	}
	defer tx.Rollback()
	session, err := restoreAdmitTx(ctx, tx, owner, repo, tokenID, in, sample)
	if err != nil {
		return session, err
	}
	if err := reserveBusy(tx.Commit()); err != nil {
		return restoreSession{}, err
	}
	return session, nil
}

// restoreAdmitTx authorizes the call, answers a retry from the stored session
// once the request is proven to be the same, and otherwise admits a new one:
// the source must be a retained snapshot of this repository and account, the
// base must be HEAD, the owner may hold at most MaxOwnerSessions live
// sessions, and the copied closure plus the new Commit must pass the same
// logical and physical admission a push passes.
func restoreAdmitTx(ctx context.Context, tx *sql.Tx, owner, repo, tokenID string, in transaction.RestoreRequest, sample func() (transaction.DiskBudget, error)) (restoreSession, error) {
	now := time.Now()
	if err := authorizeWrite(ctx, tx, tokenID, owner, now); err != nil {
		return restoreSession{}, err
	}
	key, err := ownerKey(ctx, tx, owner)
	if err != nil {
		return restoreSession{}, err
	}
	var one int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM repositories WHERE id=? AND owner=?", repo, owner).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return restoreSession{}, transaction.ErrNotFound
		}
		return restoreSession{}, err
	}
	existing, err := restoreByKey(ctx, tx, owner, key, repo, in.IdempotencyKey)
	if err == nil {
		if !sameRestoreRequest(existing, in) {
			return restoreSession{}, transaction.ErrConflict
		}
		return restoreReplay(ctx, tx, owner, repo, existing)
	}
	if !errors.Is(err, transaction.ErrNotFound) {
		return restoreSession{}, err
	}
	source, err := restoreSourceTx(ctx, tx, repo, key, in.Commit)
	if err != nil {
		return restoreSession{}, err
	}
	latest, found, err := repoHead(ctx, tx, owner, repo)
	if err != nil {
		return restoreSession{}, err
	}
	if !found {
		return restoreSession{}, transaction.ErrNotFound
	}
	var head *string
	if h, ok := latest.(string); ok {
		head = &h
	}
	rec, edges, err := newRestoreCommit(source.root, in.BaseHead, owner, now.UnixNano(), in.Commit)
	if err != nil {
		return restoreSession{}, err
	}
	// A base that is not HEAD can never be swapped in later: the session
	// records that outcome at once, with nothing copied or reserved.
	if !sameOptional(head, in.BaseHead) {
		session, err := insertRestoreSession(ctx, tx, owner, key, repo, in, rec.ID, now, sessionFailed, failureHeadConflict)
		if err != nil {
			return restoreSession{}, err
		}
		if err := reserveBusy(tx.Commit()); err != nil {
			return restoreSession{}, err
		}
		return session, headConflict(latest)
	}
	args := append([]any{key}, stateArgs()...)
	var active int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE storage_key=? AND state IN ("+inList(len(activeSessionStates))+") AND expires_ns>?", append(args, now.UnixNano())...).Scan(&active); err != nil {
		return restoreSession{}, err
	}
	if active >= transaction.MaxOwnerSessions {
		return restoreSession{}, refuse("busy", transaction.ErrBusy, "owner holds too many live sessions", map[string]any{"limit": int64(transaction.MaxOwnerSessions)})
	}
	session, err := insertRestoreSession(ctx, tx, owner, key, repo, in, rec.ID, now, sessionReserved, "")
	if err != nil {
		return restoreSession{}, err
	}
	st, err := copyRestoreClosure(ctx, tx, session, repo, source, rec, edges)
	if err != nil {
		return restoreSession{}, err
	}
	// The copy is only as good as the source: a snapshot that lost a member
	// row or carries a mistyped edge is refused here, before anything is
	// reserved, rather than reproduced under a new Commit.
	if err := auditClosure(ctx, tx, session.StorageKey, source.root, session.ID, session.Target); err != nil {
		return restoreSession{}, err
	}
	if err := admitReserve(ctx, tx, session.Session, owner, st, sample); err != nil {
		return restoreSession{}, err
	}
	if err := refreshQuota(ctx, tx, key); err != nil {
		return restoreSession{}, err
	}
	return session, nil
}

// restoreSessionTx reads the restore session sid as the active account owner
// sees it, within tx, together with the source Commit it is bound to.
func restoreSessionTx(ctx context.Context, tx *sql.Tx, owner, sid string) (restoreSession, error) {
	var r restoreSession
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return r, err
	}
	if session.Operation != operationRestore {
		return r, refuse("not_found", transaction.ErrNotFound, "not a restore session", nil)
	}
	if err := tx.QueryRowContext(ctx, "SELECT source_commit FROM sessions WHERE id=?", sid).Scan(&r.sourceCommit); err != nil {
		return r, err
	}
	r.Session = session
	return r, nil
}

// restoreByKey loads the restore session the owner's repository holds under
// the idempotency key, or reports that there is none.
func restoreByKey(ctx context.Context, tx *sql.Tx, owner, key, repo, idem string) (restoreSession, error) {
	var sid string
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE storage_key=? AND repo_id=? AND operation=? AND idem=?", key, repo, operationRestore, idem).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return restoreSession{}, transaction.ErrNotFound
	}
	if err != nil {
		return restoreSession{}, err
	}
	return restoreSessionTx(ctx, tx, owner, sid)
}

// sameRestoreRequest reports whether a stored restore session was created from
// exactly this request: the same source Commit, and a base_head where null and
// a Commit ID never match each other.
func sameRestoreRequest(s restoreSession, in transaction.RestoreRequest) bool {
	return s.sourceCommit == in.Commit && sameOptional(s.BaseHead, in.BaseHead)
}

// restoreReplay answers a retry from the stored session: a committed one with
// its result whatever HEAD is now, a failed one with the conflict again
// against the latest HEAD, a live reserved one by continuing it, and a lapsed
// lease or any other state as a conflict.
func restoreReplay(ctx context.Context, tx *sql.Tx, owner, repo string, s restoreSession) (restoreSession, error) {
	switch s.State {
	case sessionCommitted:
		return s, nil
	case sessionFailed:
		return s, restoreFailedAnswer(ctx, tx, owner, repo)
	case sessionReserved:
		if !live(s.Session, time.Now().UnixNano()) {
			return s, reserveConflict("session lease expired", nil)
		}
		return s, nil
	default:
		return s, reserveConflict("session is "+s.State, nil)
	}
}

// restoreFailedAnswer is the conflict a failed restore answers a retry with,
// naming the HEAD the repository carries now.
func restoreFailedAnswer(ctx context.Context, tx *sql.Tx, owner, repo string) error {
	latest, found, err := repoHead(ctx, tx, owner, repo)
	if err != nil {
		return err
	}
	if !found {
		return transaction.ErrNotFound
	}
	return headConflict(latest)
}

// restoreSource is what a restore copies: the root Tree of the source Commit
// and the count of the members its retained snapshot holds.
type restoreSource struct {
	root    string
	members int64
}

// restoreSourceTx requires commit to be a retained snapshot of this very
// repository and account. A pruned Commit keeps its record but has nothing to
// copy; another repository's or account's Commit is unknown here, as is one
// the repository never held.
func restoreSourceTx(ctx context.Context, tx *sql.Tx, repo, key, commit string) (restoreSource, error) {
	var src restoreSource
	var retained int
	err := tx.QueryRowContext(ctx, "SELECT root, retained FROM commits WHERE repo_id=? AND id=? AND storage_key=?", repo, commit, key).Scan(&src.root, &retained)
	if errors.Is(err, sql.ErrNoRows) {
		return src, refuse("not_found", transaction.ErrNotFound, "source commit is not in this repository", map[string]any{"commit": commit})
	}
	if err != nil {
		return src, err
	}
	if retained != 1 {
		return src, reserveIncomplete(commit, "source commit has no retained snapshot")
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM snapshot_objects WHERE repo_id=? AND commit_id=? AND storage_key=?", repo, commit, key).Scan(&src.members); err != nil {
		return src, err
	}
	if src.members == 0 || !validObjectID(src.root) {
		return src, reserveIncomplete(commit, "source commit has no retained snapshot")
	}
	return src, nil
}

// newRestoreCommit is the Commit a restore appends: the base as its parent,
// the source's root as its root, the owner as its author, the session's
// creation instant as its time and a message naming the source. Its bytes
// are validated like any staged metadata and its identifier is their typed
// digest.
func newRestoreCommit(root string, base *string, owner string, createdNS int64, source string) (ObjectRecord, []Edge, error) {
	var parents []objectfmt.ID
	if base != nil {
		id, err := objectfmt.ParseID(*base)
		if err != nil {
			return ObjectRecord{}, nil, reserveInvalid("base_head is not an object identifier", nil)
		}
		parents = []objectfmt.ID{id}
	}
	rootID, err := objectfmt.ParseID(root)
	if err != nil {
		return ObjectRecord{}, nil, reserveInvalid("source commit has no root Tree", map[string]any{"commit": source})
	}
	payload, err := objectfmt.CommitData{Parents: parents, Root: rootID, Author: owner, Time: createdNS, Message: restoreMessagePrefix + source}.Encode()
	if err != nil {
		return ObjectRecord{}, nil, reserveInvalid("restore commit does not encode: "+err.Error(), nil)
	}
	id, err := objectfmt.PayloadID(objectfmt.Commit, payload)
	if err != nil {
		return ObjectRecord{}, nil, reserveInvalid("restore commit does not hash: "+err.Error(), nil)
	}
	rec := ObjectRecord{ID: id.String(), Kind: int(objectfmt.Commit), Size: int64(len(payload)), Payload: payload}
	edges, err := PrepareMetadata(rec)
	return rec, edges, err
}

// insertRestoreSession stores the session in state, bound to its key, its
// source and its target. A collision of the random identifier is drawn again;
// the unique key is relied upon to make a concurrent request of the same key
// meet the first one's row.
func insertRestoreSession(ctx context.Context, tx *sql.Tx, owner, key, repo string, in transaction.RestoreRequest, target string, now time.Time, state, failure string) (restoreSession, error) {
	var failureArg any
	if failure != "" {
		failureArg = failure
	}
	for attempt := 0; attempt < 3; attempt++ {
		id, err := newSessionID()
		if err != nil {
			return restoreSession{}, err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,storage_key,repo_id,operation,idem,base_head,target,state,created_ns,expires_ns,result,failure,source_commit)
			VALUES(?,?,?,?,?,?,?,?,?,?,NULL,?,?) ON CONFLICT(storage_key,repo_id,operation,idem) DO NOTHING`,
			id, key, repo, operationRestore, in.IdempotencyKey, in.BaseHead, target, state, now.UnixNano(), now.Add(transaction.LeaseTime).UnixNano(), failureArg, in.Commit)
		var conflict sqlite3.Error
		if errors.As(err, &conflict) && conflict.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			continue
		}
		if err != nil {
			return restoreSession{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return restoreSession{}, err
		}
		if n == 0 {
			existing, err := restoreByKey(ctx, tx, owner, key, repo, in.IdempotencyKey)
			if err != nil {
				return restoreSession{}, err
			}
			if !sameRestoreRequest(existing, in) {
				return restoreSession{}, transaction.ErrConflict
			}
			return restoreReplay(ctx, tx, owner, repo, existing)
		}
		return restoreSessionTx(ctx, tx, owner, id)
	}
	return restoreSession{}, errors.New("session identifier collision persisted after retries")
}

// copyRestoreClosure leases the retained membership of the source, all but
// its own Commit, and the new Commit, whose canonical bytes enter the
// inventory with their single reference. The membership is copied inside
// SQLite, one row per object; nothing of the graph passes through Go. What
// returns is what admitReserve needs to estimate the rows this transaction
// writes.
func copyRestoreClosure(ctx context.Context, tx *sql.Tx, session restoreSession, repo string, source restoreSource, rec ObjectRecord, edges []Edge) (staging, error) {
	var st staging
	var copying int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM snapshot_objects WHERE repo_id=? AND commit_id=? AND storage_key=? AND id<>?", repo, session.sourceCommit, session.StorageKey, session.sourceCommit).Scan(&copying); err != nil {
		return st, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO leases(session,storage_key,id,kind,size_bytes,units)
		SELECT ?, storage_key, id, kind, size_bytes, units FROM snapshot_objects WHERE repo_id=? AND commit_id=? AND storage_key=? AND id<>?`,
		session.ID, repo, session.sourceCommit, session.StorageKey, session.sourceCommit)
	if err != nil {
		return st, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return st, err
	} else if int64(n) != copying {
		return st, reserveIncomplete(session.sourceCommit, "source snapshot changed while it was copied")
	}
	var indexed int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM objects WHERE storage_key=? AND id=?", session.StorageKey, rec.ID).Scan(&indexed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Only the bytes new to the inventory are written here; a Commit the
		// inventory already holds is proven identical by insertObject.
		st.newBytes, st.edges = rec.Size, int64(len(edges))
	}
	if err := insertObject(ctx, tx, session.StorageKey, rec, edges); err != nil {
		return st, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO leases(session,storage_key,id,kind,size_bytes,units) VALUES(?,?,?,?,?,1)", session.ID, session.StorageKey, rec.ID, rec.Kind, rec.Size); err != nil {
		return st, err
	}
	var units int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*), COALESCE(SUM(units),0) FROM leases WHERE session=?", session.ID).Scan(&st.leases, &units); err != nil {
		return st, err
	}
	if units > transaction.MaxSnapshotObjects {
		return st, reserveInvalid("snapshot has more units than the limit", map[string]any{"units": units, "limit": transaction.MaxSnapshotObjects})
	}
	return st, nil
}

// auditClosure proves that the leases of sid are exactly the closure of
// root: every object reachable from the root over the inventory's typed edges
// is a leased member of the edge's kind and Block length, every lease but the
// new Commit is reachable, and no Tree sits deeper than the format allows.
// Comparing the copy with the source's rows alone would reproduce a source
// that lost a member or gained an unreachable row under a new Commit. The
// leases are first staged into a temporary table, so each check is one
// anti-join; the walk is SQLite-backed and deduplicated, so a shared subtree
// costs one visit and a cycle ends at the depth cap.
func auditClosure(ctx context.Context, tx *sql.Tx, key, root, sid, skip string) error {
	for _, q := range []string{
		"DROP TABLE IF EXISTS temp.restore_members",
		"DROP TABLE IF EXISTS temp.restore_walk",
		"CREATE TEMP TABLE restore_members(id TEXT PRIMARY KEY NOT NULL, kind INTEGER NOT NULL, size_bytes INTEGER NOT NULL) WITHOUT ROWID",
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	// A refusal rolls the transaction back together with the temporary tables.
	if _, err := tx.ExecContext(ctx, "INSERT INTO restore_members(id, kind, size_bytes) SELECT id, kind, size_bytes FROM leases WHERE session=?", sid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE restore_walk(id TEXT PRIMARY KEY NOT NULL, kind INTEGER NOT NULL, depth INTEGER NOT NULL) WITHOUT ROWID"); err != nil {
		return err
	}
	// As in verifyClosure, seek (storage_key, source) once per walk row
	// instead of scanning every edge in this account for each object.
	if _, err := tx.ExecContext(ctx, `INSERT INTO restore_walk(id, kind, depth)
		SELECT id, max(kind), max(depth) FROM (
			WITH RECURSIVE walk(id, kind, depth) AS (
				SELECT ?, ?, 0
				UNION
				SELECT e.target, e.kind, w.depth + (e.kind = 3)
				FROM walk w CROSS JOIN object_edges e ON e.storage_key = ? AND e.source = w.id
				WHERE w.depth < ?
			) SELECT id, kind, depth FROM walk) GROUP BY id`, root, objectfmt.Tree, key, walkDepthCap); err != nil {
		return err
	}
	for _, check := range []struct {
		reason string
		query  string
		args   []any
	}{
		{"reachable object is not a member of the snapshot", `SELECT w.id FROM restore_walk w
			WHERE NOT EXISTS (SELECT 1 FROM restore_members m WHERE m.id = w.id) ORDER BY w.id LIMIT 1`, nil},
		{"member is not reachable from the root Tree", `SELECT id FROM restore_members
			WHERE id <> ? AND id NOT IN (SELECT id FROM restore_walk) ORDER BY id LIMIT 1`, []any{skip}},
		{"edge does not match its target member", `SELECT e.source FROM object_edges e
			JOIN restore_walk w ON w.id = e.source JOIN restore_members m ON m.id = e.target
			WHERE e.storage_key = ? AND (e.kind <> m.kind OR (e.kind = 1 AND e.expected_length IS NOT m.size_bytes))
			ORDER BY e.source, e.ordinal LIMIT 1`, []any{key}},
	} {
		id, found, err := firstRow(ctx, tx, check.query, check.args...)
		if err != nil {
			return err
		}
		if found {
			return finalizeIncomplete(id, check.reason)
		}
	}
	var depth int
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(max(depth),0) FROM restore_walk WHERE kind=?", objectfmt.Tree).Scan(&depth); err != nil {
		return err
	}
	if depth > objectfmt.MaxDepth {
		return reserveInvalid("snapshot exceeds the maximum Tree depth or contains a cycle", map[string]any{"max_depth": objectfmt.MaxDepth})
	}
	var kind int
	if err := tx.QueryRowContext(ctx, "SELECT kind FROM restore_members WHERE id=?", root).Scan(&kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return finalizeIncomplete(root, "root Tree is not a member of the snapshot")
		}
		return err
	}
	if kind != int(objectfmt.Tree) {
		return finalizeIncomplete(root, "root is not a Tree")
	}
	for _, q := range []string{"DROP TABLE temp.restore_walk", "DROP TABLE temp.restore_members"} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// restoreFinish verifies every leased object of the RESERVED session outside
// any transaction and then settles it. A refused verification decides nothing
// durable: the session keeps its leases and a retry takes it from there.
func (s *Store) restoreFinish(ctx context.Context, volume *Volume, owner, repo, tokenID string, session restoreSession) (transaction.Session, error) {
	if err := s.verifyLeased(ctx, volume, session.Session); err != nil {
		return session.Session, err
	}
	return s.settleRestore(ctx, owner, repo, tokenID, session)
}

// settleRestore is the one transaction that moves HEAD, records the commit and
// its snapshot, settles the ledger and stores the result. The grant and the
// lease are read again at the compare-and-swap itself, after the objects were
// proven, and the source is required to be retained still: a snapshot the
// user deleted in the meantime is not resurrected.
func (s *Store) settleRestore(ctx context.Context, owner, repo, tokenID string, session restoreSession) (transaction.Session, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, reserveBusy(err)
	}
	defer tx.Rollback()
	if err := authorizeWrite(ctx, tx, tokenID, owner, time.Now()); err != nil {
		return transaction.Session{}, err
	}
	session, err = restoreSessionTx(ctx, tx, owner, session.ID)
	if err != nil {
		return transaction.Session{}, err
	}
	// A concurrent retry of the same key may have settled or failed it since.
	switch session.State {
	case sessionCommitted:
		return session.Session, nil
	case sessionFailed:
		return session.Session, restoreFailedAnswer(ctx, tx, owner, repo)
	case sessionReserved:
	default:
		return session.Session, reserveConflict("session is "+session.State, nil)
	}
	if !live(session.Session, time.Now().UnixNano()) {
		return session.Session, reserveConflict("session lease expired", nil)
	}
	source, err := restoreSourceTx(ctx, tx, repo, session.StorageKey, session.sourceCommit)
	if err != nil {
		return session.Session, err
	}
	if err := verifyRestoreMembership(ctx, tx, session, repo, source); err != nil {
		return session.Session, err
	}
	commit, err := sealedCommit(ctx, tx, session.Session, owner)
	if err != nil {
		return session.Session, err
	}
	if commit.Root.String() != source.root || commit.Time != session.CreatedNS || commit.Message != restoreMessagePrefix+session.sourceCommit {
		return session.Session, finalizeIncomplete(session.Target, "restore commit does not describe the session")
	}
	summary, err := changeOf(ctx, tx, session.Session)
	if err != nil {
		return session.Session, err
	}
	record, err := json.Marshal(summary)
	if err != nil {
		return session.Session, err
	}
	var parent any
	if len(commit.Parents) == 1 {
		parent = commit.Parents[0].String()
	}

	settled := time.Now()
	if err := authorizeWrite(ctx, tx, tokenID, owner, settled); err != nil {
		return session.Session, err
	}
	if !live(session.Session, settled.UnixNano()) {
		return session.Session, reserveConflict("session lease expired", nil)
	}
	// Compare-and-swap: only the base the session was admitted against is
	// replaced. A HEAD that moved meanwhile fails the session for good.
	swapped, err := tx.ExecContext(ctx, "UPDATE repositories SET head=? WHERE id=? AND owner=? AND head IS ?", session.Target, repo, owner, session.BaseHead)
	if err != nil {
		return session.Session, err
	}
	n, err := swapped.RowsAffected()
	if err != nil {
		return session.Session, err
	}
	if n != 1 {
		latest, found, err := repoHead(ctx, tx, owner, repo)
		if err != nil {
			return session.Session, err
		}
		if !found {
			return session.Session, transaction.ErrNotFound
		}
		if err := failRestore(ctx, tx, session.Session); err != nil {
			return session.Session, err
		}
		if err := reserveBusy(tx.Commit()); err != nil {
			return transaction.Session{}, err
		}
		failure := failureHeadConflict
		session.State, session.Failure = sessionFailed, &failure
		return session.Session, headConflict(latest)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO commits(repo_id, id, storage_key, parent, root, author, time_ns, message, summary, retained)
		VALUES(?,?,?,?,?,?,?,?,?,1)`, repo, session.Target, session.StorageKey, parent, commit.Root.String(), commit.Author, commit.Time, commit.Message, string(record)); err != nil {
		return session.Session, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO snapshot_objects(repo_id, commit_id, storage_key, id, kind, size_bytes, units)
		SELECT ?, ?, storage_key, id, kind, size_bytes, units FROM leases WHERE session=?`, repo, session.Target, session.ID); err != nil {
		return session.Session, err
	}
	if err := releaseLeases(ctx, tx, session.ID); err != nil {
		return session.Session, err
	}
	if err := refreshQuota(ctx, tx, session.StorageKey); err != nil {
		return session.Session, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE sessions SET state=?, result=? WHERE id=? AND state=?", sessionCommitted, session.Target, session.ID, sessionReserved)
	if err != nil {
		return session.Session, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return session.Session, err
	} else if n != 1 {
		return session.Session, reserveConflict("session left RESERVED during restore", nil)
	}
	if err := reserveBusy(tx.Commit()); err != nil {
		return transaction.Session{}, err
	}
	session.State, session.Result = sessionCommitted, &session.Target
	return session.Session, nil
}

// verifyRestoreMembership proves, at the durable point and without writing,
// that the leases are exactly the source's retained members with the new
// Commit added: every leased member an identical snapshot row of the source
// and every such row leased, and the new Commit an identical inventory row
// whose single reference is the source's root Tree.
func verifyRestoreMembership(ctx context.Context, tx *sql.Tx, session restoreSession, repo string, source restoreSource) error {
	sid, key, sourceID := session.ID, session.StorageKey, session.sourceCommit
	for _, check := range []struct {
		reason string
		query  string
		args   []any
	}{
		{"lease has no identical member row in the source snapshot", `SELECT l.id FROM leases l
			LEFT JOIN snapshot_objects o ON o.repo_id = ? AND o.commit_id = ? AND o.storage_key = l.storage_key AND o.id = l.id
			WHERE l.session = ? AND l.id <> ? AND (o.id IS NULL OR o.kind <> l.kind OR o.size_bytes <> l.size_bytes OR o.units <> l.units)
			ORDER BY l.id LIMIT 1`, []any{repo, sourceID, sid, session.Target}},
		{"source snapshot member has no identical lease of the session", `SELECT o.id FROM snapshot_objects o
			LEFT JOIN leases l ON l.session = ? AND l.id = o.id
			WHERE o.repo_id = ? AND o.commit_id = ? AND o.storage_key = ? AND o.id <> ?
			AND (l.id IS NULL OR l.kind <> o.kind OR l.size_bytes <> o.size_bytes OR l.units <> o.units)
			ORDER BY o.id LIMIT 1`, []any{sid, repo, sourceID, key, sourceID}},
	} {
		id, found, err := firstRow(ctx, tx, check.query, check.args...)
		if err != nil {
			return err
		}
		if found {
			return finalizeIncomplete(id, check.reason)
		}
	}
	var target int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM leases l JOIN objects o ON o.storage_key = l.storage_key AND o.id = l.id
		WHERE l.session = ? AND l.id = ? AND l.kind = 4 AND l.units = 1 AND o.kind = 4 AND o.size_bytes = l.size_bytes
		AND (SELECT count(*) FROM object_edges e WHERE e.storage_key = o.storage_key AND e.source = o.id) = 1
		AND EXISTS (SELECT 1 FROM object_edges e WHERE e.storage_key = o.storage_key AND e.source = o.id AND e.ordinal = 0 AND e.kind = ? AND e.target = ?)`,
		sid, session.Target, objectfmt.Tree, source.root).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return finalizeIncomplete(session.Target, "restore commit is not an indexed object with the source's root Tree")
	}
	if err != nil {
		return err
	}
	// The edges were proven against their payloads during verification; the
	// walk here is the durable proof that the leases are the closure itself.
	return auditClosure(ctx, tx, key, source.root, sid, session.Target)
}

// failRestore terminates a restore whose base_head no longer matches. Nothing
// was committed: HEAD and history stay as they are, the reservation and the
// leases are released and the ledger is settled without a charge.
func failRestore(ctx context.Context, tx *sql.Tx, session transaction.Session) error {
	if err := releaseLeases(ctx, tx, session.ID); err != nil {
		return err
	}
	if err := refreshQuota(ctx, tx, session.StorageKey); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE sessions SET state=?, failure=? WHERE id=? AND state=?", sessionFailed, failureHeadConflict, session.ID, sessionReserved)
	return err
}
