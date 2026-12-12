//go:build linux && cgo

package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rag.local/client/internal/snapshot"
	"rag.local/client/internal/state"
	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

// Reopen with the durable intent from immediately before the rename. A
// process can die at either side of the filesystem/SQLite boundary.
func TestCheckoutReplayAtPublication(t *testing.T) {
	for _, phase := range []string{"before rename", "after rename", "stage changed"} {
		t.Run(phase, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root := filepath.Join(t.TempDir(), "dest")
			ctx := context.Background()
			const origin = "https://localhost"
			co, err := Open(ctx, root, origin, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer co.Close()
			key, err := newKey()
			if err != nil {
				t.Fatal(err)
			}
			swap, err := worktree.NewCheckout(root, key, false)
			if err != nil {
				t.Fatal(err)
			}
			f := objectfmt.FileData{Mode: 0600, Mtime: 123456789}
			id, err := f.ID()
			if err != nil {
				t.Fatal(err)
			}
			tree := objectfmt.TreeData{Mode: 0700, Mtime: 123456789, Entries: []objectfmt.TreeEntry{{Kind: objectfmt.File, Name: "empty", ID: id}}}
			read := func(objectfmt.BlockRef) ([]byte, error) { return nil, errors.New("unexpected block read") }
			if err := swap.Put(ctx, "empty", f, read); err != nil {
				t.Fatal(err)
			}
			if err := swap.Put(ctx, ".", tree, read); err != nil {
				t.Fatal(err)
			}
			var rootID objectfmt.ID
			if err := co.store.Scan(ctx, func(w state.Writer) error { var err error; rootID, err = snapshot.Scan(ctx, swap.Stage, w); return err }); err != nil {
				t.Fatal(err)
			}
			commit, err := snapshot.Commit(rootID, nil, "alice", "first", 1234)
			if err != nil {
				t.Fatal(err)
			}
			op := &operation{Kind: "clone", Key: key, Target: commit.ID, Tree: rootID, Pull: &download{Phase: "publishing", Checkout: swap}}
			journal := record{Origin: origin, Owner: "alice", RepoID: strings.Repeat("f", 32), Pending: op}
			if err := co.store.Save(ctx, journal, false); err != nil {
				t.Fatal(err)
			}
			if phase == "after rename" {
				if err := swap.Publish(root, key, func(string) error { return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if err := co.Close(); err != nil {
				t.Fatal(err)
			}
			if phase == "stage changed" {
				if err := os.WriteFile(filepath.Join(swap.Stage, "empty"), []byte("not the snapshot"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			recovered, err := Open(ctx, root, origin, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			result, err := recovered.Resume(ctx)
			if phase == "stage changed" {
				if err == nil {
					t.Fatal("published modified staging contents")
				}
				if _, err := os.Lstat(root); !os.IsNotExist(err) {
					t.Fatal("unexpected destination")
				}
				return
			}
			if err != nil || result.Head == nil || *result.Head != commit.ID {
				t.Fatalf("replay %v %v", result, err)
			}
			result, err = recovered.Status(ctx)
			if err != nil || result.State != "CLEAN" {
				t.Fatalf("baseline not committed: %v %v", result, err)
			}
			if _, err := recovered.Resume(ctx); !errors.Is(err, ErrIdle) {
				t.Fatal("journal not cleared")
			}
		})
	}
}
