package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/transaction"
)

// Insert and check the owner in one statement: no orphan or inactive owner's grant.
func (s *Store) InsertToken(ctx context.Context, g auth.Grant, digest [32]byte) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO tokens(id,username,digest,scopes,expires_at)
	 SELECT ?,username,?,?,? FROM users WHERE username=? AND status='active'`, g.ID, digest[:], g.Permissions, g.ExpiresAt.UTC().Format(time.RFC3339Nano), g.Username)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return auth.ErrUserNotFound
	}
	return err
}

const grantColumns = "id, username, scopes, expires_at, revoked"

func scanGrant(row interface{ Scan(...any) error }) (auth.Grant, error) {
	var g auth.Grant
	var expiry string
	err := row.Scan(&g.ID, &g.Username, &g.Permissions, &expiry, &g.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.Grant{}, auth.ErrTokenNotFound
	}
	if err == nil {
		g.ExpiresAt, err = time.Parse(time.RFC3339Nano, expiry)
	}
	return g, err
}

func (s *Store) FindToken(ctx context.Context, digest [32]byte) (auth.Grant, error) {
	// Look up one digest and its owner using their unique indexes.
	const query = "SELECT " + grantColumns + ` FROM tokens JOIN users USING (username)
		WHERE digest=? AND users.status='active'`
	return scanGrant(s.db.QueryRowContext(ctx, query, digest[:]))
}

// AccountLanguage loads the owner's preference for a grant whose expiry and
// revocation the caller has already tested. The stored row is checked again,
// so a grant that was revoked or disabled since that test reveals nothing.
func (s *Store) AccountLanguage(ctx context.Context, g auth.Grant) (string, error) {
	var language sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT users.language FROM tokens t JOIN users USING (username)
		WHERE t.id=? AND t.username=? AND t.revoked=0 AND users.status='active'`, g.ID, g.Username).Scan(&language)
	if errors.Is(err, sql.ErrNoRows) {
		return "", auth.ErrCredential
	}
	return language.String, err
}

// AdmitRequest rechecks the grant after registration. A cleanup that failed
// after its durable fence must keep the resource closed even after the
// in-memory drain returns; a recreated account must reject its old grants.
func (s *Store) AdmitRequest(ctx context.Context, owner, id, repo, sid string) error {
	var expiry string
	var fenced bool
	err := s.db.QueryRowContext(ctx, `SELECT t.expires_at,EXISTS(
 SELECT 1 FROM lifecycle_intents i WHERE i.storage_key=n.storage_key
 AND (i.repo_id='' OR i.repo_id=?) AND (i.session_id='' OR i.session_id=?))
 FROM tokens t JOIN users u USING(username) JOIN namespaces n USING(username)
 WHERE t.id=? AND t.username=? AND t.revoked=0 AND u.status='active'`, repo, sid, id, owner).Scan(&expiry, &fenced)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrCredential
	}
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil {
		return err
	}
	if !time.Now().Before(at) {
		return auth.ErrCredential
	}
	if fenced {
		return transaction.ErrBusy
	}
	return nil
}

func (s *Store) UserTokens(ctx context.Context, name string) ([]auth.Grant, error) {
	if _, err := s.InspectUser(ctx, name); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+grantColumns+" FROM tokens WHERE username=? ORDER BY id", name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []auth.Grant{}
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, g)
	}
	return list, rows.Err()
}

// Conditional UPDATE makes repeated revocation a read of the original result.
func (s *Store) RevokeToken(ctx context.Context, id string) (auth.Grant, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return auth.Grant{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE tokens SET revoked=1 WHERE id=? AND revoked=0", id); err != nil {
		return auth.Grant{}, err
	}
	g, err := scanGrant(tx.QueryRowContext(ctx, "SELECT "+grantColumns+" FROM tokens WHERE id=?", id))
	if err != nil {
		return auth.Grant{}, err
	}
	return g, tx.Commit()
}

// SetAccountLanguage stores the grant owner's preference; empty clears it.
// The grant is checked against its stored row inside the write transaction, so
// a token that was revoked, expired, disabled or never held profile:language
// cannot change the account, whichever grant the caller presents. Only the
// stored spellings are accepted: a caller canonicalizes aliases first.
func (s *Store) SetAccountLanguage(ctx context.Context, g auth.Grant, language string) error {
	switch language {
	case "", "zh-Hant", "zh-Hans", "en":
	default:
		return auth.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var scopes int
	var expiry string
	err = tx.QueryRowContext(ctx, `SELECT t.scopes, t.expires_at FROM tokens t JOIN users u USING(username)
		WHERE t.id=? AND t.username=? AND t.revoked=0 AND u.status='active'`, g.ID, g.Username).Scan(&scopes, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrCredential
	}
	if err != nil {
		return err
	}
	// Stored timestamps vary in fractional digits and offset, so only the
	// parsed instant decides expiry.
	at, err := time.Parse(time.RFC3339Nano, expiry)
	if err != nil {
		return err
	}
	if !time.Now().Before(at) || !auth.Permits(scopes, auth.LanguageScope) {
		return auth.ErrCredential
	}
	var stored any
	if language != "" {
		stored = language
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET language=? WHERE username=?", stored, g.Username); err != nil {
		return err
	}
	return tx.Commit()
}
