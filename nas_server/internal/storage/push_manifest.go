//go:build linux

package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
	"rag.local/nas/pkg/objectfmt"
)

// Push sessions as stored in sessions.operation and sessions.state. The first
// four states are active: a live lease holds one of them, parts are staged in
// CREATED and a renew extends it. Every other state is final, and nothing is
// written to a final session or revives it.
const (
	operationPush    = "push"
	sessionCreated   = "CREATED"
	sessionReserved  = "RESERVED"
	sessionUploading = "UPLOADING"
	sessionVerifying = "VERIFYING"
	sessionCommitted = "COMMITTED"
	sessionAborted   = "ABORTED"
	sessionExpired   = "EXPIRED"
	sessionFailed    = "FAILED"
)

var activeSessionStates = []string{sessionCreated, sessionReserved, sessionUploading, sessionVerifying}

// MaxPartEdges is the number of references one manifest part may declare. It
// is enforced against each payload's entry count before that object is
// decoded and expanded into edge rows: two full Trees fill a part.
const MaxPartEdges = 2 * objectfmt.MaxEntries

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// rowQuerier is satisfied by the pool and by a transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sessionColumns lists sessions in the order scanSession reads them.
const sessionColumns = "id, storage_key, repo_id, operation, base_head, target, state, created_ns, expires_ns, result, failure"

// sessionTx reads the session sid as the active account owner sees it, within
// tx. An unknown identifier, another owner's session and a disabled owner are
// all ErrNotFound. The row is returned as stored: a lease that has lapsed
// keeps its active state until the sweeper records EXPIRED, so a caller that
// writes must also require live().
func sessionTx(ctx context.Context, tx *sql.Tx, owner, sid string) (transaction.Session, error) {
	return getSession(ctx, tx, owner, sid)
}

func getSession(ctx context.Context, q rowQuerier, owner, sid string) (transaction.Session, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) {
		return transaction.Session{}, transaction.ErrInvalid
	}
	key, err := ownerKey(ctx, q, owner)
	if err != nil {
		return transaction.Session{}, err
	}
	return scanSession(q.QueryRowContext(ctx, "SELECT "+sessionColumns+` FROM sessions s WHERE s.id=? AND s.storage_key=?
 AND EXISTS(SELECT 1 FROM repositories r WHERE r.id=s.repo_id AND r.owner=?)
 AND NOT EXISTS(SELECT 1 FROM lifecycle_intents i WHERE i.storage_key=s.storage_key AND (i.repo_id='' OR i.repo_id=s.repo_id) AND (i.session_id='' OR i.session_id=s.id))`, sid, key, owner))
}

// ownerKey resolves an active account to its immutable storage key, the
// namespace that every session, object and lease of the owner belongs to.
func ownerKey(ctx context.Context, q rowQuerier, owner string) (string, error) {
	var key string
	err := q.QueryRowContext(ctx, `SELECT n.storage_key FROM namespaces n JOIN users u ON u.username = n.username AND u.status='active' WHERE n.username=?`, owner).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", transaction.ErrNotFound
	}
	return key, err
}

func scanSession(row *sql.Row) (transaction.Session, error) {
	var s transaction.Session
	var base, result, failure sql.NullString
	err := row.Scan(&s.ID, &s.StorageKey, &s.RepoID, &s.Operation, &base, &s.Target, &s.State, &s.CreatedNS, &s.ExpiresNS, &result, &failure)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.Session{}, transaction.ErrNotFound
	}
	if err != nil {
		return transaction.Session{}, err
	}
	s.BaseHead, s.Result, s.Failure = optional(base), optional(result), optional(failure)
	return s, nil
}

// optional keeps NULL apart from the empty string.
func optional(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

// live reports whether a session in its stored state may still change: an
// active state whose lease has not lapsed. Every row of one operation is
// judged by the same instant.
func live(s transaction.Session, now int64) bool {
	return slices.Contains(activeSessionStates, s.State) && s.ExpiresNS > now
}

func validObjectID(s string) bool {
	_, err := objectfmt.ParseID(s)
	return err == nil
}

// newSessionID draws the public identifier of a session: 16 random bytes in
// lowercase hexadecimal, carrying no owner or repository information.
func newSessionID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// CreatePush opens a Push session of the target Commit on the owner's
// repository, or returns the session the idempotency key already named. The
// key belongs to the owner, repository and operation and is compared exactly;
// a replay must repeat the same target and base_head, where null and a Commit
// ID differ, and otherwise conflicts. The session starts CREATED with a lease
// of transaction.LeaseTime, and an owner holds at most MaxOwnerSessions active
// sessions whose lease has not lapsed.
func (s *Store) CreatePush(ctx context.Context, owner, repo string, in transaction.Create) (transaction.Session, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidID(repo) || !idempotencyKeyPattern.MatchString(in.IdempotencyKey) || !validObjectID(in.Target) || (in.BaseHead != nil && !validObjectID(*in.BaseHead)) {
		return transaction.Session{}, transaction.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, err
	}
	defer tx.Rollback()
	key, err := ownerKey(ctx, tx, owner)
	if err != nil {
		return transaction.Session{}, err
	}
	var one int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM repositories WHERE id=? AND owner=?", repo, owner).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.Session{}, transaction.ErrNotFound
	}
	if err != nil {
		return transaction.Session{}, err
	}
	existing, err := idempotentSession(ctx, tx, key, repo, in.IdempotencyKey)
	if err == nil {
		if !sameRequest(existing, in) {
			return transaction.Session{}, transaction.ErrConflict
		}
		return existing, nil
	}
	if !errors.Is(err, transaction.ErrNotFound) {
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
	expires := now + transaction.LeaseTime.Nanoseconds()
	for attempt := 0; attempt < 3; attempt++ {
		id, err := newSessionID()
		if err != nil {
			return transaction.Session{}, err
		}
		// The conflict clause covers the key only; a collision of the random
		// identifier still raises and is drawn again.
		res, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,storage_key,repo_id,operation,idem,base_head,target,state,created_ns,expires_ns)
			VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(storage_key,repo_id,operation,idem) DO NOTHING`, id, key, repo, operationPush, in.IdempotencyKey, in.BaseHead, in.Target, sessionCreated, now, expires)
		var conflict sqlite3.Error
		if errors.As(err, &conflict) && conflict.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			continue
		}
		if err != nil {
			return transaction.Session{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return transaction.Session{}, err
		}
		if n == 0 {
			existing, err := idempotentSession(ctx, tx, key, repo, in.IdempotencyKey)
			if err != nil {
				return transaction.Session{}, err
			}
			if !sameRequest(existing, in) {
				return transaction.Session{}, transaction.ErrConflict
			}
			return existing, nil
		}
		created, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE id=?", id))
		if err != nil {
			return transaction.Session{}, err
		}
		return created, tx.Commit()
	}
	return transaction.Session{}, errors.New("session identifier collision persisted after retries")
}

func idempotentSession(ctx context.Context, tx *sql.Tx, key, repo, idem string) (transaction.Session, error) {
	return scanSession(tx.QueryRowContext(ctx, "SELECT "+sessionColumns+" FROM sessions WHERE storage_key=? AND repo_id=? AND operation=? AND idem=?", key, repo, operationPush, idem))
}

// sameRequest reports whether a stored session was created from exactly this
// request. A nil base_head and a Commit ID never match each other.
func sameRequest(s transaction.Session, in transaction.Create) bool {
	return s.Target == in.Target && sameOptional(s.BaseHead, in.BaseHead)
}

func sameOptional(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// GetSession returns one session of an active owner in its stored state,
// including final states, so a client can read the result of a committed
// session after a lost reply.
func (s *Store) GetSession(ctx context.Context, owner, sid string) (transaction.Session, error) {
	return getSession(ctx, s.db, owner, sid)
}

// RenewSession extends the lease of a live session to transaction.LeaseTime
// from now and returns it. A final state or a lease that has already lapsed
// is ErrConflict and the row is left untouched: renewal never revives.
func (s *Store) RenewSession(ctx context.Context, owner, sid string) (transaction.Session, error) {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) {
		return transaction.Session{}, transaction.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.Session{}, err
	}
	defer tx.Rollback()
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return transaction.Session{}, err
	}
	now := time.Now().UnixNano()
	if !live(session, now) {
		return transaction.Session{}, transaction.ErrConflict
	}
	session.ExpiresNS = now + transaction.LeaseTime.Nanoseconds()
	res, err := tx.ExecContext(ctx, "UPDATE sessions SET expires_ns=? WHERE id=? AND state=? AND expires_ns>?", session.ExpiresNS, sid, session.State, now)
	if err != nil {
		return transaction.Session{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return transaction.Session{}, err
	}
	if n != 1 {
		return transaction.Session{}, transaction.ErrConflict
	}
	return session, tx.Commit()
}

// stagedDescriptor is one verified descriptor: the row to stage and the
// references its canonical payload declares, in wire order.
type stagedDescriptor struct {
	id      string
	kind    int
	size    int64
	payload []byte
	units   int64
	edges   []Edge
}

// stagedPart is a parsed and verified manifest part, complete before any
// transaction opens. Only decoded payloads are kept; the body itself is
// identified by its digest.
type stagedPart struct {
	digest    [32]byte
	size      int
	objects   []stagedDescriptor
	units     int64
	metaBytes int64
}

// StagePart records part of a push session's manifest. The body is an exact
// JSON array of descriptors (api/push-manifest-v1.md) identified by the
// untyped SHA-256 of its bytes; every descriptor is verified against
// api/object-format-v1.md and staged together with the references its payload
// declares. Parsing, hashing and edge extraction finish before the write
// transaction opens. The same body for the same part is a no-op in any live
// state. A different body, a new part once the manifest is sealed, a
// descriptor another part already staged, or any part on a final or lapsed
// session is ErrConflict. Block bytes travel elsewhere: only their size is
// recorded here.
func (s *Store) StagePart(ctx context.Context, owner, sid string, part int, raw []byte) error {
	if !adminapi.ValidUsername(owner) || !validHex(sid, 32) || part < 0 || part >= transaction.MaxParts {
		return transaction.ErrInvalid
	}
	staged, err := parsePart(raw)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	session, err := sessionTx(ctx, tx, owner, sid)
	if err != nil {
		return err
	}
	if session.Operation != operationPush {
		return transaction.ErrNotFound
	}
	now := time.Now().UnixNano()
	if !live(session, now) {
		return transaction.ErrConflict
	}
	var digest []byte
	err = tx.QueryRowContext(ctx, "SELECT digest FROM manifest_parts WHERE session=? AND part=?", sid, part).Scan(&digest)
	switch {
	case err == nil:
		if !bytes.Equal(digest, staged.digest[:]) {
			return transaction.ErrConflict
		}
		return tx.Commit()
	case errors.Is(err, sql.ErrNoRows):
		if session.State != sessionCreated {
			return transaction.ErrConflict
		}
	default:
		return err
	}
	if err := withinBudgets(ctx, tx, session, staged, now); err != nil {
		return err
	}
	if err := insertPart(ctx, tx, sid, part, staged); err != nil {
		return err
	}
	return tx.Commit()
}

// parsePart validates a part body in full and returns what to stage. Every
// limit is checked before memory is spent on it: the body size, then the
// number of descriptors, then each declared size and the references each
// payload header declares, and only then is an object hashed and decoded.
func parsePart(raw []byte) (*stagedPart, error) {
	if len(raw) == 0 || len(raw) > transaction.MaxPartBytes || !utf8.Valid(raw) {
		return nil, transaction.ErrInvalid
	}
	part := &stagedPart{size: len(raw), objects: []stagedDescriptor{}}
	part.digest = sha256.Sum256(raw)
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return nil, transaction.ErrInvalid
	}
	seen := make(map[string]struct{})
	edges := 0
	for dec.More() {
		if len(part.objects) == transaction.MaxPartObjects {
			return nil, fmt.Errorf("%w: more than %d descriptors in one part", transaction.ErrInvalid, transaction.MaxPartObjects)
		}
		d, declared, err := parseDescriptor(dec)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[d.id]; dup {
			return nil, fmt.Errorf("%w: descriptor %s appears twice in the part", transaction.ErrInvalid, d.id)
		}
		if edges += declared; edges > MaxPartEdges {
			return nil, fmt.Errorf("%w: part declares %d references, more than %d", transaction.ErrInvalid, edges, MaxPartEdges)
		}
		if d.kind != int(objectfmt.Block) {
			d.edges, err = PrepareMetadata(ObjectRecord{ID: d.id, Kind: d.kind, Size: d.size, Payload: d.payload})
			if err != nil {
				return nil, fmt.Errorf("%w: descriptor %s: %v", transaction.ErrInvalid, d.id, err)
			}
			if len(d.edges) != declared {
				return nil, fmt.Errorf("descriptor %s declares %d references but decodes to %d", d.id, declared, len(d.edges))
			}
		}
		d.units = units(d)
		part.units += d.units
		if d.kind != int(objectfmt.Block) {
			part.metaBytes += d.size
		}
		seen[d.id] = struct{}{}
		part.objects = append(part.objects, d)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim(']') {
		return nil, transaction.ErrInvalid
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, transaction.ErrInvalid
	}
	return part, nil
}

// units is how many objects a staged object counts as for the object quota:
// a Tree is itself plus one per entry, everything else is one.
func units(d stagedDescriptor) int64 {
	if d.kind == int(objectfmt.Tree) {
		return 1 + int64(len(d.edges))
	}
	return 1
}

// parseDescriptor reads one descriptor object from dec. Each of the four keys
// may appear once and no other key is known, and a value must be of its JSON
// type, so "1", 1.0 or null never pass as a kind. A Block is id, kind and
// size; a File, Tree or Commit adds the base64 payload of exactly size
// canonical bytes. declared is the reference count the payload header
// announces, read before the object is decoded.
func parseDescriptor(dec *json.Decoder) (d stagedDescriptor, declared int, err error) {
	var payload []byte
	var seen [4]bool
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return d, 0, transaction.ErrInvalid
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return d, 0, transaction.ErrInvalid
		}
		key, ok := tok.(string)
		if !ok {
			return d, 0, transaction.ErrInvalid
		}
		var target any
		var i int
		switch key {
		case "id":
			target, i = &d.id, 0
		case "kind":
			target, i = &d.kind, 1
		case "size":
			target, i = &d.size, 2
		case "payload":
			target, i = &payload, 3
		default:
			return d, 0, fmt.Errorf("%w: unknown descriptor key %q", transaction.ErrInvalid, key)
		}
		if seen[i] {
			return d, 0, fmt.Errorf("%w: repeated descriptor key %q", transaction.ErrInvalid, key)
		}
		seen[i] = true
		if err := dec.Decode(target); err != nil {
			return d, 0, transaction.ErrInvalid
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return d, 0, transaction.ErrInvalid
	}
	if !seen[0] || !seen[1] || !seen[2] {
		return d, 0, transaction.ErrInvalid
	}
	id, err := objectfmt.ParseID(d.id)
	if err != nil {
		return d, 0, transaction.ErrInvalid
	}
	d.id = id.String()
	switch objectfmt.Kind(d.kind) {
	case objectfmt.Block:
		if seen[3] {
			return d, 0, fmt.Errorf("%w: Block %s carries a payload", transaction.ErrInvalid, d.id)
		}
		if d.size < 1 || d.size > objectfmt.MaxBlockBytes {
			return d, 0, transaction.ErrInvalid
		}
	case objectfmt.File, objectfmt.Tree, objectfmt.Commit:
		if !seen[3] || len(payload) == 0 || int64(len(payload)) != d.size || d.size > objectfmt.MaxPayloadBytes {
			return d, 0, transaction.ErrInvalid
		}
		d.payload = payload
		if declared, err = declaredEdges(d.kind, payload); err != nil {
			return d, 0, err
		}
	default:
		return d, 0, transaction.ErrInvalid
	}
	return d, declared, nil
}

// declaredEdges reads the entry count from the header of a File or Tree
// payload (mode, mtime[, size], then the count as u64be; see
// api/object-format-v1.md) without decoding it. A Commit declares exactly its
// root Tree. A payload too short for its header, or one announcing more
// entries than the format allows, is refused here rather than decoded.
func declaredEdges(kind int, payload []byte) (int, error) {
	var at int
	switch objectfmt.Kind(kind) {
	case objectfmt.Commit:
		return 1, nil
	case objectfmt.Tree:
		at = 10
	case objectfmt.File:
		at = 18
	}
	if len(payload) < at+8 {
		return 0, transaction.ErrInvalid
	}
	n := binary.BigEndian.Uint64(payload[at:])
	if n > objectfmt.MaxEntries {
		return 0, transaction.ErrInvalid
	}
	return int(n), nil
}

// withinBudgets refuses a part that would push its session past
// MaxSnapshotObjects units, or the owner past MaxStagedBytesPerOwner of
// payload held for its active, unexpired sessions. Block descriptors hold no
// bytes and count as one unit only.
func withinBudgets(ctx context.Context, tx *sql.Tx, session transaction.Session, staged *stagedPart, now int64) error {
	var units int64
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(units),0) FROM staged_objects WHERE session=?", session.ID).Scan(&units); err != nil {
		return err
	}
	if units+staged.units > transaction.MaxSnapshotObjects {
		return fmt.Errorf("%w: snapshot would hold %d units, more than %d", transaction.ErrInvalid, units+staged.units, transaction.MaxSnapshotObjects)
	}
	args := append([]any{session.StorageKey}, stateArgs()...)
	args = append(args, now, objectfmt.Block)
	var pending int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(o.size_bytes),0) FROM staged_objects o JOIN sessions x ON x.id=o.session
		WHERE x.storage_key=? AND x.state IN (`+inList(len(activeSessionStates))+`) AND x.expires_ns>? AND o.kind<>?`, args...).Scan(&pending)
	if err != nil {
		return err
	}
	if pending+staged.metaBytes > transaction.MaxStagedBytesPerOwner {
		return fmt.Errorf("%w: %d bytes of manifest pending for the owner, more than %d", transaction.ErrBusy, pending, transaction.MaxStagedBytesPerOwner)
	}
	return nil
}

// insertPart writes the part, then every object, its edges and finally the
// payloads. A foreign key lookup into the WITHOUT ROWID staged_objects reads
// the whole row it lands on, so a payload that is present while edges are
// written costs its size for every edge: a 3 MiB Tree turns 131,072 inserts
// from 0.2 s into 25 s under the write lock. Objects therefore go in empty,
// their edges follow, and only then are the payloads filled in. Lookups from
// a later part still pay for payloads earlier parts stored; only the schema,
// whose staged_edges references a table that holds payloads, can remove that.
// A descriptor belongs to exactly one part, so an object another part staged
// is a conflict and nothing of this part is written.
func insertPart(ctx context.Context, tx *sql.Tx, sid string, part int, staged *stagedPart) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO manifest_parts(session,part,digest,size_bytes) VALUES(?,?,?,?)", sid, part, staged.digest[:], staged.size); err != nil {
		return err
	}
	repeated, err := tx.PrepareContext(ctx, "SELECT 1 FROM staged_objects WHERE session=? AND id=?")
	if err != nil {
		return err
	}
	defer repeated.Close()
	objects, err := tx.PrepareContext(ctx, "INSERT INTO staged_objects(session,part,id,kind,size_bytes,payload,units) VALUES(?,?,?,?,?,NULL,?)")
	if err != nil {
		return err
	}
	defer objects.Close()
	edges, err := tx.PrepareContext(ctx, "INSERT INTO staged_edges(session,source,ordinal,target,kind,expected_length) VALUES(?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer edges.Close()
	for _, d := range staged.objects {
		var one int
		err := repeated.QueryRowContext(ctx, sid, d.id).Scan(&one)
		switch {
		case err == nil:
			return fmt.Errorf("%w: object %s is already staged by another part", transaction.ErrConflict, d.id)
		case errors.Is(err, sql.ErrNoRows):
		default:
			return err
		}
		if _, err := objects.ExecContext(ctx, sid, part, d.id, d.kind, d.size, d.units); err != nil {
			return err
		}
		for ordinal, e := range d.edges {
			if _, err := edges.ExecContext(ctx, sid, d.id, ordinal, e.ID, e.Kind, e.Length); err != nil {
				return err
			}
		}
	}
	return fillPayloads(ctx, tx, sid, staged.objects)
}

// fillPayloads stores the canonical bytes once no more edges are written.
// Every structured object of the part must still be empty, or the part is
// not what was just written.
func fillPayloads(ctx context.Context, tx *sql.Tx, sid string, objects []stagedDescriptor) error {
	fill, err := tx.PrepareContext(ctx, "UPDATE staged_objects SET payload=? WHERE session=? AND id=? AND payload IS NULL")
	if err != nil {
		return err
	}
	defer fill.Close()
	for _, d := range objects {
		if d.payload == nil {
			continue
		}
		res, err := fill.ExecContext(ctx, d.payload, sid, d.id)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("payload of %s was not recorded", d.id)
		}
	}
	return nil
}

func stateArgs() []any {
	args := make([]any, len(activeSessionStates))
	for i, state := range activeSessionStates {
		args[i] = state
	}
	return args
}

func inList(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
