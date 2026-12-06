package storage

import (
	"context"
	"database/sql"
	"errors"

	"rag.local/nas/internal/auth"
)

const userColumns = "username, quota_bytes, max_objects, status"

// userQuery reads accounts with the live count of repositories each one owns.
const userQuery = "SELECT username, quota_bytes, max_objects, status, (SELECT count(*) FROM repositories WHERE owner = users.username) FROM users"

// CreateUser stores the account and opens its quota ledger row in one
// transaction, so an account never exists without a ledger.
func (s *Store) CreateUser(ctx context.Context, u auth.User) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only name conflicts are ignored. Other constraints and I/O errors surface.
	res, err := tx.ExecContext(ctx, "INSERT INTO users ("+userColumns+") VALUES (?, ?, ?, ?) ON CONFLICT(username) DO NOTHING", u.Name, u.QuotaBytes, u.MaxObjects, u.Status)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return auth.ErrUserExists
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO quota_usage (username) VALUES (?)", u.Name); err != nil {
		return err
	}
	return tx.Commit()
}

func scanUser(row interface{ Scan(...any) error }) (auth.User, error) {
	var u auth.User
	err := row.Scan(&u.Name, &u.QuotaBytes, &u.MaxObjects, &u.Status, &u.Repositories)
	return u, err
}

func (s *Store) InspectUser(ctx context.Context, name string) (auth.User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, userQuery+" WHERE username=?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return auth.User{}, auth.ErrUserNotFound
	}
	return u, err
}

func (s *Store) ListUsers(ctx context.Context) ([]auth.User, error) {
	rows, err := s.db.QueryContext(ctx, userQuery+" ORDER BY username")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []auth.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}
