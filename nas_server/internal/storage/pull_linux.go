//go:build linux

package storage

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"syscall"
	"time"

	"github.com/mattn/go-sqlite3"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
	"rag.local/nas/pkg/objectfmt"
)

const (
	operationPull = "pull"
	// pullLeaseRows is how many SQLite rows one lease bills: its row in the
	// WITHOUT ROWID table and its entry in leases_by_object.
	pullLeaseRows int64 = 2
	// pullSystemMargin is what the metadata device keeps besides the rows a
	// pull still owes: the margin the reserve path keeps on its devices.
	pullSystemMargin uint64 = 64 << 20
)

var errPullVolume = errors.New("pull: data volume is required")

// CreatePull pins a retained snapshot as Catalog.CreatePull does, admitting
// its rows against the metadata device alone: a pull writes nothing to the
// data volume, which this entry does not observe.
func (s *Store) CreatePull(ctx context.Context, owner, repo string, commit *string) (transaction.Session, error) {
	return s.CreatePullLive(ctx, owner, repo, commit, func() (transaction.DiskBudget, error) {
		free, err := s.systemFree()
		if err != nil {
			return transaction.DiskBudget{}, err
		}
		return transaction.DiskBudget{SystemAvailable: free, SystemMargin: pullSystemMargin, DataAvailable: math.MaxUint64}, nil
	})
}

// CreatePull pins a retained snapshot of the owner's repository as a Pull
// session in RESERVED; a null commit selects HEAD, resolved in the same
// transaction, and an explicit commit still requires the repository to exist.
// The target is the Commit and the leases are exactly the snapshot's objects
// of the owner's namespace, metadata included, so a client reads the whole
// closure through the session until it ends or its lease lapses. A pin
// charges no logical quota; what it costs is lease rows on the metadata
// device, admitted together with everything every pending push or restore
// still owes, as the reserve path counts it, against the budget sample
// observes inside the transaction. A budget that cannot be observed is an
// error, never an admission. A commit without a retained snapshot in this
// repository, and an owner at the live-session cap, pin nothing.
func (s *Store) CreatePullLive(ctx context.Context, owner, repo string, commit *string, sample func() (transaction.DiskBudget, error)) (transaction.Session, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidID(repo) || (commit != nil && !validObjectID(*commit)) || sample == nil {
		return transaction.Session{}, reserveInvalid("malformed pull request", nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, reserveBusy(err)
	}
	defer tx.Rollback()
	key, err := ownerKey(ctx, tx, owner)
	if err != nil {
		return transaction.Session{}, err
	}
	var head sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT head FROM repositories WHERE id=? AND owner=?", repo, owner).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.Session{}, refuse("not_found", transaction.ErrNotFound, "repository not found", nil)
	}
	if err != nil {
		return transaction.Session{}, err
	}
	selected := ""
	if commit != nil {
		selected = *commit
	} else {
		if !head.Valid {
			return transaction.Session{}, refuse("not_found", transaction.ErrNotFound, "repository has no HEAD to pin", nil)
		}
		selected = head.String
	}
	count, err := retainedSnapshot(ctx, tx, repo, key, selected)
	if err != nil {
		return transaction.Session{}, err
	}
	now := time.Now().UnixNano()
	var active int
	args := append([]any{key}, stateArgs()...)
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE storage_key=? AND state IN ("+inList(len(activeSessionStates))+") AND expires_ns>?", append(args, now)...).Scan(&active); err != nil {
		return transaction.Session{}, err
	}
	if active >= transaction.MaxOwnerSessions {
		return transaction.Session{}, transaction.ErrBusy
	}
	if err := admitPull(ctx, tx, count, sample); err != nil {
		return transaction.Session{}, err
	}
	expires := now + transaction.LeaseTime.Nanoseconds()
	for attempt := 0; attempt < 3; attempt++ {
		id, err := newSessionID()
		if err != nil {
			return transaction.Session{}, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO sessions(id,storage_key,repo_id,operation,base_head,target,state,created_ns,expires_ns)
			VALUES(?,?,?,?,NULL,?,?,?,?)`, id, key, repo, operationPull, selected, sessionReserved, now, expires)
		var conflict sqlite3.Error
		if errors.As(err, &conflict) && conflict.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			continue
		}
		if err != nil {
			return transaction.Session{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO leases(session,storage_key,id,kind,size_bytes,units)
			SELECT ?, storage_key, id, kind, size_bytes, units FROM snapshot_objects WHERE repo_id=? AND commit_id=? AND storage_key=?`, id, repo, selected, key); err != nil {
			return transaction.Session{}, err
		}
		created, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE id=?", id))
		if err != nil {
			return transaction.Session{}, err
		}
		return created, tx.Commit()
	}
	return transaction.Session{}, errors.New("session identifier collision persisted after retries")
}

// CreatePull pins a snapshot as Store.CreatePullLive does, with the budget
// observed under the capacity lock, so an extent allocation cannot race the
// sample and a device shared by the metadata and the data is admitted as one
// pool.
func (c Catalog) CreatePull(ctx context.Context, owner, repo string, commit *string) (transaction.Session, error) {
	if c.Store == nil || c.Volume == nil {
		return transaction.Session{}, errPullVolume
	}
	c.Volume.capacity.Lock()
	defer c.Volume.capacity.Unlock()
	return c.Store.CreatePullLive(ctx, owner, repo, commit, c.diskBudgetLocked)
}

// retainedSnapshot requires commit to be a retained snapshot recorded under
// the owner's namespace in repo, holding at least its Commit and its root
// Tree and nothing of another namespace, and returns how many objects it
// holds. The schema does not tie a snapshot row to its commit's namespace,
// so the rows are counted by key.
func retainedSnapshot(ctx context.Context, q rowQuerier, repo, key, commit string) (int64, error) {
	var root string
	var retained int
	var count, members, foreign int64
	err := q.QueryRowContext(ctx, `SELECT c.root, c.retained,
		(SELECT count(*) FROM snapshot_objects o WHERE o.repo_id=c.repo_id AND o.commit_id=c.id AND o.storage_key=?),
		(SELECT count(*) FROM snapshot_objects o WHERE o.repo_id=c.repo_id AND o.commit_id=c.id AND o.storage_key=?
			AND ((o.id=c.id AND o.kind=?) OR (o.id=c.root AND o.kind=?))),
		(SELECT count(*) FROM snapshot_objects o WHERE o.repo_id=c.repo_id AND o.commit_id=c.id AND o.storage_key<>?)
		FROM commits c WHERE c.repo_id=? AND c.id=? AND c.storage_key=?`,
		key, key, objectfmt.Commit, objectfmt.Tree, key, repo, commit, key).Scan(&root, &retained, &count, &members, &foreign)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, refuse("not_found", transaction.ErrNotFound, "commit is not recorded in this repository", nil)
	}
	if err != nil {
		return 0, err
	}
	if retained != 1 {
		return 0, refuse("not_found", transaction.ErrNotFound, "commit snapshot is pruned", nil)
	}
	if foreign > 0 {
		return 0, reserveIncomplete(commit, "retained snapshot holds objects of another namespace")
	}
	if count < 2 || members != 2 {
		return 0, reserveIncomplete(commit, "retained snapshot lacks its commit or root")
	}
	return count, nil
}

// admitPull requires the devices to hold everything the volume still owes
// before this pull adds its rows, counted as admitReserve counts a reserve
// with no Blocks of its own: on the system device the lease rows of this
// pull, table and index, beside the snapshot rows and commit records every
// pending push or restore writes at finalize; on the data device the whole
// extents of every unpublished pending Block, less what uploads already
// allocated. Each is doubled for the WAL where it applies and carries the
// reserve path's slack, and each device keeps its margin. sample runs inside
// the transaction right before the check.
func admitPull(ctx context.Context, tx *sql.Tx, leases int64, sample func() (transaction.DiskBudget, error)) error {
	dataRounded, missing, pendingRows, pendingSessions, err := pendingObligations(ctx, tx, "")
	if err != nil {
		return err
	}
	budget, err := sample()
	if err != nil {
		return err
	}
	dataNeed, sysNeed, err := physicalNeeds(dataRounded, missing, 0, leases*pullLeaseRows+pendingRows+pendingSessions)
	if err != nil {
		return err
	}
	credit, err := creditAllocated(ctx, tx, "", budget)
	if err != nil {
		return err
	}
	if credit > uint64(dataRounded) {
		return ErrVolume
	}
	return admitPhysicalSpace(budget, sysNeed, dataNeed-credit)
}

// pendingObligations counts what every pending push or restore still writes:
// on the data device each unpublished Block once, its extent rounded to
// allocation units with a directory entry, and on the system device the
// snapshot rows and commit records of each pending session. The candidate
// sid of a reserve joins the pending set; a pull has none and passes "".
func pendingObligations(ctx context.Context, tx *sql.Tx, sid string) (dataRounded, missing, pendingRows, pendingSessions int64, err error) {
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(((size_bytes+?)/?)*?),0), COUNT(*) FROM (
		SELECT l.storage_key, l.id, MAX(l.size_bytes) AS size_bytes FROM leases l JOIN sessions s ON s.id = l.session
		WHERE `+candidateOrPrepaid+` AND l.kind=1
		AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.storage_key=l.storage_key AND o.id=l.id)
		GROUP BY l.storage_key, l.id)`, allocationUnit-1, allocationUnit, allocationUnit, sid).Scan(&dataRounded, &missing); err != nil {
		return
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(n),0), COUNT(*) FROM (
		SELECT count(*) AS n FROM leases l JOIN sessions s ON s.id = l.session
		WHERE `+candidateOrPrepaid+` GROUP BY l.session)`, sid).Scan(&pendingRows, &pendingSessions)
	return
}

// systemFree is the space statfs reports as available to the unprivileged
// daemon on the metadata database's device.
func (s *Store) systemFree() (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.path, &st); err != nil {
		return 0, err
	}
	unit := st.Frsize
	if unit <= 0 {
		unit = st.Bsize
	}
	if unit <= 0 || st.Bavail > ^uint64(0)/uint64(unit) {
		return 0, ErrVolume
	}
	return st.Bavail * uint64(unit), nil
}

// livePull loads pull session sid as the active owner sees it and requires
// it to be live: RESERVED with its lease unexpired. A session of another
// operation is not reachable through the pull paths.
func livePull(ctx context.Context, q rowQuerier, owner, sid string) (transaction.Session, error) {
	session, err := getSession(ctx, q, owner, sid)
	if err != nil {
		return session, err
	}
	if session.Operation != operationPull {
		return session, refuse("not_found", transaction.ErrNotFound, "operation does not pull", nil)
	}
	switch {
	case session.State != sessionReserved:
		return session, reserveConflict("session is "+session.State+" and has nothing to read", nil)
	case session.ExpiresNS <= time.Now().UnixNano():
		return session, reserveConflict("session lease expired", nil)
	}
	return session, nil
}

// PullManifest pages the pinned snapshot of pull session sid in identifier
// order after the cursor, up to limit descriptors. A Block is described by
// its size; a File, Tree or Commit carries its canonical payload, proven to
// hash to its identifier before it is served. One page holds at most
// objectfmt.MaxPayloadBytes of payload, which keeps a base64 response near
// 6 MiB, and always at least one object; payloads are read one row at a time
// and only the descriptors of this page are verified, so a later row never
// holds it back. An inventory row that does not match its lease fails the
// page, naming the object. Next is the identifier of the last descriptor
// returned, the cursor of the following page, or nil at the end.
func (s *Store) PullManifest(ctx context.Context, owner, sid, after string, limit int) (transaction.ManifestPage, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) || limit < 1 || limit > repository.MaxPageSize || (after != "" && !validObjectID(after)) {
		return transaction.ManifestPage{}, reserveInvalid("malformed manifest request", nil)
	}
	session, err := livePull(ctx, s.db, owner, sid)
	if err != nil {
		return transaction.ManifestPage{}, err
	}
	// SQLite reads BLOB lengths without fetching the bytes. Keep the BLOB
	// lookup inside CASE so the ordered window and the lookahead carry only
	// scalars. A missing payload costs zero bytes and still fails verification.
	rows, err := s.db.QueryContext(ctx, `SELECT l.id, l.kind, l.size_bytes,
		SUM(COALESCE(length(o.payload), 0)) OVER w,
		CASE WHEN l.kind<>1 AND row_number() OVER w <= ? AND SUM(COALESCE(length(o.payload), 0)) OVER w <= ?
			THEN (SELECT payload FROM objects WHERE storage_key=l.storage_key AND id=l.id) END
		FROM leases l LEFT JOIN objects o ON o.storage_key=l.storage_key AND o.id=l.id
		WHERE l.session=? AND l.id>?
		WINDOW w AS (ORDER BY l.id ROWS UNBOUNDED PRECEDING)
		ORDER BY l.id LIMIT ?`, limit, objectfmt.MaxPayloadBytes, session.ID, after, limit+1)
	if err != nil {
		return transaction.ManifestPage{}, err
	}
	defer rows.Close()
	page := transaction.ManifestPage{Objects: []transaction.Descriptor{}}
	for rows.Next() {
		var d transaction.Descriptor
		var carried int64
		if err := rows.Scan(&d.ID, &d.Kind, &d.Size, &carried, &d.Payload); err != nil {
			return transaction.ManifestPage{}, err
		}
		if len(page.Objects) == limit || (len(page.Objects) > 0 && carried > objectfmt.MaxPayloadBytes) {
			last := page.Objects[len(page.Objects)-1].ID
			page.Next = &last
			break
		}
		if d.Kind != int(objectfmt.Block) {
			if digest, err := objectfmt.PayloadID(objectfmt.Kind(d.Kind), d.Payload); err != nil || digest.String() != d.ID || int64(len(d.Payload)) != d.Size {
				return transaction.ManifestPage{}, reserveIncomplete(d.ID, "inventory payload does not match the lease")
			}
		}
		page.Objects = append(page.Objects, d)
	}
	return page, rows.Err()
}

// OpenPullObject returns the stored bytes of object id as pinned by the live
// pull session sid of the active owner, with its pinned size, after proving
// that they hash to the identifier: a Block through Volume.OpenBlock and a
// hash of the whole file, a structured object through the inventory payload.
// The read starts at offset zero so a handler may apply a Range. No SQL stays
// open while the bytes are read, and a descriptor that fails verification is
// closed before the refusal is returned.
func (c Catalog) OpenPullObject(ctx context.Context, owner, sid, id string) (transaction.ReadSeekCloser, int64, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) || !validObjectID(id) {
		return nil, 0, reserveInvalid("malformed object request", nil)
	}
	if c.Store == nil || c.Volume == nil {
		return nil, 0, errPullVolume
	}
	session, err := livePull(ctx, c.Store.db, owner, sid)
	if err != nil {
		return nil, 0, err
	}
	var kind int
	var size int64
	err = c.Store.db.QueryRowContext(ctx, "SELECT kind, size_bytes FROM leases WHERE session=? AND storage_key=? AND id=?", session.ID, session.StorageKey, id).Scan(&kind, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, refuse("not_found", transaction.ErrNotFound, "object is not pinned by this session", nil)
	}
	if err != nil {
		return nil, 0, err
	}
	if kind == int(objectfmt.Block) {
		return c.openPinnedBlock(ctx, session.StorageKey, id, size)
	}
	var payload []byte
	err = c.Store.db.QueryRowContext(ctx, "SELECT payload FROM objects WHERE storage_key=? AND id=?", session.StorageKey, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, reserveIncomplete(id, "object is leased but not in the inventory")
	}
	if err != nil {
		return nil, 0, err
	}
	if int64(len(payload)) != size {
		return nil, 0, reserveIncomplete(id, "inventory length does not match the lease")
	}
	if digest, err := objectfmt.PayloadID(objectfmt.Kind(kind), payload); err != nil || digest.String() != id {
		return nil, 0, reserveIncomplete(id, "inventory bytes do not hash to the identifier")
	}
	return payloadStream{bytes.NewReader(payload)}, size, nil
}

// openPinnedBlock hands out a stored Block only once its bytes hash to id
// under the file's own length and that length is the pinned size; the
// descriptor is closed on any failure.
func (c Catalog) openPinnedBlock(ctx context.Context, key, id string, size int64) (transaction.ReadSeekCloser, int64, error) {
	f, err := c.Volume.OpenBlock(key, id)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, 0, reserveIncomplete(id, "Block is leased but not stored")
	case errors.Is(err, ErrBlockCorrupt):
		return nil, 0, reserveIncomplete(id, "stored Block failed verification: "+err.Error())
	case err != nil:
		return nil, 0, fmt.Errorf("open block %s: %w", id, err)
	}
	refuse := func(err error) (transaction.ReadSeekCloser, int64, error) {
		f.Close()
		return nil, 0, err
	}
	if err := verifyStored(ctx, f, id); err != nil {
		if ctx.Err() != nil {
			return refuse(ctx.Err())
		}
		return refuse(reserveIncomplete(id, "stored Block failed verification: "+err.Error()))
	}
	st, err := f.Stat()
	if err != nil {
		return refuse(fmt.Errorf("stat block %s: %w", id, err))
	}
	if st.Size() != size {
		return refuse(reserveIncomplete(id, "stored Block length does not match the lease"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return refuse(fmt.Errorf("seek block %s: %w", id, err))
	}
	return f, size, nil
}

// payloadStream serves an inventory payload as a file-like body.
type payloadStream struct{ *bytes.Reader }

func (payloadStream) Close() error { return nil }
