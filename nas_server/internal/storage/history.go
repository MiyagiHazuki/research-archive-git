//go:build linux

package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"rag.local/nas/internal/repository"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// commitColumns lists commits in the order scanCommit reads them.
const commitColumns = "id, parent, root, author, time_ns, message, summary, retained"

// commitChain walks the permanent parent chain from a starting commit, newest
// first, up to limit steps: one page plus the record that tells a following
// page apart. Only commits recorded under the owner's namespace in the
// repository are reached, so a cursor from elsewhere yields nothing and a
// corrupted cycle ends at the bound.
const commitChain = `WITH RECURSIVE chain(id, parent, root, author, time_ns, message, summary, retained, depth) AS (
	SELECT id, parent, root, author, time_ns, message, summary, retained, 0 FROM commits WHERE repo_id=? AND storage_key=? AND id=?
	UNION ALL
	SELECT c.id, c.parent, c.root, c.author, c.time_ns, c.message, c.summary, c.retained, chain.depth+1
	FROM commits c JOIN chain ON c.id = chain.parent WHERE c.repo_id=? AND c.storage_key=? AND chain.depth < ?
) SELECT id, parent, root, author, time_ns, message, summary, retained FROM chain ORDER BY depth`

func scanCommit(row interface{ Scan(...any) error }) (transaction.CommitRecord, error) {
	var c transaction.CommitRecord
	var parent sql.NullString
	var summary string
	var retained int
	err := row.Scan(&c.ID, &parent, &c.Root, &c.Author, &c.TimeNS, &c.Message, &summary, &retained)
	if errors.Is(err, sql.ErrNoRows) {
		return c, transaction.ErrNotFound
	}
	if err != nil {
		return c, err
	}
	c.Parent, c.Summary, c.Retained = optional(parent), json.RawMessage(summary), retained == 1
	return c, nil
}

// History lists the permanent commit records of the owner's repository along
// the parent chain, newest first. The first page starts at HEAD and later
// pages at the cursor, which is the first commit of the page that follows,
// so a listing stays stable while HEAD moves on. Commit records outlive a
// deleted repository, so the repository itself must still exist whichever
// page is asked for. A pruned commit stays in its chain with retained false;
// a cursor that is not a commit of this repository is not found and an empty
// repository lists nothing.
func (s *Store) History(ctx context.Context, owner, repo, cursor string, limit int) (transaction.CommitPage, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidID(repo) || limit < 1 || limit > repository.MaxPageSize || (cursor != "" && !validObjectID(cursor)) {
		return transaction.CommitPage{}, reserveInvalid("malformed history request", nil)
	}
	key, err := ownerKey(ctx, s.db, owner)
	if err != nil {
		return transaction.CommitPage{}, err
	}
	var head sql.NullString
	err = s.db.QueryRowContext(ctx, "SELECT head FROM repositories WHERE id=? AND owner=?", repo, owner).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.CommitPage{}, refuse("not_found", transaction.ErrNotFound, "repository not found", nil)
	}
	if err != nil {
		return transaction.CommitPage{}, err
	}
	start := cursor
	if start == "" {
		if !head.Valid {
			return transaction.CommitPage{Commits: []transaction.CommitRecord{}}, nil
		}
		start = head.String
	}
	rows, err := s.db.QueryContext(ctx, commitChain, repo, key, start, repo, key, limit)
	if err != nil {
		return transaction.CommitPage{}, err
	}
	defer rows.Close()
	page := transaction.CommitPage{Commits: []transaction.CommitRecord{}}
	for rows.Next() {
		c, err := scanCommit(rows)
		if err != nil {
			return transaction.CommitPage{}, err
		}
		page.Commits = append(page.Commits, c)
	}
	if err := rows.Err(); err != nil {
		return transaction.CommitPage{}, err
	}
	if len(page.Commits) == 0 {
		return transaction.CommitPage{}, refuse("not_found", transaction.ErrNotFound, "cursor is not a commit of this repository", nil)
	}
	if len(page.Commits) > limit {
		next := page.Commits[limit].ID
		page.Next = &next
		page.Commits = page.Commits[:limit]
	}
	return page, nil
}

// Prune drops the snapshot references of commit id in the owner's repository
// and marks its permanent record not retained. The exclusive Blocks' logical
// quota is released at once; a live pull keeps its own leases on what it
// pinned and nothing is unlinked from the volume. HEAD is refused, a commit
// already pruned is returned as it stands, and the write grant is checked in
// the same transaction as the change.
func (s *Store) Prune(ctx context.Context, owner, repo, id, tokenID string) (transaction.CommitRecord, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidID(repo) || !validObjectID(id) {
		return transaction.CommitRecord{}, reserveInvalid("malformed prune request", nil)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transaction.CommitRecord{}, reserveBusy(err)
	}
	defer tx.Rollback()
	if err := authorizeWrite(ctx, tx, tokenID, owner, time.Now()); err != nil {
		return transaction.CommitRecord{}, err
	}
	key, err := ownerKey(ctx, tx, owner)
	if err != nil {
		return transaction.CommitRecord{}, err
	}
	var head sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT head FROM repositories WHERE id=? AND owner=?", repo, owner).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return transaction.CommitRecord{}, refuse("not_found", transaction.ErrNotFound, "repository not found", nil)
	}
	if err != nil {
		return transaction.CommitRecord{}, err
	}
	record, err := scanCommit(tx.QueryRowContext(ctx, "SELECT "+commitColumns+" FROM commits WHERE repo_id=? AND id=? AND storage_key=?", repo, id, key))
	if errors.Is(err, transaction.ErrNotFound) {
		return transaction.CommitRecord{}, refuse("not_found", transaction.ErrNotFound, "commit is not recorded in this repository", nil)
	}
	if err != nil {
		return transaction.CommitRecord{}, err
	}
	if head.Valid && head.String == id {
		return transaction.CommitRecord{}, refuse("conflict", transaction.ErrConflict, "HEAD cannot be pruned", nil)
	}
	if record.Retained {
		if _, err := tx.ExecContext(ctx, "DELETE FROM snapshot_objects WHERE repo_id=? AND commit_id=?", repo, id); err != nil {
			return transaction.CommitRecord{}, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE commits SET retained=0 WHERE repo_id=? AND id=?", repo, id); err != nil {
			return transaction.CommitRecord{}, err
		}
		if err := refreshQuota(ctx, tx, key); err != nil {
			return transaction.CommitRecord{}, err
		}
		record.Retained = false
	}
	return record, tx.Commit()
}
