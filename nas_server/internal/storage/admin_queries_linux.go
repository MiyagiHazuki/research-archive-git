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
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// Management actions served by Catalog.AdminQuery. The action selects code
// here; it is never a statement, a path or a table name.
const (
	ActionQuotaShow    = "quota.show"
	ActionQuotaSet     = "quota.set"
	ActionRepoList     = "repo.list"
	ActionRepoInspect  = "repo.inspect"
	ActionTxList       = "tx.list"
	ActionTxInspect    = "tx.inspect"
	ActionStorageStats = "storage.stats"
)

// CodeQuotaInUse is the transaction.Error code of a refused quota reduction.
const CodeQuotaInUse = "quota_in_use"

// adminListCap bounds one listing while the operation request carries no
// cursor: a scope with more rows is refused, never cut short.
const adminListCap = 10000

// adminScanChunk is how many directory entries a volume scan holds at once.
const adminScanChunk = 512

var (
	errNoStore = errors.New("management queries need a metadata store")
	// allSessionStates is every stored session state, the active ones first.
	allSessionStates = slices.Concat(activeSessionStates, []string{sessionCommitted, sessionAborted, sessionExpired, sessionFailed})
	// activeStatesIn is the active session states as an SQL IN list.
	activeStatesIn = "('" + strings.Join(activeSessionStates, "','") + "')"
)

// QuotaRow is one account's limits and ledger as the admin API reports them,
// a disabled account included. AvailableBytes is the limit less the used and
// reserved bytes; MaxObjects and AvailableObjects are nil without an object
// cap.
type QuotaRow struct {
	Username         string `json:"username"`
	Status           string `json:"status"`
	LimitBytes       int64  `json:"limit_bytes"`
	UsedBytes        int64  `json:"used_bytes"`
	ReservedBytes    int64  `json:"reserved_bytes"`
	AvailableBytes   int64  `json:"available_bytes"`
	MaxObjects       *int64 `json:"max_objects"`
	UsedObjects      int64  `json:"used_objects"`
	ReservedObjects  int64  `json:"reserved_objects"`
	AvailableObjects *int64 `json:"available_objects"`
	RepositoryCount  int64  `json:"repository_count"`
}

// QuotaOverview is every account's row in username order with the totals
// across them. A total that passed int64 is reported at its maximum and
// Overflow is set; MaxObjects is nil once any account has no object cap.
type QuotaOverview struct {
	Users  []QuotaRow  `json:"users"`
	Totals QuotaTotals `json:"totals"`
}

// QuotaTotals sums the accounts' limits and ledgers.
type QuotaTotals struct {
	Users           int64  `json:"users"`
	LimitBytes      int64  `json:"limit_bytes"`
	UsedBytes       int64  `json:"used_bytes"`
	ReservedBytes   int64  `json:"reserved_bytes"`
	AvailableBytes  int64  `json:"available_bytes"`
	MaxObjects      *int64 `json:"max_objects"`
	UsedObjects     int64  `json:"used_objects"`
	ReservedObjects int64  `json:"reserved_objects"`
	Overflow        bool   `json:"overflow"`
}

// RepoView is a repository as the admin API reports it, under a disabled
// owner too. RetainedSnapshots counts the commits whose contents are still
// held and CommitCount every permanent commit record, pruned ones included;
// SnapshotObjects is the rows its retained snapshots hold, Blocks and
// BlockBytes their distinct Blocks.
type RepoView struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Owner             string  `json:"owner"`
	OwnerStatus       string  `json:"owner_status"`
	Head              *string `json:"head"`
	RetainedSnapshots int64   `json:"retained_snapshots"`
	CommitCount       int64   `json:"commit_count"`
	SnapshotObjects   int64   `json:"snapshot_objects"`
	Blocks            int64   `json:"blocks"`
	BlockBytes        int64   `json:"block_bytes"`
	ActiveSessions    int64   `json:"active_sessions"`
}

// RepoList is a repository listing; Repos is empty, not null, for a scope
// without repositories.
type RepoList struct {
	Repos []RepoView `json:"repos"`
}

// SessionSummary is one session as a listing shows it, in its stored state.
// User is nil once the account behind the namespace is deleted and Repo nil
// once the repository is; LeaseLive tells whether the stored state may still
// change.
type SessionSummary struct {
	ID        string  `json:"id"`
	User      *string `json:"user"`
	Operation string  `json:"operation"`
	State     string  `json:"state"`
	RepoID    string  `json:"repo_id"`
	Repo      *string `json:"repo"`
	BaseHead  *string `json:"base_head"`
	Target    string  `json:"target"`
	CreatedNS int64   `json:"created_ns"`
	ExpiresNS int64   `json:"expires_ns"`
	LeaseLive bool    `json:"lease_live"`
	Result    *string `json:"result"`
	Failure   *string `json:"failure"`
}

// SessionList is a session listing; Sessions is empty, not null, for a scope
// without sessions.
type SessionList struct {
	Sessions []SessionSummary `json:"sessions"`
}

// SessionInspect is one session with what it still holds: the manifest parts
// and structured payloads staged for it, and its leases, split into the
// Blocks the inventory already holds and the ones still missing.
type SessionInspect struct {
	SessionSummary
	IdempotencyKey *string `json:"idempotency_key"`
	SourceCommit   *string `json:"source_commit"`
	PartCount      *int64  `json:"part_count"`
	PartsStaged    int64   `json:"parts_staged"`
	StagedObjects  int64   `json:"staged_objects"`
	StagedBytes    int64   `json:"staged_bytes"`
	Objects        int64   `json:"objects"`
	BlockBytes     int64   `json:"block_bytes"`
	BlocksPresent  int64   `json:"blocks_present"`
	BlocksMissing  int64   `json:"blocks_missing"`
}

// StorageStats is the physical footprint of the metadata and, when ragd runs
// with one, of the data volume. Without a volume Volume is nil and
// VolumeConfigured false; the metadata is reported either way.
type StorageStats struct {
	VolumeConfigured bool          `json:"volume_configured"`
	Metadata         MetadataStats `json:"metadata"`
	Volume           *VolumeStats  `json:"volume"`
}

// MetadataStats is the metadata database with its write-ahead log and shared
// memory file, each as the filesystem allocates it, and the space of the
// device they are on. ForeignFiles counts a name that is not a regular file.
// StagedPayloadBytes is structured payload held for sessions in flight; it
// leaves the database when they settle.
type MetadataStats struct {
	DatabaseBytes         int64       `json:"database_bytes"`
	DatabaseApparentBytes int64       `json:"database_apparent_bytes"`
	WalBytes              int64       `json:"wal_bytes"`
	ShmBytes              int64       `json:"shm_bytes"`
	AllocatedBytes        int64       `json:"allocated_bytes"`
	ForeignFiles          int64       `json:"foreign_files"`
	StagedPayloadBytes    int64       `json:"staged_payload_bytes"`
	Space                 DeviceSpace `json:"space"`
}

// DeviceSpace is what statfs reports of a device for the unprivileged
// daemon: its capacity, the bytes available, the margin every admission
// keeps free and what stays usable beyond that margin.
type DeviceSpace struct {
	CapacityBytes  uint64 `json:"capacity_bytes"`
	AvailableBytes uint64 `json:"available_bytes"`
	MarginBytes    uint64 `json:"margin_bytes"`
	UsableBytes    uint64 `json:"usable_bytes"`
}

// VolumeStats is the open data volume: its identifier, whether the metadata
// shares its device, its space and the Block tally below it.
type VolumeStats struct {
	ID         string      `json:"volume_id"`
	SameDevice bool        `json:"same_device"`
	Space      DeviceSpace `json:"space"`
	Blocks     BlockTally  `json:"blocks"`
}

// BlockTally classifies every regular file below the volume's Block layout,
// each once, by its allocated bytes, against the index rows read for its
// shard right before its directory. Registered Blocks are indexed; Protected
// ones are held by a retained snapshot or a lease, Unreferenced ones by
// nothing, which makes them candidates for the collector once its grace
// period passes and never eligible here. Pending Blocks are leased or
// journaled by a write in flight and not indexed yet; Orphan ones are unknown
// to the index and to every session. Temporary files are interrupted writes.
// ForeignEntries are names or types outside the layout: they are not opened
// and add no bytes. Inventory and Missing compare the index with the disk: an
// indexed Block without a file is missing, by its logical bytes.
type BlockTally struct {
	Namespaces         int64 `json:"namespaces"`
	Shards             int64 `json:"shards"`
	RegisteredBlocks   int64 `json:"registered_blocks"`
	RegisteredBytes    int64 `json:"registered_bytes"`
	ProtectedBlocks    int64 `json:"protected_blocks"`
	ProtectedBytes     int64 `json:"protected_bytes"`
	UnreferencedBlocks int64 `json:"unreferenced_blocks"`
	UnreferencedBytes  int64 `json:"unreferenced_bytes"`
	PendingBlocks      int64 `json:"pending_blocks"`
	PendingBytes       int64 `json:"pending_bytes"`
	OrphanBlocks       int64 `json:"orphan_blocks"`
	OrphanBytes        int64 `json:"orphan_bytes"`
	TemporaryFiles     int64 `json:"temporary_files"`
	TemporaryBytes     int64 `json:"temporary_bytes"`
	ForeignEntries     int64 `json:"foreign_entries"`
	InventoryBlocks    int64 `json:"inventory_blocks"`
	InventoryBytes     int64 `json:"inventory_bytes"`
	MissingBlocks      int64 `json:"missing_blocks"`
	MissingBytes       int64 `json:"missing_bytes"`
}

// AdminQuery serves the fixed management actions against the metadata and
// the volume. Every action is read-only but quota.set, which changes one
// account's limits; an unknown action is refused before anything is read.
func (c Catalog) AdminQuery(ctx context.Context, action string, in adminapi.OperationRequest) (any, error) {
	if c.Store == nil {
		return nil, errNoStore
	}
	switch action {
	case ActionQuotaShow:
		return c.Store.adminQuotaShow(ctx, in)
	case ActionQuotaSet:
		return c.Store.adminQuotaSet(ctx, in)
	case ActionRepoList:
		return c.Store.adminRepoList(ctx, in)
	case ActionRepoInspect:
		return c.Store.adminRepoInspect(ctx, in)
	case ActionTxList:
		return c.Store.adminTxList(ctx, in)
	case ActionTxInspect:
		return c.Store.adminTxInspect(ctx, in)
	case ActionStorageStats:
		return c.adminStorageStats(ctx)
	}
	return nil, adminInvalid("unknown management action", nil)
}

// adminScanner is satisfied by a row and by open rows.
type adminScanner interface{ Scan(...any) error }

// adminLookup is one way to find a repository.
type adminLookup struct {
	query string
	args  []any
}

// The admin refusals carry the admin API's codes and unwrap to the sentinel
// classes the rest of storage uses, so a caller may match either.
func adminInvalid(detail string, details map[string]any) error {
	return refuse("invalid_argument", transaction.ErrInvalid, detail, details)
}

func adminTooMany() error {
	return refuse("too_many_results", transaction.ErrInvalid, fmt.Sprintf("more than %d rows in scope; narrow the scope", adminListCap), map[string]any{"limit": int64(adminListCap)})
}

// adminAccountMissing tells an unknown account from one without a ledger.
func adminAccountMissing(ctx context.Context, q rowQuerier, name string) error {
	var one int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM users WHERE username=?", name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("user_not_found", errors.Join(auth.ErrUserNotFound, transaction.ErrNotFound), "account not found", nil)
	}
	if err != nil {
		return err
	}
	return errLedgerMissing
}

// adminAccountExists reports whether name is an account, disabled or not.
func adminAccountExists(ctx context.Context, q rowQuerier, name string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM users WHERE username=?", name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// adminAccountKey resolves an account, disabled or not, to its namespace.
func adminAccountKey(ctx context.Context, q rowQuerier, name string) (string, error) {
	var key string
	err := q.QueryRowContext(ctx, "SELECT storage_key FROM namespaces WHERE username=?", name).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", refuse("user_not_found", errors.Join(auth.ErrUserNotFound, transaction.ErrNotFound), "account not found", nil)
	}
	return key, err
}

// adminIntPtr is a nullable limit as the JSON views carry it.
func adminIntPtr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

// adminAnyInt is a nullable limit as an error detail: an absent cap is a nil
// value, not a nil pointer inside the interface, so a caller comparing with
// nil sees what JSON shows as null.
func adminAnyInt(n sql.NullInt64) any {
	if !n.Valid {
		return nil
	}
	return n.Int64
}

// adminSatAdd adds without wrapping: a sum past int64 saturates and says so.
func adminSatAdd(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64, true
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64, true
	}
	return a + b, false
}

// adminAvailable is a limit less counters, which never wrap.
func adminAvailable(limit int64, vals ...int64) int64 {
	var total int64
	for _, v := range vals {
		sum, over := adminSatAdd(total, v)
		if over || v < 0 {
			return math.MinInt64
		}
		total = sum
	}
	return limit - total
}

// quotaView lists an account with its ledger and its repository count.
const quotaView = `SELECT u.username, u.status, u.quota_bytes, u.max_objects, q.used_bytes, q.reserved_bytes, q.used_objects, q.reserved_objects,
	(SELECT count(*) FROM repositories WHERE owner = u.username)
	FROM users u JOIN quota_usage q ON q.username = u.username`

func adminScanQuota(row adminScanner) (QuotaRow, error) {
	var r QuotaRow
	if err := row.Scan(&r.Username, &r.Status, &r.LimitBytes, &r.MaxObjects, &r.UsedBytes, &r.ReservedBytes, &r.UsedObjects, &r.ReservedObjects, &r.RepositoryCount); err != nil {
		return r, err
	}
	r.AvailableBytes = adminAvailable(r.LimitBytes, r.UsedBytes, r.ReservedBytes)
	if r.MaxObjects != nil {
		n := adminAvailable(*r.MaxObjects, r.UsedObjects, r.ReservedObjects)
		r.AvailableObjects = &n
	}
	return r, nil
}

// add folds an account into the totals.
func (t *QuotaTotals) add(r QuotaRow) {
	t.Users++
	for _, p := range []struct {
		sum *int64
		v   int64
	}{{&t.LimitBytes, r.LimitBytes}, {&t.UsedBytes, r.UsedBytes}, {&t.ReservedBytes, r.ReservedBytes}, {&t.AvailableBytes, r.AvailableBytes}, {&t.UsedObjects, r.UsedObjects}, {&t.ReservedObjects, r.ReservedObjects}} {
		sum, over := adminSatAdd(*p.sum, p.v)
		*p.sum, t.Overflow = sum, t.Overflow || over
	}
	switch {
	case r.MaxObjects == nil:
		t.MaxObjects = nil
	case t.MaxObjects != nil:
		sum, over := adminSatAdd(*t.MaxObjects, *r.MaxObjects)
		*t.MaxObjects, t.Overflow = sum, t.Overflow || over
	}
}

// adminQuotaShow answers one account's row, or every account's in username
// order with the totals; a disabled account is shown like any other.
func (s *Store) adminQuotaShow(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	if in.User != "" {
		if !adminapi.ValidUsername(in.User) {
			return nil, adminInvalid("username is malformed", nil)
		}
		r, err := adminScanQuota(s.db.QueryRowContext(ctx, quotaView+" WHERE u.username=?", in.User))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, adminAccountMissing(ctx, s.db, in.User)
		}
		return r, err
	}
	rows, err := s.db.QueryContext(ctx, quotaView+" ORDER BY u.username LIMIT ?", adminListCap+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := QuotaOverview{Users: []QuotaRow{}, Totals: QuotaTotals{MaxObjects: new(int64)}}
	for rows.Next() {
		r, err := adminScanQuota(rows)
		if err != nil {
			return nil, err
		}
		out.Users = append(out.Users, r)
		out.Totals.add(r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Users) > adminListCap {
		return nil, adminTooMany()
	}
	return out, nil
}

// adminQuotaSet changes one account's limits inside one write transaction, so
// it is ordered against every reservation: one committed earlier is in the
// ledger read here and one starting later is admitted against the new
// limits. A limit below the used plus reserved bytes, or an object cap below
// the used plus reserved slots, changes nothing and reports the occupancy; a
// limit equal to it is accepted. A nil field keeps the stored value, so a
// max_objects omitted preserves the cap. DryRun answers the row the change
// would produce and writes nothing.
func (s *Store) adminQuotaSet(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	if !adminapi.ValidUsername(in.User) {
		return nil, adminInvalid("username is malformed", nil)
	}
	if in.LimitBytes == nil && in.MaxObjects == nil {
		return nil, adminInvalid("limit_bytes or max_objects is required", nil)
	}
	if in.LimitBytes != nil && *in.LimitBytes < 1 {
		return nil, adminInvalid("limit_bytes must be positive", nil)
	}
	if in.MaxObjects != nil && *in.MaxObjects < 1 {
		return nil, adminInvalid("max_objects must be positive", nil)
	}
	if in.DryRun && in.Confirm {
		return nil, adminInvalid("exactly one of dry_run and confirm", nil)
	}
	// The pool's connection is opened with _txlock=immediate, so BeginTx
	// takes the write lock here, before the ledger is read.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, reserveBusy(err)
	}
	defer tx.Rollback()
	var l reserveLedger
	var status string
	err = tx.QueryRowContext(ctx, `SELECT u.quota_bytes, u.max_objects, u.status, q.used_bytes, q.reserved_bytes, q.used_objects, q.reserved_objects
		FROM users u JOIN quota_usage q ON q.username = u.username WHERE u.username = ?`, in.User).
		Scan(&l.limit, &l.maxObjects, &status, &l.used, &l.reserved, &l.usedObjects, &l.reservedObjects)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, adminAccountMissing(ctx, tx, in.User)
	}
	if err != nil {
		return nil, err
	}
	limit, objects := l.limit, l.maxObjects
	if in.LimitBytes != nil {
		limit = *in.LimitBytes
	}
	if in.MaxObjects != nil {
		objects = sql.NullInt64{Int64: *in.MaxObjects, Valid: true}
	}
	shortBytes, bytesOver := quotaShortage(limit, l.used, l.reserved)
	var shortObjects int64
	var objectsOver bool
	if objects.Valid {
		shortObjects, objectsOver = quotaShortage(objects.Int64, l.usedObjects, l.reservedObjects)
	}
	if bytesOver || objectsOver {
		return nil, &transaction.Error{Code: CodeQuotaInUse, Details: map[string]any{
			"username":    in.User,
			"limit_bytes": l.limit, "used_bytes": l.used, "reserved_bytes": l.reserved,
			"requested_limit_bytes": limit, "shortage_bytes": shortBytes,
			"max_objects": adminAnyInt(l.maxObjects), "used_objects": l.usedObjects, "reserved_objects": l.reservedObjects,
			"requested_max_objects": adminAnyInt(objects), "shortage_objects": shortObjects,
		}}
	}
	var repos int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM repositories WHERE owner=?", in.User).Scan(&repos); err != nil {
		return nil, err
	}
	if !in.DryRun {
		res, err := tx.ExecContext(ctx, "UPDATE users SET quota_bytes=?, max_objects=? WHERE username=?", limit, objects, in.User)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n != 1 {
			return nil, errors.New("quota set did not update the account")
		}
		if err := tx.Commit(); err != nil {
			return nil, reserveBusy(err)
		}
	}
	row := QuotaRow{Username: in.User, Status: status, LimitBytes: limit, UsedBytes: l.used, ReservedBytes: l.reserved,
		MaxObjects: adminIntPtr(objects), UsedObjects: l.usedObjects, ReservedObjects: l.reservedObjects, RepositoryCount: repos}
	row.AvailableBytes = adminAvailable(limit, l.used, l.reserved)
	if objects.Valid {
		n := adminAvailable(objects.Int64, l.usedObjects, l.reservedObjects)
		row.AvailableObjects = &n
	}
	return row, nil
}

// repoView is one repository with its statistics.
var repoView = `SELECT r.id, r.name, r.owner, u.status, r.head,
	(SELECT count(*) FROM commits c WHERE c.repo_id = r.id AND c.retained = 1),
	(SELECT count(*) FROM commits c WHERE c.repo_id = r.id),
	(SELECT count(*) FROM snapshot_objects o WHERE o.repo_id = r.id),
	(SELECT count(*) FROM (SELECT id FROM snapshot_objects o WHERE o.repo_id = r.id AND kind = 1 GROUP BY id)),
	(SELECT COALESCE(SUM(size_bytes), 0) FROM (SELECT id, MAX(size_bytes) AS size_bytes FROM snapshot_objects o WHERE o.repo_id = r.id AND kind = 1 GROUP BY id)),
	(SELECT count(*) FROM sessions s WHERE s.repo_id = r.id AND s.state IN ` + activeStatesIn + `)
	FROM repositories r JOIN users u ON u.username = r.owner`

func adminScanRepo(row adminScanner) (RepoView, error) {
	var r RepoView
	err := row.Scan(&r.ID, &r.Name, &r.Owner, &r.OwnerStatus, &r.Head, &r.RetainedSnapshots, &r.CommitCount, &r.SnapshotObjects, &r.Blocks, &r.BlockBytes, &r.ActiveSessions)
	return r, err
}

// adminRepoList lists repositories, every owner's or one owner's, disabled
// owners included; an unknown owner is not an empty list.
func (s *Store) adminRepoList(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	query := repoView
	var args []any
	if in.User != "" {
		if !adminapi.ValidUsername(in.User) {
			return nil, adminInvalid("username is malformed", nil)
		}
		if ok, err := adminAccountExists(ctx, s.db, in.User); err != nil {
			return nil, err
		} else if !ok {
			return nil, adminAccountMissing(ctx, s.db, in.User)
		}
		query += " WHERE r.owner = ?"
		args = append(args, in.User)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY r.owner, r.name LIMIT ?", append(args, adminListCap+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := RepoList{Repos: []RepoView{}}
	for rows.Next() {
		r, err := adminScanRepo(rows)
		if err != nil {
			return nil, err
		}
		out.Repos = append(out.Repos, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Repos) > adminListCap {
		return nil, adminTooMany()
	}
	return out, nil
}

func adminRepoMissing() error {
	return refuse("not_found", errors.Join(repository.ErrNotFound, transaction.ErrNotFound), "repository not found", nil)
}

// adminRepoInspect answers one repository of an owner by name, or by its
// identifier when the name is one, and by identifier alone without an owner.
func (s *Store) adminRepoInspect(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	byID := repository.ValidID(in.Repo)
	named := in.User != "" && repository.ValidName(in.Repo)
	switch {
	case in.User != "" && !adminapi.ValidUsername(in.User), in.User == "" && !byID, !named && !byID:
		return nil, adminInvalid("repository is named by owner and name, or by identifier", nil)
	}
	var lookups []adminLookup
	if named {
		lookups = append(lookups, adminLookup{repoView + " WHERE r.owner = ? AND r.name = ?", []any{in.User, in.Repo}})
	}
	if byID {
		q, args := repoView+" WHERE r.id = ?", []any{in.Repo}
		if in.User != "" {
			q, args = repoView+" WHERE r.owner = ? AND r.id = ?", []any{in.User, in.Repo}
		}
		lookups = append(lookups, adminLookup{q, args})
	}
	for _, l := range lookups {
		r, err := adminScanRepo(s.db.QueryRowContext(ctx, l.query, l.args...))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		return r, err
	}
	return nil, adminRepoMissing()
}

// adminSessions lists a session with the account behind its namespace and
// its repository's name, either of which may be deleted by now.
const adminSessions = `SELECT s.id, n.username, s.operation, s.state, s.repo_id, r.name, s.base_head, s.target, s.created_ns, s.expires_ns, s.result, s.failure
	FROM sessions s JOIN namespaces n ON n.storage_key = s.storage_key
	LEFT JOIN repositories r ON r.id = s.repo_id`

func adminScanSession(row adminScanner, now int64) (SessionSummary, error) {
	var v SessionSummary
	var user, repo, base, result, failure sql.NullString
	if err := row.Scan(&v.ID, &user, &v.Operation, &v.State, &v.RepoID, &repo, &base, &v.Target, &v.CreatedNS, &v.ExpiresNS, &result, &failure); err != nil {
		return v, err
	}
	v.User, v.Repo, v.BaseHead, v.Result, v.Failure = optional(user), optional(repo), optional(base), optional(result), optional(failure)
	v.LeaseLive = live(transaction.Session{State: v.State, ExpiresNS: v.ExpiresNS}, now)
	return v, nil
}

// adminTxList lists sessions, newest first, by an optional account and an
// optional stored state; a scope without sessions is empty, not null.
func (s *Store) adminTxList(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	query := adminSessions
	var where []string
	var args []any
	if in.User != "" {
		if !adminapi.ValidUsername(in.User) {
			return nil, adminInvalid("username is malformed", nil)
		}
		key, err := adminAccountKey(ctx, s.db, in.User)
		if err != nil {
			return nil, err
		}
		where, args = append(where, "s.storage_key = ?"), append(args, key)
	}
	if in.State != "" {
		if !slices.Contains(allSessionStates, in.State) {
			return nil, adminInvalid("unknown session state", map[string]any{"states": allSessionStates})
		}
		where, args = append(where, "s.state = ?"), append(args, in.State)
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY s.created_ns DESC, s.id LIMIT ?", append(args, adminListCap+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now().UnixNano()
	out := SessionList{Sessions: []SessionSummary{}}
	for rows.Next() {
		v, err := adminScanSession(rows, now)
		if err != nil {
			return nil, err
		}
		out.Sessions = append(out.Sessions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Sessions) > adminListCap {
		return nil, adminTooMany()
	}
	return out, nil
}

// adminTxInspect answers one session with its account, its repository and
// what it still holds. Each read finishes before the next starts, so the
// pool's single connection is never waited on by itself.
func (s *Store) adminTxInspect(ctx context.Context, in adminapi.OperationRequest) (any, error) {
	if !validHex(in.Session, 32) {
		return nil, adminInvalid("session id is not 32 lowercase hex digits", nil)
	}
	v, err := adminScanSession(s.db.QueryRowContext(ctx, adminSessions+" WHERE s.id = ?", in.Session), time.Now().UnixNano())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refuse("not_found", transaction.ErrNotFound, "session not found", nil)
	}
	if err != nil {
		return nil, err
	}
	out := SessionInspect{SessionSummary: v}
	var idem, source sql.NullString
	var parts sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT idem, source_commit, part_count FROM sessions WHERE id=?", in.Session).Scan(&idem, &source, &parts); err != nil {
		return nil, err
	}
	out.IdempotencyKey, out.SourceCommit, out.PartCount = optional(idem), optional(source), adminIntPtr(parts)
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM manifest_parts WHERE session=?", in.Session).Scan(&out.PartsStaged); err != nil {
		return nil, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*), COALESCE(SUM(size_bytes), 0) FROM staged_objects WHERE session=?", in.Session).Scan(&out.StagedObjects, &out.StagedBytes); err != nil {
		return nil, err
	}
	var blocks int64
	err = s.db.QueryRowContext(ctx, `SELECT count(*), COALESCE(SUM(size_bytes) FILTER (WHERE kind = 1), 0),
		COALESCE(SUM(kind = 1 AND EXISTS (SELECT 1 FROM objects o WHERE o.storage_key = leases.storage_key AND o.id = leases.id)), 0),
		COALESCE(SUM(kind = 1), 0) FROM leases WHERE session = ?`, in.Session).
		Scan(&out.Objects, &out.BlockBytes, &out.BlocksPresent, &blocks)
	if err != nil {
		return nil, err
	}
	out.BlocksMissing = blocks - out.BlocksPresent
	return out, nil
}

// adminStorageStats measures the metadata footprint and, with a volume open,
// classifies every Block file below it. Nothing here decides what the
// collector may remove.
func (c Catalog) adminStorageStats(ctx context.Context) (any, error) {
	meta, sysDev, err := c.Store.adminMetadataStats(ctx)
	if err != nil {
		return nil, err
	}
	out := StorageStats{Metadata: meta}
	if c.Volume == nil {
		return out, nil
	}
	vol, err := c.adminVolumeStats(ctx, sysDev)
	if err != nil {
		return nil, err
	}
	out.VolumeConfigured, out.Volume = true, &vol
	return out, nil
}

// adminMetadataStats measures the database, its write-ahead log and its
// shared memory file as the filesystem allocates them, and the device they
// are on. The device identifier is returned for the same-device check.
func (s *Store) adminMetadataStats(ctx context.Context) (MetadataStats, uint64, error) {
	var m MetadataStats
	var dev uint64
	for _, f := range []struct {
		suffix    string
		allocated *int64
		apparent  *int64
	}{{"", &m.DatabaseBytes, &m.DatabaseApparentBytes}, {"-wal", &m.WalBytes, nil}, {"-shm", &m.ShmBytes, nil}} {
		st, present, err := adminLstat(s.path + f.suffix)
		if err != nil {
			return m, 0, err
		}
		if !present {
			continue
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
			m.ForeignFiles++
			continue
		}
		*f.allocated = st.Blocks * 512
		if f.apparent != nil {
			*f.apparent = st.Size
		}
		if f.suffix == "" {
			dev = uint64(st.Dev)
		}
	}
	sum, _ := adminSatAdd(m.DatabaseBytes, m.WalBytes)
	m.AllocatedBytes, _ = adminSatAdd(sum, m.ShmBytes)
	space, err := adminPathSpace(s.path)
	if err != nil {
		return m, 0, err
	}
	m.Space = space
	err = s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(size_bytes), 0) FROM staged_objects").Scan(&m.StagedPayloadBytes)
	return m, dev, err
}

// adminLstat is lstat, so a symlink is reported and never followed; present
// is false when nothing is at path.
func adminLstat(path string) (st syscall.Stat_t, present bool, err error) {
	if err = syscall.Lstat(path, &st); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return st, false, nil
		}
		return st, false, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	return st, true, nil
}

// adminPathSpace is the device space at path.
func adminPathSpace(path string) (DeviceSpace, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return DeviceSpace{}, &os.PathError{Op: "statfs", Path: path, Err: err}
	}
	return adminDeviceSpace(&st)
}

// adminDeviceSpace converts a statfs observation: blocks in units of the
// filesystem block size, for the unprivileged daemon, less the margin every
// admission keeps.
func adminDeviceSpace(st *syscall.Statfs_t) (DeviceSpace, error) {
	unit := st.Frsize
	if unit <= 0 {
		unit = st.Bsize
	}
	if unit <= 0 {
		return DeviceSpace{}, ErrVolume
	}
	capacity, capacityOK := adminScaleUint(st.Blocks, uint64(unit))
	available, availableOK := adminScaleUint(st.Bavail, uint64(unit))
	if !capacityOK || !availableOK {
		return DeviceSpace{}, ErrVolume
	}
	margin := uint64(pullSystemMargin)
	return DeviceSpace{CapacityBytes: capacity, AvailableBytes: available, MarginBytes: margin, UsableBytes: available - min(available, margin)}, nil
}

func adminScaleUint(n, unit uint64) (uint64, bool) {
	if n > math.MaxUint64/unit {
		return 0, false
	}
	return n * unit, true
}

// adminVolumeStats observes the volume through its verified descriptor and
// tallies the Block files below it against the index.
func (c Catalog) adminVolumeStats(ctx context.Context, sysDev uint64) (VolumeStats, error) {
	var vs VolumeStats
	v := c.Volume
	vs.ID = v.id
	var fsst syscall.Statfs_t
	var data syscall.Stat_t
	if err := syscall.Fstatfs(int(v.root.Fd()), &fsst); err != nil {
		return vs, err
	}
	if err := syscall.Fstat(int(v.root.Fd()), &data); err != nil {
		return vs, err
	}
	space, err := adminDeviceSpace(&fsst)
	if err != nil {
		return vs, err
	}
	vs.Space, vs.SameDevice = space, sysDev != 0 && uint64(data.Dev) == sysDev
	err = c.Store.db.QueryRowContext(ctx, "SELECT count(*), COALESCE(SUM(size_bytes), 0) FROM objects WHERE kind = 1").Scan(&vs.Blocks.InventoryBlocks, &vs.Blocks.InventoryBytes)
	if err != nil {
		return vs, err
	}
	indexed, err := c.adminScanBlocks(ctx, &vs.Blocks)
	if err != nil {
		return vs, err
	}
	// An indexed Block no classified file accounts for has no file here.
	vs.Blocks.MissingBlocks = max(vs.Blocks.InventoryBlocks-vs.Blocks.RegisteredBlocks, 0)
	vs.Blocks.MissingBytes = max(vs.Blocks.InventoryBytes-indexed, 0)
	return vs, nil
}

// adminScanBlocks walks users/ by descriptors, a namespace, a shard and a
// chunk of names at a time, and returns the logical bytes of the indexed
// Blocks it met, so the index is compared with what the disk holds.
// Directories are opened without following symlinks and names are admitted
// only in the Block layout; anything else is foreign and contributes no
// bytes. A volume without a users directory holds no Blocks.
func (c Catalog) adminScanBlocks(ctx context.Context, t *BlockTally) (int64, error) {
	users, err := fileAt(c.Volume.root, "users", syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open volume users directory: %w", err)
	}
	defer users.Close()
	var indexed int64
	err = adminEachEntry(ctx, users, func(owner string) error {
		if !validHex(owner, 32) {
			t.ForeignEntries++
			return nil
		}
		dir, err := fileAt(users, owner, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.ForeignEntries++
			return nil
		}
		defer dir.Close()
		blocks, err := fileAt(dir, "blocks", syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.ForeignEntries++
			return nil
		}
		defer blocks.Close()
		t.Namespaces++
		return adminEachEntry(ctx, blocks, func(shard string) error {
			if !validHex(shard, 2) {
				t.ForeignEntries++
				return nil
			}
			sd, err := fileAt(blocks, shard, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				t.ForeignEntries++
				return nil
			}
			defer sd.Close()
			t.Shards++
			n, err := c.adminScanShard(ctx, t, owner, sd)
			indexed += n
			return err
		})
	})
	return indexed, err
}

// chunkIndex is the index's word on one chunk of Block names: the indexed
// Blocks with their logical size, the Blocks a retained snapshot holds, the
// Blocks a session leases and the writes a crashed daemon journaled.
type chunkIndex struct {
	sizes     map[string]int64
	held      map[string]bool
	leased    map[string]bool
	journaled map[string]bool
}

// adminChunkIndex reads the index rows of one chunk of names, one statement
// per table and each closed before the next, so memory stays bounded by the
// chunk and the pool's single connection is never waited on by itself.
func (c Catalog) adminChunkIndex(ctx context.Context, owner string, names []string) (chunkIndex, error) {
	var idx chunkIndex
	if len(names) == 0 {
		return idx, nil
	}
	of := "storage_key = ? AND kind = 1 AND id IN (" + inList(len(names)) + ")"
	args := make([]any, 0, len(names)+1)
	for _, n := range append([]string{owner}, names...) {
		args = append(args, n)
	}
	sizes, err := adminQueryMap(ctx, c.Store.db, "SELECT id, size_bytes FROM objects WHERE "+of, func(r *sql.Rows) (string, int64, error) {
		var id string
		var size int64
		err := r.Scan(&id, &size)
		return id, size, err
	}, args...)
	if err != nil {
		return idx, err
	}
	idx.sizes = sizes
	for _, v := range []struct {
		query string
		set   *map[string]bool
	}{
		{"SELECT DISTINCT id FROM snapshot_objects WHERE " + of, &idx.held},
		{"SELECT DISTINCT id FROM leases WHERE " + of, &idx.leased},
		{"SELECT id FROM block_intents WHERE storage_key = ? AND id IN (" + inList(len(names)) + ")", &idx.journaled},
	} {
		if *v.set, err = adminQueryMap(ctx, c.Store.db, v.query, adminReadID, args...); err != nil {
			return idx, err
		}
	}
	return idx, nil
}

// adminScanShard classifies the entries of one shard, a chunk of names at a
// time, against the index rows read for that chunk just before; each file is
// counted once by its allocated bytes. It returns the logical bytes of the
// indexed Blocks among them.
func (c Catalog) adminScanShard(ctx context.Context, t *BlockTally, owner string, sd *os.File) (int64, error) {
	var indexed int64
	err := adminEachChunk(ctx, sd, func(names []string) error {
		var blocks []string // names in the Block layout; a temporary or foreign entry is judged by name alone
		for _, name := range names {
			if !strings.HasPrefix(name, tempPrefix) && validHex(name, 64) {
				blocks = append(blocks, name)
			}
		}
		idx, err := c.adminChunkIndex(ctx, owner, blocks)
		if err != nil {
			return err
		}
		for _, name := range names {
			allocated, regular, present := adminEntrySize(sd, name)
			if !present {
				continue
			}
			if strings.HasPrefix(name, tempPrefix) {
				if regular && validHex(name[len(tempPrefix):], 64) {
					t.TemporaryFiles++
					t.TemporaryBytes += allocated
				} else {
					t.ForeignEntries++
				}
				continue
			}
			if !regular || !validHex(name, 64) {
				t.ForeignEntries++
				continue
			}
			size, inIndex := idx.sizes[name]
			switch {
			case inIndex:
				t.RegisteredBlocks++
				t.RegisteredBytes += allocated
				indexed += size
				if idx.held[name] || idx.leased[name] {
					t.ProtectedBlocks++
					t.ProtectedBytes += allocated
				} else {
					t.UnreferencedBlocks++
					t.UnreferencedBytes += allocated
				}
			case idx.leased[name] || idx.journaled[name]:
				t.PendingBlocks++
				t.PendingBytes += allocated
			default:
				t.OrphanBlocks++
				t.OrphanBytes += allocated
			}
		}
		return nil
	})
	return indexed, err
}

// adminReadID reads an identifier column.
func adminReadID(r *sql.Rows) (string, bool, error) {
	var id string
	err := r.Scan(&id)
	return id, true, err
}

// adminQueryMap reads rows of an identifier and a value into a map and
// closes them before it returns, so the next read has the connection.
func adminQueryMap[V any](ctx context.Context, db *sql.DB, query string, read func(*sql.Rows) (string, V, error), args ...any) (map[string]V, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]V{}
	for rows.Next() {
		id, v, err := read(rows)
		if err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// adminEntrySize is what the filesystem allocates for name below dir, in
// 512-byte units, without following a symlink; present is false when the
// entry vanished since the directory was read, regular false for anything
// but a regular file.
func adminEntrySize(dir *os.File, name string) (allocated int64, regular, present bool) {
	var st syscall.Stat_t
	// O_PATH obtains a descriptor without opening a device or blocking on a FIFO.
	const oPath = 0x200000 // Linux O_PATH; fileAt also sets O_NOFOLLOW.
	f, err := fileAt(dir, name, oPath, 0)
	if err != nil {
		return 0, false, !errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return 0, false, true
	}
	return st.Blocks * 512, st.Mode&syscall.S_IFMT == syscall.S_IFREG, true
}

// adminEachChunk hands the names of a directory, read through its
// descriptor, to visit a chunk at a time, so a large shard holds one chunk of
// names at most and a cancelled scan stops before the next read.
func adminEachChunk(ctx context.Context, dir *os.File, visit func(names []string) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(adminScanChunk)
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		if len(names) > 0 {
			if err := visit(names); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) || (err == nil && len(entries) == 0) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// adminEachEntry is adminEachChunk one name at a time.
func adminEachEntry(ctx context.Context, dir *os.File, visit func(name string) error) error {
	return adminEachChunk(ctx, dir, func(names []string) error {
		for _, name := range names {
			if err := visit(name); err != nil {
				return err
			}
		}
		return nil
	})
}
