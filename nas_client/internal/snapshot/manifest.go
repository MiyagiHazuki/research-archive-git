package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"rag.local/client/internal/protocol"
	"rag.local/nas/pkg/objectfmt"
)

const maxPartReferences = 131072

// Source enumerates the current snapshot's unique descriptors in stable order,
// excluding ancestor Commits. SavePart stores the exact request body for replay.
type Source interface {
	Each(context.Context, func(protocol.Descriptor) error) error
	SavePart(context.Context, int, []byte) error
}

// Manifest streams a deduplicated index into zero-based JSON parts. Discard
// partial parts on failure; a seal is returned only after the last save.
func Manifest(ctx context.Context, src Source, caps protocol.Capabilities) (protocol.Seal, error) {
	if err := ctx.Err(); err != nil {
		return protocol.Seal{}, err
	}
	caps.MaxManifestPartBytes = min(caps.MaxManifestPartBytes, 8<<20)
	caps.MaxManifestDescriptors = min(caps.MaxManifestDescriptors, 8192)
	caps.MaxManifestParts = min(caps.MaxManifestParts, 4096)
	caps.MaxSnapshotObjects = min(caps.MaxSnapshotObjects, maxSnapshotUnits)
	caps.MaxStagedBytes = min(caps.MaxStagedBytes, 256<<20)
	caps.MaxMetadataObjectBytes = min(caps.MaxMetadataObjectBytes, objectfmt.MaxPayloadBytes)
	caps.MaxBlockBytes = min(caps.MaxBlockBytes, objectfmt.MaxBlockBytes)
	if caps.MaxManifestPartBytes <= 0 || caps.MaxManifestDescriptors <= 0 || caps.MaxManifestParts <= 0 ||
		caps.MaxSnapshotObjects <= 0 || caps.MaxStagedBytes <= 0 || caps.MaxMetadataObjectBytes <= 0 || caps.MaxBlockBytes <= 0 {
		return protocol.Seal{}, fmt.Errorf("%w: nonpositive manifest bound", ErrLimit)
	}

	h := sha256.New()
	h.Write([]byte("rag-push-manifest-v1\x00"))
	var parts, count, refs, units, staged int
	body := []byte{'['}
	flush := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		body = append(body, ']')
		digest := sha256.Sum256(body)
		if err := src.SavePart(ctx, parts, body); err != nil {
			return err
		}
		h.Write(digest[:])
		parts++
		body, count, refs = []byte{'['}, 0, 0
		return ctx.Err()
	}
	err := src.Each(ctx, func(d protocol.Descriptor) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := references(d, caps)
		if err != nil {
			return err
		}
		units++
		if d.Kind == objectfmt.Tree {
			units += n
		}
		staged += len(d.Payload)
		if units > caps.MaxSnapshotObjects || staged > caps.MaxStagedBytes {
			return fmt.Errorf("%w: snapshot units or staged payload bytes", ErrLimit)
		}
		encoded, err := json.Marshal(d)
		if err != nil {
			return err
		}
		// For a nonempty part reserve a comma and closing bracket. A lone
		// descriptor must fit between two brackets without being split.
		if len(encoded)+2 > caps.MaxManifestPartBytes || n > maxPartReferences {
			return fmt.Errorf("%w: descriptor too large for one part", ErrLimit)
		}
		if count > 0 && (count == caps.MaxManifestDescriptors || refs+n > maxPartReferences ||
			len(body)+len(encoded)+2 > caps.MaxManifestPartBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		if parts == caps.MaxManifestParts {
			return fmt.Errorf("%w: too many parts", ErrLimit)
		}
		if count > 0 {
			body = append(body, ',')
		}
		body = append(body, encoded...)
		count++
		refs += n
		return nil
	})
	if err != nil {
		return protocol.Seal{}, limitError(err)
	}
	if count == 0 {
		return protocol.Seal{}, fmt.Errorf("%w: empty manifest", objectfmt.ErrInvalid)
	}
	if err := flush(); err != nil {
		return protocol.Seal{}, err
	}
	return protocol.Seal{Parts: parts, ManifestHash: hex.EncodeToString(h.Sum(nil))}, nil
}

// Validate stored structured bytes before counting their edges. A repeated
// Block reference counts each time; only the Commit's root is a dependency.
func references(d protocol.Descriptor, caps protocol.Capabilities) (int, error) {
	if !d.Kind.Valid() || d.Size <= 0 {
		return 0, objectfmt.ErrInvalid
	}
	if d.Kind == objectfmt.Block {
		if len(d.Payload) != 0 {
			return 0, objectfmt.ErrInvalid
		}
		if d.Size > int64(caps.MaxBlockBytes) {
			return 0, fmt.Errorf("%w: block size", ErrLimit)
		}
		return 0, nil
	}
	if d.Size > caps.MaxMetadataObjectBytes {
		return 0, fmt.Errorf("%w: metadata size", ErrLimit)
	}
	if int64(len(d.Payload)) != d.Size {
		return 0, objectfmt.ErrInvalid
	}
	id, err := objectfmt.PayloadID(d.Kind, d.Payload)
	if err != nil {
		return 0, err
	}
	if id != d.ID {
		return 0, fmt.Errorf("%w: descriptor digest mismatch", objectfmt.ErrInvalid)
	}
	switch d.Kind {
	case objectfmt.File:
		file, err := objectfmt.DecodeFile(d.Payload)
		return len(file.Blocks), err
	case objectfmt.Tree:
		tree, err := objectfmt.DecodeTree(d.Payload)
		return len(tree.Entries), err
	default:
		_, err := objectfmt.DecodeCommit(d.Payload)
		return 1, err
	}
}
