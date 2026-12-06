package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/mattn/go-sqlite3"
	"rag.local/nas/internal/repository"
	"rag.local/nas/pkg/adminapi"
)

const repoColumns = "r.id, r.name, r.owner, r.head"

// Every repository read joins the owner as an active account, so the database
// itself withholds repositories from an unknown or disabled owner.
const activeOwnerJoin = " FROM repositories r JOIN users u ON u.username = r.owner AND u.status = 'active'"

var errLedgerMissing = errors.New("active account has no quota ledger row")

func scanRepo(row interface{ Scan(...any) error }) (repository.Repo, error) {
	var r repository.Repo
	err := row.Scan(&r.ID, &r.Name, &r.Owner, &r.Head)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.Repo{}, repository.ErrNotFound
	}
	return r, err
}

// requireOwner reports an account that is missing or not active.
func (s *Store) requireOwner(ctx context.Context, owner string) error {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM users WHERE username=? AND status='active'", owner).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return repository.ErrNotFound
	}
	return err
}

// CreateRepo inserts an empty repository under an active owner. The owner and
// name checks are one statement: a taken name is skipped, an owner who is not
// an active account inserts nothing. A random identifier that collides with an
// existing one is drawn again.
func (s *Store) CreateRepo(ctx context.Context, owner, name string) (repository.Repo, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidName(name) {
		return repository.Repo{}, repository.ErrInvalid
	}
	const insert = `INSERT INTO repositories(id, owner, name, head)
		SELECT ?, username, ?, NULL FROM users WHERE username=? AND status='active'
		ON CONFLICT(owner, name) DO NOTHING`
	for attempt := 0; attempt < 3; attempt++ {
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return repository.Repo{}, err
		}
		id := hex.EncodeToString(raw[:])
		res, err := s.db.ExecContext(ctx, insert, id, name, owner)
		var conflict sqlite3.Error
		if errors.As(err, &conflict) && conflict.ExtendedCode == sqlite3.ErrConstraintPrimaryKey {
			continue
		}
		if err != nil {
			return repository.Repo{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return repository.Repo{}, err
		}
		if n == 0 {
			if err := s.requireOwner(ctx, owner); err != nil {
				return repository.Repo{}, err
			}
			return repository.Repo{}, repository.ErrExists
		}
		return repository.Repo{ID: id, Name: name, Owner: owner}, nil
	}
	return repository.Repo{}, errors.New("repository identifier collision persisted after retries")
}

// ListRepos returns up to limit repositories of an active owner in identifier
// order, starting after the cursor. Storage admits MaxPageSize+1 rows so a
// handler can detect a following page; an unknown or inactive owner is not an
// empty list.
func (s *Store) ListRepos(ctx context.Context, owner, after string, limit int) ([]repository.Repo, error) {
	if !adminapi.ValidUsername(owner) || (after != "" && !repository.ValidID(after)) || limit < 1 || limit > repository.MaxPageSize+1 {
		return nil, repository.ErrInvalid
	}
	query := "SELECT " + repoColumns + activeOwnerJoin + " WHERE r.owner=?"
	args := []any{owner}
	if after != "" {
		query += " AND r.id > ?"
		args = append(args, after)
	}
	query += " ORDER BY r.id LIMIT ?"
	rows, err := s.db.QueryContext(ctx, query, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []repository.Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		if err := s.requireOwner(ctx, owner); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// GetRepo returns one repository of an active owner. Another owner's
// identifier is indistinguishable from an unknown one.
func (s *Store) GetRepo(ctx context.Context, owner, id string) (repository.Repo, error) {
	if !adminapi.ValidUsername(owner) || !repository.ValidID(id) {
		return repository.Repo{}, repository.ErrInvalid
	}
	return scanRepo(s.db.QueryRowContext(ctx, "SELECT "+repoColumns+activeOwnerJoin+" WHERE r.owner=? AND r.id=?", owner, id))
}

// UserQuota returns an active account's limits together with its ledger.
func (s *Store) UserQuota(ctx context.Context, owner string) (repository.Quota, error) {
	if !adminapi.ValidUsername(owner) {
		return repository.Quota{}, repository.ErrInvalid
	}
	const query = `SELECT u.quota_bytes, u.max_objects, q.used_bytes, q.reserved_bytes, q.used_objects, q.reserved_objects
		FROM users u JOIN quota_usage q ON q.username = u.username
		WHERE u.username=? AND u.status='active'`
	var q repository.Quota
	err := s.db.QueryRowContext(ctx, query, owner).Scan(&q.LimitBytes, &q.MaxObjects, &q.UsedBytes, &q.ReservedBytes, &q.UsedObjects, &q.ReservedObjects)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.requireOwner(ctx, owner); err != nil {
			return repository.Quota{}, err
		}
		return repository.Quota{}, errLedgerMissing
	}
	if err != nil {
		return repository.Quota{}, err
	}
	q.AvailableBytes = q.LimitBytes - q.UsedBytes - q.ReservedBytes
	return q, nil
}
