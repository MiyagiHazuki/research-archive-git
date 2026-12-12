package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

// Files already on disk count against free space. Charge only bytes still
// needed by this operation so that a nearly finished download can resume.
func (c *Coordinator) remainingBytes(ctx context.Context, total int64) (int64, error) {
	key := c.record.Pending.Key
	err := c.store.Each(ctx, func(d protocol.Descriptor) error {
		if d.Kind != objectfmt.Block {
			return nil
		}
		n, err := c.store.Partial(ctx, key, objectfmt.BlockRef{ID: d.ID, Length: d.Size})
		if err != nil {
			return err
		}
		if n > total {
			return ErrInvalid
		}
		total -= n
		return nil
	})
	return total, err
}

// Download each unique block once even when the graph contains many paths to
// it. Never retain the manifest or a complete large file in memory.
func (c *Coordinator) downloadBlocks(ctx context.Context, p Pulls) error {
	const batchSize, downloadWorkers = 64, 2
	batch := make([]objectfmt.ID, 0, batchSize)
	fetch := func(ctx context.Context, id objectfmt.ID) error {
		d, _, _, err := c.store.Object(ctx, id)
		if err != nil {
			return err
		}
		return c.getBlock(ctx, p, d)
	}
	err := c.store.Each(ctx, func(d protocol.Descriptor) error {
		if d.Kind != objectfmt.Block {
			return nil
		}
		batch = append(batch, d.ID)
		if len(batch) < batchSize {
			return nil
		}
		err := blocks(ctx, batch, downloadWorkers, fetch)
		batch = batch[:0]
		return err
	})
	if err != nil {
		return err
	}
	return blocks(ctx, batch, downloadWorkers, fetch)
}

func (c *Coordinator) getBlock(ctx context.Context, p Pulls, d protocol.Descriptor) error {
	op := c.record.Pending
	ref := objectfmt.BlockRef{ID: d.ID, Length: d.Size}
	// Partial also checks the digest when it returns the full size.
	if n, err := c.store.Partial(ctx, op.Key, ref); err != nil || n == ref.Length {
		return err
	}
	// The previous snapshot's location is only a hint. Only verified bytes may
	// be reused, including when a local file has been edited during this pull.
	if path, off, err := c.store.BaseBlock(ctx, d.ID); err == nil {
		if b, err := worktree.ReadBlock(ctx, c.store.Root, path, off, d); err == nil {
			return c.store.AppendBlock(ctx, op.Key, ref, 0, bytes.NewReader(b))
		}
	} else if !errors.Is(err, state.ErrNotFound) {
		return err
	}
	return repeat(ctx, c.policy, func() error {
		offset, err := c.store.Partial(ctx, op.Key, ref)
		if err != nil {
			return err
		}
		if offset == ref.Length {
			return nil
		}
		body, start, err := p.Download(ctx, op.SID, ref.ID, ref.Length, offset)
		var api *protocol.APIError
		if offset > 0 && errors.As(err, &api) && api.Status == http.StatusRequestedRangeNotSatisfiable {
			// Do not append a whole 200 response to a partial file.
			if err = c.store.DropBlock(op.Key, ref.ID); err != nil {
				return err
			}
			offset = 0
			body, start, err = p.Download(ctx, op.SID, ref.ID, ref.Length, 0)
		}
		if err != nil {
			return err
		}
		defer body.Close()
		if start != offset && start != 0 {
			return ErrInvalid
		}
		err = c.store.AppendBlock(ctx, op.Key, ref, start, body)
		var network net.Error
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network) {
			return errors.Join(remote.ErrUnavailable, err)
		}
		return err
	})
}
