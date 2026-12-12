package snapshot_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"testing"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/snapshot"
	"rag.local/nas/pkg/objectfmt"
)

type source struct {
	objects []protocol.Descriptor
	parts   [][]byte
	saveErr error
}

func (s *source) Each(ctx context.Context, emit func(protocol.Descriptor) error) error {
	for _, d := range s.objects {
		if err := emit(d); err != nil {
			return err
		}
	}
	return nil
}

func (s *source) SavePart(ctx context.Context, part int, b []byte) error {
	if part != len(s.parts) {
		return errors.New("nonsequential part number")
	}
	if s.saveErr != nil {
		return s.saveErr
	}
	s.parts = append(s.parts, b)
	return nil
}

func caps() protocol.Capabilities {
	return protocol.Capabilities{
		MaxManifestPartBytes: 8 << 20, MaxManifestDescriptors: 8192, MaxManifestParts: 4096,
		MaxMetadataObjectBytes: 4 << 20, MaxBlockBytes: 4 << 20,
		MaxSnapshotObjects: 1 << 20, MaxStagedBytes: 256 << 20,
	}
}

func structured(t *testing.T, obj objectfmt.Object) protocol.Descriptor {
	t.Helper()
	payload, err := obj.Encode()
	if err != nil {
		t.Fatal(err)
	}
	id, err := obj.ID()
	if err != nil {
		t.Fatal(err)
	}
	return protocol.Descriptor{Kind: obj.Kind(), ID: id, Size: int64(len(payload)), Payload: payload}
}

func emptySnapshot(t *testing.T) []protocol.Descriptor {
	t.Helper()
	tree := structured(t, objectfmt.TreeData{Mode: 0700, Mtime: 1})
	parent := objectfmt.ID(bytes.Repeat([]byte{'p'}, 32))
	commit, err := snapshot.Commit(tree.ID, &parent, "alice", "", 42)
	if err != nil {
		t.Fatal(err)
	}
	return []protocol.Descriptor{tree, commit}
}

func TestManifestExactBytesAndSeal(t *testing.T) {
	objects := emptySnapshot(t)
	limits := caps()
	limits.MaxSnapshotObjects = 2 // parent remains solely in the Commit payload
	limits.MaxStagedBytes = 112
	limits.MaxMetadataObjectBytes = 94
	limits.MaxManifestPartBytes = 235
	limits.MaxManifestParts = 2
	s := &source{objects: objects}
	seal, err := snapshot.Manifest(context.Background(), s, limits)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`[{"id":"5d1aa0cf8c73574601d1d99ba4cc7e9bb0cf8dcb1248fab87759048d2675694d","kind":3,"size":18,"payload":"AcAAAAAAAAAAAQAAAAAAAAAA"}]`,
		`[{"id":"d9a6ddb5bbdff8b80024981740cde116b5e1be64e4138f53f4e1985df0b8857e","kind":4,"size":94,"payload":"AXBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwXRqgz4xzV0YB0dmbpMx+m7DPjcsSSPq4d1kEjSZ1aU0AAAAAAAAABWFsaWNlAAAAAAAAACoAAAAAAAAAAA=="}]`,
	}
	if seal.Parts != len(want) || len(s.parts) != len(want) || seal.ManifestHash != "c51fa2ef6531c71bc41bd3b2df06f00d4ac52e11a7f91c6dedcd7ad177b3266d" {
		t.Fatalf("seal: %+v, saved %d", seal, len(s.parts))
	}
	for i, part := range s.parts {
		if string(part) != want[i] {
			t.Errorf("part %d: %s", i, part)
		}
	}
	for name, lower := range map[string]func(*protocol.Capabilities){
		"units":  func(c *protocol.Capabilities) { c.MaxSnapshotObjects-- },
		"staged": func(c *protocol.Capabilities) { c.MaxStagedBytes-- },
		"object": func(c *protocol.Capabilities) { c.MaxMetadataObjectBytes-- },
		"json":   func(c *protocol.Capabilities) { c.MaxManifestPartBytes-- },
		"parts":  func(c *protocol.Capabilities) { c.MaxManifestParts-- },
		"zero":   func(c *protocol.Capabilities) { c.MaxManifestDescriptors = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			c := limits
			lower(&c)
			seal, err := snapshot.Manifest(context.Background(), &source{objects: objects}, c)
			if !errors.Is(err, snapshot.ErrLimit) || seal != (protocol.Seal{}) {
				t.Fatalf("got %+v, %v", seal, err)
			}
		})
	}
}

func TestManifestBoundariesIncludeArrayDelimiters(t *testing.T) {
	for _, tc := range []struct{ size, count, parts int }{{365, 2, 1}, {364, 2, 2}, {365, 1, 2}} {
		c := caps()
		c.MaxManifestPartBytes, c.MaxManifestDescriptors = tc.size, tc.count
		s := &source{objects: emptySnapshot(t)}
		seal, err := snapshot.Manifest(context.Background(), s, c)
		if err != nil || seal.Parts != tc.parts {
			t.Fatalf("limits %+v: %+v, %v", tc, seal, err)
		}
		for _, part := range s.parts {
			if len(part) > tc.size || !json.Valid(part) {
				t.Fatalf("bad part %s", part)
			}
		}
	}
}

func TestManifestRepeatedReferencesAndTreeUnits(t *testing.T) {
	id, err := objectfmt.PayloadID(objectfmt.Block, []byte("ab"))
	if err != nil {
		t.Fatal(err)
	}
	block := protocol.Descriptor{Kind: objectfmt.Block, ID: id, Size: 2}
	refs := make([]objectfmt.BlockRef, 65536)
	for i := range refs {
		refs[i] = objectfmt.BlockRef{ID: id, Length: 2}
	}
	file := objectfmt.FileData{Size: int64(len(refs)) * 2, Blocks: refs}
	a := structured(t, file)
	file.Mtime++
	b := structured(t, file)
	tree := structured(t, objectfmt.TreeData{Entries: []objectfmt.TreeEntry{
		{Name: "a", Kind: objectfmt.File, ID: a.ID}, {Name: "b", Kind: objectfmt.File, ID: b.ID},
	}})
	commit := structured(t, objectfmt.CommitData{Root: tree.ID, Author: "alice"})
	objects := []protocol.Descriptor{block, a, b, tree, commit}
	c := caps()
	c.MaxSnapshotObjects = 7 // five descriptors plus two Tree entries
	c.MaxStagedBytes = int(a.Size + b.Size + tree.Size + commit.Size)
	c.MaxBlockBytes = 2
	s := &source{objects: objects}
	seal, err := snapshot.Manifest(context.Background(), s, c)
	if err != nil || seal.Parts != 2 {
		t.Fatalf("parts: %+v, %v", seal, err)
	}
	// The two files exactly exhaust the reference budget despite sharing a
	// single Block. All five descriptors would otherwise fit in one part.
	if !bytes.Contains(s.parts[0], []byte(b.ID.String())) || !bytes.Contains(s.parts[1], []byte(tree.ID.String())) {
		t.Fatal("split did not occur at 131072 references")
	}
	c.MaxSnapshotObjects--
	if _, err := snapshot.Manifest(context.Background(), &source{objects: objects}, c); !errors.Is(err, snapshot.ErrLimit) {
		t.Fatalf("tree units: %v", err)
	}
	c.MaxSnapshotObjects++
	c.MaxBlockBytes--
	if _, err := snapshot.Manifest(context.Background(), &source{objects: objects}, c); !errors.Is(err, snapshot.ErrLimit) {
		t.Fatalf("block size: %v", err)
	}
}

func TestManifestLocalDescriptorAndPartLimits(t *testing.T) {
	blocks := make([]protocol.Descriptor, 8193)
	for i := range blocks {
		var data [4]byte
		binary.BigEndian.PutUint32(data[:], uint32(i))
		id, err := objectfmt.PayloadID(objectfmt.Block, data[:])
		if err != nil {
			t.Fatal(err)
		}
		blocks[i] = protocol.Descriptor{Kind: objectfmt.Block, Size: 4, ID: id}
	}
	c := caps()
	c.MaxManifestDescriptors = 10000
	s := &source{objects: blocks}
	seal, err := snapshot.Manifest(context.Background(), s, c)
	if err != nil || seal.Parts != 2 || bytes.Count(s.parts[0], []byte(`"id"`)) != 8192 || bytes.Contains(s.parts[0], []byte("payload")) {
		t.Fatalf("descriptor limit: %+v, %v", seal, err)
	}
	c.MaxManifestDescriptors, c.MaxManifestParts = 1, 5000
	s = &source{objects: blocks[:4097]}
	if _, err := snapshot.Manifest(context.Background(), s, c); !errors.Is(err, snapshot.ErrLimit) || len(s.parts) > 4096 {
		t.Fatalf("part limit: %d, %v", len(s.parts), err)
	}
}

func TestManifestNoSealOnFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bad := emptySnapshot(t)
	bad[0].Payload[0] ^= 1
	writeErr := errors.New("part write failed")
	for _, tc := range []struct {
		ctx  context.Context
		s    *source
		want error
	}{
		{ctx, &source{objects: emptySnapshot(t)}, context.Canceled},
		{context.Background(), &source{objects: bad}, objectfmt.ErrInvalid},
		{context.Background(), &source{objects: emptySnapshot(t), saveErr: writeErr}, writeErr},
		{context.Background(), &source{}, objectfmt.ErrInvalid},
	} {
		if seal, err := snapshot.Manifest(tc.ctx, tc.s, caps()); !errors.Is(err, tc.want) || seal != (protocol.Seal{}) {
			t.Errorf("want %v, got %+v, %v", tc.want, seal, err)
		}
	}
}
