package storage

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Namespace is an immutable identifier for the lifetime of an account. Reusing
// a login name after deletion allocates a different physical storage domain.
func (s *Store) Namespace(ctx context.Context, owner string) (string, error) {
	var key string
	err := s.db.QueryRowContext(ctx, `SELECT n.storage_key FROM namespaces n JOIN users u USING(username) WHERE u.username=? AND u.status='active'`, owner).Scan(&key)
	return key, err
}

// ObjectRecord is immutable inventory: an object alone confers no right to read it.
type ObjectRecord struct {
	ID      string
	Kind    int
	Size    int64
	Payload []byte
}
type Edge struct {
	ID     string
	Kind   int
	Length *int64
}

func (s *Store) Object(ctx context.Context, key, id string) (ObjectRecord, error) {
	var r ObjectRecord
	err := s.db.QueryRowContext(ctx, `SELECT id,kind,size_bytes,payload FROM objects WHERE storage_key=? AND id=?`, key, id).Scan(&r.ID, &r.Kind, &r.Size, &r.Payload)
	return r, err
}

// insertObject is called only after canonical metadata validation, or for a
// Block after the file and its directory have been synced. A conflict must
// describe the identical immutable record. Callers own admission/lease checks.
func insertObject(ctx context.Context, tx *sql.Tx, key string, rec ObjectRecord, edges []Edge) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO objects(storage_key,id,kind,size_bytes,payload,stored_ns) VALUES(?,?,?,?,?,?) ON CONFLICT(storage_key,id) DO NOTHING`, key, rec.ID, rec.Kind, rec.Size, rec.Payload, time.Now().UnixNano())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var equal bool
		err = tx.QueryRowContext(ctx, `SELECT kind=? AND size_bytes=? AND payload IS ? FROM objects WHERE storage_key=? AND id=?`, rec.Kind, rec.Size, rec.Payload, key, rec.ID).Scan(&equal)
		if err != nil {
			return err
		}
		if !equal {
			return errors.New("inconsistent immutable object inventory")
		}
		return nil
	}
	if len(edges) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO object_edges(storage_key,source,ordinal,target,kind,expected_length) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, e := range edges {
		if _, err := stmt.ExecContext(ctx, key, rec.ID, i, e.ID, e.Kind, e.Length); err != nil {
			return err
		}
	}
	return nil
}
