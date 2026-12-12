package state

import (
	"context"
	"database/sql"
	"io/fs"
	"strings"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

// Writer is valid only during the Scan callback. An empty object path
// denotes a descriptor with no local location. Path accepts "." for root.
type Writer interface {
	Put(d protocol.Descriptor, path string, offset int64) error
	Path(path string, id objectfmt.ID) error
}

type writer struct {
	ctx       context.Context
	put, path *sql.Stmt
}

// Scan adds to staging in one transaction. Return any error to discard all
// writes from this callback; previous scans survive until Reset.
func (s *Store) Scan(ctx context.Context, fn func(Writer) error) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		put, err := tx.PrepareContext(ctx, `
			INSERT INTO objects(id, kind, size, payload, path, offset) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET path = excluded.path, offset = excluded.offset
			WHERE objects.kind = 1 AND excluded.kind = 1 AND objects.path = '' AND excluded.path <> ''`)
		if err != nil {
			return err
		}
		path, err := tx.PrepareContext(ctx, `
			INSERT INTO paths(path, id) VALUES (?, ?)
			ON CONFLICT(path) DO UPDATE SET id = excluded.id`)
		if err != nil {
			return err
		}
		// Commit or rollback closes both transaction-scoped statements.
		return fn(&writer{ctx: ctx, put: put, path: path})
	})
}

func validPath(path string) bool {
	return fs.ValidPath(path) && !strings.ContainsAny(path, "\x00\\") &&
		len(path) <= objectfmt.MaxDepth*(objectfmt.MaxNameBytes+1)
}

func (w *writer) Put(d protocol.Descriptor, path string, offset int64) error {
	if path != "" && !validPath(path) {
		return ErrUnsafe
	}
	_, err := w.put.ExecContext(w.ctx, d.ID[:], d.Kind, d.Size, d.Payload, path, offset)
	return err
}

func (w *writer) Path(path string, id objectfmt.ID) error {
	if !validPath(path) {
		return ErrUnsafe
	}
	_, err := w.path.ExecContext(w.ctx, path, id[:])
	return err
}

// Each streams one snapshot of staged descriptors, in binary ID order. The
// callback may save manifest parts using a separate connection to the WAL.
func (s *Store) Each(ctx context.Context, fn func(protocol.Descriptor) error) error {
	rows, err := s.db.QueryContext(ctx, "SELECT id, kind, size, payload FROM objects ORDER BY id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d protocol.Descriptor
		var id []byte
		if err := rows.Scan(&id, &d.Kind, &d.Size, &d.Payload); err != nil {
			return err
		}
		if len(id) != len(d.ID) {
			return ErrUnsafe
		}
		copy(d.ID[:], id)
		if err := fn(d); err != nil {
			return err
		}
	}
	return rows.Err()
}

// SavePart stores the exact bytes to replay, including whitespace.
func (s *Store) SavePart(ctx context.Context, n int, b []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO parts(part, body) VALUES (?, ?)
		ON CONFLICT(part) DO UPDATE SET body = excluded.body`, n, b)
	return err
}

// Part returns a caller-owned copy of a staged manifest part.
func (s *Store) Part(ctx context.Context, n int) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, "SELECT body FROM parts WHERE part = ?", n).Scan(&b)
	return b, lookup(err)
}

// Object looks up a staged descriptor and its first recorded location.
func (s *Store) Object(ctx context.Context, id objectfmt.ID) (protocol.Descriptor, string, int64, error) {
	var d protocol.Descriptor
	var path string
	var offset int64
	err := s.db.QueryRowContext(ctx, "SELECT kind, size, payload, path, offset FROM objects WHERE id = ?", id[:]).
		Scan(&d.Kind, &d.Size, &d.Payload, &path, &offset)
	if err == nil {
		d.ID = id
	}
	return d, path, offset, lookup(err)
}

// BaseBlock returns a location hint; verify the file contents before reuse.
func (s *Store) BaseBlock(ctx context.Context, id objectfmt.ID) (string, int64, error) {
	var path string
	var offset int64
	err := s.db.QueryRowContext(ctx, "SELECT path, offset FROM base_blocks WHERE id = ?", id[:]).Scan(&path, &offset)
	return path, offset, lookup(err)
}
