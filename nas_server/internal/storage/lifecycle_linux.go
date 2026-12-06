//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// Lifecycle actions as stored in lifecycle_intents.action and named on the
// local socket.
const (
	ActionUserDisable = "user.disable"
	ActionUserDelete  = "user.delete"
	ActionRepoDelete  = "repo.delete"
	ActionTxAbort     = "tx.abort"
)

// ScopeIntent is the immutable scope of one lifecycle operation, captured by
// PlanLifecycle and carried unchanged through FenceLifecycle and
// FinishLifecycle: the namespace key and the account it was bound to, and for
// a narrower scope the repository and the session; a broader scope leaves
// those empty. Every later step names the captured key, repository and
// session only, so a recreated account or repository is never reached.
type ScopeIntent struct {
	Key    string
	Owner  string
	RepoID string
	SID    string
	Action string
}

// valid reports whether the scope names exactly what its action needs.
func (s ScopeIntent) valid() bool {
	if !validHex(s.Key, 32) || !adminapi.ValidUsername(s.Owner) {
		return false
	}
	switch s.Action {
	case ActionUserDisable, ActionUserDelete:
		return s.RepoID == "" && s.SID == ""
	case ActionRepoDelete:
		return repository.ValidID(s.RepoID) && s.SID == ""
	case ActionTxAbort:
		return repository.ValidID(s.RepoID) && validHex(s.SID, 32)
	}
	return false
}

// PlanLifecycle resolves the target of action from in and reports the durable
// resources in its scope, changing nothing: a preview and an execution start
// from the same resolution. The namespace is looked up by the account name as
// it stands, active or disabled; a repository by owner and name; a session by
// its opaque identifier. A delete or abort without a target, and an abort of
// a session that already ended, return an empty scope: nothing is left to do
// and the caller answers with the impact alone. Disabling an unknown account
// is not found. DryRun is echoed; whether the caller may proceed is decided
// elsewhere.
func (s *Store) PlanLifecycle(ctx context.Context, action string, in adminapi.OperationRequest) (ScopeIntent, adminapi.Impact, error) {
	impact := adminapi.Impact{Action: action, User: in.User, Repo: in.Repo, Session: in.Session, DryRun: in.DryRun}
	var scope ScopeIntent
	var err error
	switch action {
	case ActionUserDisable, ActionUserDelete:
		if !adminapi.ValidUsername(in.User) {
			return ScopeIntent{}, adminapi.Impact{}, transaction.ErrInvalid
		}
		err = s.db.QueryRowContext(ctx, "SELECT storage_key FROM namespaces WHERE username=?", in.User).Scan(&scope.Key)
		if errors.Is(err, sql.ErrNoRows) && action == ActionUserDelete {
			return ScopeIntent{}, impact, nil
		}
		if err == nil {
			scope.Owner, scope.Action = in.User, action
			args := []any{in.User, scope.Key, scope.Key}
			args = append(args, stateArgs()...)
			args = append(args, scope.Key)
			err = s.db.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM repositories WHERE owner=?),
				(SELECT count(*) FROM commits WHERE storage_key=? AND retained=1),
				(SELECT count(*) FROM sessions WHERE storage_key=? AND state IN (`+inList(len(activeSessionStates))+`)),
				(SELECT count(*) FROM leases WHERE storage_key=?)`, args...).
				Scan(&impact.Repositories, &impact.Snapshots, &impact.Sessions, &impact.Leases)
		}
	case ActionRepoDelete:
		if !adminapi.ValidUsername(in.User) || !repository.ValidName(in.Repo) {
			return ScopeIntent{}, adminapi.Impact{}, transaction.ErrInvalid
		}
		err = s.db.QueryRowContext(ctx, `SELECT r.id, n.storage_key FROM repositories r JOIN namespaces n ON n.username = r.owner
			WHERE r.owner=? AND r.name=?`, in.User, in.Repo).Scan(&scope.RepoID, &scope.Key)
		if errors.Is(err, sql.ErrNoRows) {
			return ScopeIntent{}, impact, nil
		}
		if err == nil {
			scope.Owner, scope.Action = in.User, action
			impact.Repositories = 1
			args := []any{scope.RepoID, scope.Key, scope.RepoID}
			args = append(args, stateArgs()...)
			args = append(args, scope.Key, scope.RepoID)
			err = s.db.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM commits WHERE repo_id=? AND retained=1),
				(SELECT count(*) FROM sessions WHERE storage_key=? AND repo_id=? AND state IN (`+inList(len(activeSessionStates))+`)),
				(SELECT count(*) FROM leases l JOIN sessions s ON s.id = l.session WHERE s.storage_key=? AND s.repo_id=?)`, args...).
				Scan(&impact.Snapshots, &impact.Sessions, &impact.Leases)
		}
	case ActionTxAbort:
		if !validHex(in.Session, 32) {
			return ScopeIntent{}, adminapi.Impact{}, transaction.ErrInvalid
		}
		var owner, state sql.NullString
		err = s.db.QueryRowContext(ctx, `SELECT s.storage_key, s.repo_id, n.username, s.state FROM sessions s JOIN namespaces n USING(storage_key)
			WHERE s.id=?`, in.Session).Scan(&scope.Key, &scope.RepoID, &owner, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return ScopeIntent{}, impact, nil
		}
		if err == nil {
			// A session under a detached namespace belongs to the pending
			// delete of its account, which aborts it.
			if !owner.Valid {
				return ScopeIntent{}, adminapi.Impact{}, transaction.ErrNotFound
			}
			scope.SID, scope.Owner, scope.Action = in.Session, owner.String, action
			impact.User = scope.Owner
			err = s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT name FROM repositories WHERE id=? AND owner=?), ''),
				(SELECT count(*) FROM leases WHERE session=?)`, scope.RepoID, scope.Owner, scope.SID).Scan(&impact.Repo, &impact.Leases)
			if err == nil && !slices.Contains(activeSessionStates, state.String) {
				return ScopeIntent{}, impact, nil
			}
			impact.Sessions = 1
		}
	default:
		return ScopeIntent{}, adminapi.Impact{}, transaction.ErrInvalid
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ScopeIntent{}, adminapi.Impact{}, transaction.ErrNotFound
	}
	if err != nil {
		return ScopeIntent{}, adminapi.Impact{}, err
	}
	return scope, impact, nil
}

// FenceLifecycle durably records the scope in one write transaction, after
// proving inside it that the captured namespace is still bound to the
// captured account and that a captured repository or session still stands
// under that key; a public token, when given, must be a live repo:write grant
// of the account in the same transaction. A user scope is disabled and its
// tokens revoked at once, so no new remote work is admitted while in-flight
// writers drain; nothing is released here. The same scope with the same
// action may be fenced again. Any other pending intent that overlaps the
// scope, the account above it or a repository or session beside it, is a
// conflict: a cleanup that has not finished cannot be widened or narrowed by
// a different retry, and a stored intent is never overwritten.
func (s *Store) FenceLifecycle(ctx context.Context, scope ScopeIntent, tokenID string) error {
	if !scope.valid() {
		return transaction.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	if err := revalidateScope(ctx, tx, scope); err != nil {
		return err
	}
	if tokenID != "" {
		if err := authorizeWrite(ctx, tx, tokenID, scope.Owner, time.Now()); err != nil {
			return err
		}
	}
	if err := refuseOverlap(ctx, tx, scope); err != nil {
		return err
	}
	if scope.Action == ActionUserDisable || scope.Action == ActionUserDelete {
		for _, q := range []string{
			"UPDATE users SET status='disabled' WHERE username=?",
			"UPDATE tokens SET revoked=1 WHERE username=? AND revoked=0",
		} {
			if _, err := tx.ExecContext(ctx, q, scope.Owner); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_intents(storage_key,owner,repo_id,session_id,action) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`,
		scope.Key, scope.Owner, scope.RepoID, scope.SID, scope.Action); err != nil {
		return err
	}
	return reserveBusy(tx.Commit())
}

// lifecycleOverlap names the stored intents of a namespace whose scope meets
// the scope asked for: an empty repository or session on either side means
// "any", so the account meets every narrower scope and a repository meets
// its sessions.
const lifecycleOverlap = `SELECT repo_id, session_id, action FROM lifecycle_intents
	WHERE storage_key=? AND (repo_id='' OR ?='' OR repo_id=?) AND (session_id='' OR ?='' OR session_id=?)`

// refuseOverlap refuses a scope that meets a stored intent other than its own
// identical row. Rows are read one at a time and the first offender ends the
// scan, so memory does not depend on how many intents are pending.
func refuseOverlap(ctx context.Context, tx *sql.Tx, scope ScopeIntent) error {
	rows, err := tx.QueryContext(ctx, lifecycleOverlap, scope.Key, scope.RepoID, scope.RepoID, scope.SID, scope.SID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo, sid, action string
		if err := rows.Scan(&repo, &sid, &action); err != nil {
			return err
		}
		if repo != scope.RepoID || sid != scope.SID || action != scope.Action {
			return reserveConflict("scope overlaps a pending "+action+" intent", map[string]any{"action": action, "repo_id": repo, "session_id": sid})
		}
	}
	return rows.Err()
}

// revalidateScope requires the captured scope to stand as captured, inside the
// caller's write transaction: the namespace key is still bound to the account,
// and a narrower scope's repository or session is still recorded under that
// key. A recreated account has another key, so a stale intent never matches.
func revalidateScope(ctx context.Context, q rowQuerier, scope ScopeIntent) error {
	bound, err := namespaceBound(ctx, q, scope)
	if err != nil {
		return err
	}
	if !bound {
		return transaction.ErrNotFound
	}
	var one int
	switch scope.Action {
	case ActionRepoDelete:
		err = q.QueryRowContext(ctx, "SELECT 1 FROM repositories WHERE id=? AND owner=?", scope.RepoID, scope.Owner).Scan(&one)
	case ActionTxAbort:
		err = q.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id=? AND storage_key=? AND repo_id=?", scope.SID, scope.Key, scope.RepoID).Scan(&one)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.ErrNotFound
	}
	return err
}

// namespaceBound reports whether the scope's key is still the lifetime
// namespace of the scope's account. A key bound to another account cannot
// arise and is refused.
func namespaceBound(ctx context.Context, q rowQuerier, scope ScopeIntent) (bool, error) {
	var bound sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT username FROM namespaces WHERE storage_key=?", scope.Key).Scan(&bound); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, transaction.ErrNotFound
		}
		return false, err
	}
	if bound.Valid && bound.String != scope.Owner {
		return false, transaction.ErrConflict
	}
	return bound.Valid, nil
}

// FinishLifecycle completes the durable intent that matches scope exactly and
// removes it, in one write transaction; nothing changes unless it is found.
// Every unfinished session of the scope is aborted and the staging and leases
// of its sessions removed through SQL alone, without looking the owner up, so
// the release also works under a disabled account; a committed result stays.
// tx.abort touches one session and user.disable only releases in-flight
// work. repo.delete drops the snapshot references of the repository, marks
// its commit records not retained and removes the repository row. user.delete
// does the same for every repository of the account, then removes its tokens,
// ledger and account and detaches the namespace. The inventory and the stored
// bytes are never touched. A scope whose account is already gone has nothing
// left to do and its intent is cleared.
func (s *Store) FinishLifecycle(ctx context.Context, scope ScopeIntent) error {
	if !scope.valid() {
		return transaction.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	var owner, stored string
	err = tx.QueryRowContext(ctx, "SELECT owner, action FROM lifecycle_intents WHERE storage_key=? AND repo_id=? AND session_id=?", scope.Key, scope.RepoID, scope.SID).Scan(&owner, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.ErrNotFound
	}
	if err != nil {
		return err
	}
	if stored != scope.Action || owner != scope.Owner {
		return transaction.ErrConflict
	}
	var where string
	var args []any
	switch scope.Action {
	case ActionTxAbort:
		where, args = "id=? AND storage_key=? AND repo_id=?", []any{scope.SID, scope.Key, scope.RepoID}
	case ActionRepoDelete:
		where, args = "storage_key=? AND repo_id=?", []any{scope.Key, scope.RepoID}
	default:
		where, args = "storage_key=?", []any{scope.Key}
	}
	if err := abortScope(ctx, tx, where, args); err != nil {
		return err
	}
	bound := false
	switch scope.Action {
	case ActionRepoDelete:
		for _, q := range []string{
			"DELETE FROM snapshot_objects WHERE repo_id=?",
			"UPDATE commits SET retained=0 WHERE repo_id=? AND retained=1",
		} {
			if _, err := tx.ExecContext(ctx, q, scope.RepoID); err != nil {
				return err
			}
		}
	case ActionUserDelete:
		if bound, err = namespaceBound(ctx, tx, scope); err != nil {
			return err
		}
		if bound {
			for _, q := range []string{
				"DELETE FROM snapshot_objects WHERE repo_id IN (SELECT id FROM repositories WHERE owner=?)",
				"UPDATE commits SET retained=0 WHERE repo_id IN (SELECT id FROM repositories WHERE owner=?) AND retained=1",
			} {
				if _, err := tx.ExecContext(ctx, q, scope.Owner); err != nil {
					return err
				}
			}
		}
	}
	if scope.Action == ActionRepoDelete {
		if _, err := tx.ExecContext(ctx, "DELETE FROM repositories WHERE id=? AND owner=?", scope.RepoID, scope.Owner); err != nil {
			return err
		}
	}
	if bound {
		if _, err := tx.ExecContext(ctx, "DELETE FROM repositories WHERE owner=?", scope.Owner); err != nil {
			return err
		}
	}
	if err := refreshQuota(ctx, tx, scope.Key); err != nil {
		return err
	}
	if bound {
		for _, q := range []string{
			"DELETE FROM tokens WHERE username=?",
			"DELETE FROM quota_usage WHERE username=?",
			"DELETE FROM users WHERE username=?",
		} {
			if _, err := tx.ExecContext(ctx, q, scope.Owner); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE namespaces SET username=NULL WHERE storage_key=?", scope.Key); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM lifecycle_intents WHERE storage_key=? AND repo_id=? AND session_id=?", scope.Key, scope.RepoID, scope.SID); err != nil {
		return err
	}
	return reserveBusy(tx.Commit())
}

// abortScope marks every unfinished session matching where as ABORTED and
// removes the staging and leases of every session matching where, in SQL, so
// memory stays bounded however many sessions the scope holds. A session in a
// final state keeps its stored result.
func abortScope(ctx context.Context, tx *sql.Tx, where string, args []any) error {
	res, err := tx.ExecContext(ctx, "UPDATE sessions SET state=? WHERE state IN ("+inList(len(activeSessionStates))+") AND "+where, append([]any{sessionAborted}, append(stateArgs(), args...)...)...)
	if err != nil {
		return err
	}
	if _, err := res.RowsAffected(); err != nil {
		return err
	}
	for _, q := range []string{
		"DELETE FROM staged_edges WHERE session IN (SELECT id FROM sessions WHERE " + where + ")",
		"DELETE FROM staged_objects WHERE session IN (SELECT id FROM sessions WHERE " + where + ")",
		"DELETE FROM manifest_parts WHERE session IN (SELECT id FROM sessions WHERE " + where + ")",
		"DELETE FROM leases WHERE session IN (SELECT id FROM sessions WHERE " + where + ")",
	} {
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

// PendingLifecycle lists every outstanding intent in storage order, as it was
// captured: recovery finishes each one before the listeners open.
func (s *Store) PendingLifecycle(ctx context.Context) ([]ScopeIntent, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT storage_key, owner, repo_id, session_id, action FROM lifecycle_intents ORDER BY storage_key, repo_id, session_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScopeIntent{}
	for rows.Next() {
		var scope ScopeIntent
		if err := rows.Scan(&scope.Key, &scope.Owner, &scope.RepoID, &scope.SID, &scope.Action); err != nil {
			return nil, err
		}
		out = append(out, scope)
	}
	return out, rows.Err()
}

// EnableUser returns a disabled account to active. While a user-wide intent of
// the account is outstanding the call conflicts, so cleanup never races a
// reopened account. Tokens stay as they are: a grant revoked by a fence is
// never restored. An unknown account is not found and enabling an active
// account changes nothing.
func (s *Store) EnableUser(ctx context.Context, name string) error {
	if !adminapi.ValidUsername(name) {
		return transaction.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return reserveBusy(err)
	}
	defer tx.Rollback()
	var one int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM lifecycle_intents WHERE owner=? AND repo_id='' AND session_id='' LIMIT 1", name).Scan(&one)
	if err == nil {
		return reserveConflict("account has a pending user-wide intent", nil)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE users SET status='active' WHERE username=?", name)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return transaction.ErrNotFound
	}
	return reserveBusy(tx.Commit())
}
