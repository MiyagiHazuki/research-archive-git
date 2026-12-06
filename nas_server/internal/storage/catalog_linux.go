//go:build linux

package storage

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"

	"rag.local/nas/pkg/objectfmt"
)

// Catalog owns the ordering between immutable bytes and their SQLite index.
// Callers enforce session permissions and hold a lease across publication and
// reference creation. An inventory row is never itself a snapshot reference.
type Catalog struct {
	Store  *Store
	Volume *Volume
	// SyncDir, when set, is the directory sync the garbage collector and its
	// recovery settle a removal with. Only this module's acceptance tests set
	// it, to inject a failing fsync right after a real unlink; the service
	// leaves it nil for the directory's own Sync.
	SyncDir func(*os.File) error
	// During final replacement ragd keeps job and status queries available from a bounded snapshot.
	RestoreControls func(context.Context, func() error) error
}

func (c Catalog) PutBlock(ctx context.Context, key, id string, size int64, body io.Reader) error {
	if !validHex(id, 64) || !validHex(key, 32) {
		return ErrVolume
	}
	if size < 1 || size > objectfmt.MaxBlockBytes {
		return ErrBlockSize
	}
	release, err := c.Volume.beginWrite(key, id)
	if err != nil {
		return err
	}
	defer release()
	if _, err := c.Store.db.ExecContext(ctx, "INSERT INTO block_intents(storage_key,id,size_bytes) VALUES(?,?,?) ON CONFLICT(storage_key,id) DO NOTHING", key, id, size); err != nil {
		return reserveBusy(err)
	}
	if _, err := c.Volume.putBlockLocked(ctx, key, id, size, body); err != nil {
		return err
	}
	return c.Store.indexObject(ctx, key, ObjectRecord{ID: id, Kind: int(objectfmt.Block), Size: size}, nil)
}

// PrepareMetadata validates bytes before entering any SQLite transaction. Parent
// commit links are audit history, not part of a snapshot's live object closure.
func PrepareMetadata(rec ObjectRecord) ([]Edge, error) {
	if rec.Kind < int(objectfmt.File) || rec.Kind > int(objectfmt.Commit) || int64(len(rec.Payload)) != rec.Size {
		return nil, objectfmt.ErrInvalid
	}
	kind := objectfmt.Kind(rec.Kind)
	digest, err := objectfmt.PayloadID(kind, rec.Payload)
	if err != nil {
		return nil, err
	}
	if digest.String() != rec.ID {
		return nil, fmt.Errorf("%w: metadata hash mismatch", objectfmt.ErrInvalid)
	}
	switch kind {
	case objectfmt.File:
		file, err := objectfmt.DecodeFile(rec.Payload)
		if err != nil {
			return nil, err
		}
		edges := make([]Edge, len(file.Blocks))
		for i, b := range file.Blocks {
			n := b.Length
			edges[i] = Edge{b.ID.String(), int(objectfmt.Block), &n}
		}
		return edges, nil
	case objectfmt.Tree:
		tree, err := objectfmt.DecodeTree(rec.Payload)
		if err != nil {
			return nil, err
		}
		edges := make([]Edge, len(tree.Entries))
		for i, e := range tree.Entries {
			edges[i] = Edge{e.ID.String(), int(e.Kind), nil}
		}
		return edges, nil
	default:
		commit, err := objectfmt.DecodeCommit(rec.Payload)
		if err != nil {
			return nil, err
		}
		return []Edge{{ID: commit.Root.String(), Kind: int(objectfmt.Tree)}}, nil
	}
}

func (s *Store) PutMetadata(ctx context.Context, key string, rec ObjectRecord) error {
	edges, err := PrepareMetadata(rec)
	if err != nil {
		return err
	}
	return s.indexObject(ctx, key, rec, edges)
}

func (s *Store) indexObject(ctx context.Context, key string, rec ObjectRecord, edges []Edge) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertObject(ctx, tx, key, rec, edges); err != nil {
		return err
	}
	if rec.Kind == int(objectfmt.Block) {
		if _, err := tx.ExecContext(ctx, "DELETE FROM block_intents WHERE storage_key=? AND id=?", key, rec.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
