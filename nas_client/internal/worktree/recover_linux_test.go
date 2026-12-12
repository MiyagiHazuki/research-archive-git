//go:build linux && cgo

package worktree_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"rag.local/client/internal/worktree"
	"rag.local/nas/pkg/objectfmt"
)

func readyTree(t *testing.T) *worktree.Checkout {
	t.Helper()
	c := newTree(t, true)
	check(t, c.Put(context.Background(), "new", objectfmt.FileData{Mode: 0600}, nil))
	check(t, c.Put(context.Background(), ".", objectfmt.TreeData{Mode: 0700}, nil))
	return restart(t, c)
}

func verifyPrior(path string) error {
	b, err := os.ReadFile(filepath.Join(path, "prior"))
	if err != nil || string(b) != "old" {
		return worktree.ErrChanged
	}
	return nil
}

func TestCheckoutInterruptedRenames(t *testing.T) {
	for _, crash := range []string{"prepared", "backed up", "installed"} {
		t.Run(crash, func(t *testing.T) {
			c := readyTree(t)
			if crash != "prepared" {
				check(t, os.Rename(c.Root, c.Backup))
				if crash == "installed" {
					check(t, os.Rename(c.Stage, c.Root))
				}
				if err := c.Discard(c.Root, checkoutKey); err == nil {
					t.Fatal("Discard accepted a switch in progress")
				}
				check(t, verifyPrior(c.Backup))
			}
			c = restart(t, c)
			check(t, c.Publish(c.Root, checkoutKey, verifyPrior))
			check(t, verifyPrior(c.Backup))
			expectFile(t, filepath.Join(c.Root, "new"), "")
			check(t, restart(t, c).Publish(c.Root, checkoutKey, verifyPrior))
			if err := c.Discard(c.Root, checkoutKey); err == nil {
				t.Fatal("Discard accepted a published tree")
			}
			check(t, c.Cleanup(c.Root, checkoutKey, verifyPrior))
			check(t, restart(t, c).Cleanup(c.Root, checkoutKey, verifyPrior))
			if _, err := os.Lstat(c.Backup); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("backup survived: %v", err)
			}
			expectFile(t, filepath.Join(c.Root, "new"), "")
		})
	}
}

func TestCheckoutCleanupReadOnlyTreeAndHardlinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	check(t, os.Mkdir(root, 0700))
	prior := filepath.Join(root, "prior")
	check(t, os.WriteFile(prior, []byte("old"), 0400))
	readonly := filepath.Join(root, "readonly")
	check(t, os.Mkdir(readonly, 0700))
	check(t, os.Link(prior, filepath.Join(readonly, "alias")))
	check(t, os.Chmod(readonly, 0500))
	external := filepath.Join(base, "external")
	check(t, os.Link(prior, external))
	if os.Geteuid() != 0 {
		check(t, os.Chmod(root, 0500))
		err := worktree.Preflight(root, true)
		check(t, os.Chmod(root, 0700))
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("old root cannot be moved into private backup: %v", err)
		}
		check(t, verifyPrior(root))
	}
	c, err := worktree.NewCheckout(root, checkoutKey, true)
	check(t, err)
	check(t, c.Put(context.Background(), ".", objectfmt.TreeData{Mode: 0700}, nil))
	check(t, c.Publish(root, checkoutKey, verifyPrior))
	check(t, c.Cleanup(root, checkoutKey, verifyPrior))
	expectFile(t, external, "old")
}

func TestCheckoutDiscardBeforeAndAfterPublication(t *testing.T) {
	c := readyTree(t)
	check(t, c.Discard(c.Root, checkoutKey))
	check(t, restart(t, c).Discard(c.Root, checkoutKey))
	check(t, verifyPrior(c.Root))
	c = readyTree(t)
	check(t, os.Rename(c.Root, c.Root+"-moved"))
	if c.Discard(c.Root, checkoutKey) == nil {
		t.Fatal("discard with missing old root")
	}
	check(t, os.Rename(c.Root+"-moved", c.Backup))
	if c.Discard(c.Root, checkoutKey) == nil {
		t.Fatal("discard with old at backup")
	}
	check(t, c.Publish(c.Root, checkoutKey, verifyPrior))
	check(t, c.Cleanup(c.Root, checkoutKey, verifyPrior))
	if c.Discard(c.Root, checkoutKey) == nil {
		t.Fatal("discard after successful cleanup")
	}
}

func TestCheckoutCloneNeverReplaces(t *testing.T) {
	c := newTree(t, false)
	check(t, os.Mkdir(c.Root, 0700))
	if err := c.Publish(c.Root, checkoutKey, nil); !errors.Is(err, worktree.ErrDestination) {
		t.Fatalf("overwrote empty destination: %v", err)
	}
	check(t, os.Remove(c.Root))
	check(t, c.Publish(c.Root, checkoutKey, nil)) // headless clone, no Put
	check(t, c.Cleanup(c.Root, checkoutKey, nil))
	entries, err := os.ReadDir(c.Root)
	check(t, err)
	if len(entries) != 0 {
		t.Fatalf("headless clone contains %v", entries)
	}
}

func TestCheckoutRejectsTamperedRecordAndUnknownData(t *testing.T) {
	c := readyTree(t)
	for _, mutate := range []func(*worktree.Checkout){
		func(s *worktree.Checkout) { s.Stage = s.Root },
		func(s *worktree.Checkout) { s.Backup = s.Stage },
		func(s *worktree.Checkout) { s.Key = "wrong" },
		func(s *worktree.Checkout) { s.Root += "/." },
		func(s *worktree.Checkout) { s.StageID = s.OldID },
	} {
		broken := *c
		mutate(&broken)
		if broken.Validate(c.Root, checkoutKey) == nil || broken.Discard(c.Root, checkoutKey) == nil ||
			broken.Publish(c.Root, checkoutKey, verifyPrior) == nil || broken.Cleanup(c.Root, checkoutKey, verifyPrior) == nil {
			t.Fatalf("accepted invalid journal: %+v", broken)
		}
	}
	check(t, os.WriteFile(filepath.Join(c.Stage, "unknown"), []byte("keep"), 0600))
	if c.Publish(c.Root, checkoutKey, verifyPrior) == nil || c.Discard(c.Root, checkoutKey) == nil {
		t.Fatal("accepted modified stage")
	}
	expectFile(t, filepath.Join(c.Stage, "unknown"), "keep")
	check(t, verifyPrior(c.Root))
	partial := newTree(t, false)
	check(t, os.WriteFile(filepath.Join(partial.Stage, "unknown"), []byte("keep"), 0600))
	if partial.Discard(partial.Root, checkoutKey) == nil {
		t.Fatal("removed unrecognized content during build")
	}
	expectFile(t, filepath.Join(partial.Stage, "unknown"), "keep")
}

func TestCheckoutDetectsSwapDuringVerification(t *testing.T) {
	for _, slot := range []string{"root", "stage", "backup"} {
		t.Run(slot, func(t *testing.T) {
			c := readyTree(t)
			path := c.Root
			if slot == "stage" {
				path = c.Stage
			}
			if slot == "backup" {
				check(t, c.Publish(c.Root, checkoutKey, verifyPrior))
				path = c.Backup
			}
			verify := func(old string) error {
				check(t, verifyPrior(old))
				check(t, os.Rename(path, path+"-moved"))
				check(t, os.Mkdir(path, 0700))
				check(t, os.WriteFile(filepath.Join(path, "unknown"), []byte("keep"), 0600))
				return nil
			}
			var err error
			if slot == "backup" {
				err = c.Cleanup(c.Root, checkoutKey, verify)
			} else {
				err = c.Publish(c.Root, checkoutKey, verify)
			}
			if err == nil {
				t.Fatal("accepted replacement during verification")
			}
			expectFile(t, filepath.Join(path, "unknown"), "keep")
			if slot == "stage" {
				check(t, verifyPrior(c.Root))
			} else {
				check(t, verifyPrior(path+"-moved"))
			}
		})
	}
}

func TestCheckoutRefusesDirtyAndConflictingBackup(t *testing.T) {
	c := readyTree(t)
	dirty := errors.New("old tree dirty")
	if err := c.Publish(c.Root, checkoutKey, func(string) error { return dirty }); !errors.Is(err, dirty) {
		t.Fatalf("ignored verification: %v", err)
	}
	check(t, verifyPrior(c.Root))
	check(t, os.Rename(c.Root, c.Backup))
	check(t, os.Mkdir(c.Root, 0700))
	check(t, os.WriteFile(filepath.Join(c.Root, "unknown"), []byte("keep"), 0600))
	if c.Publish(c.Root, checkoutKey, verifyPrior) == nil || c.Discard(c.Root, checkoutKey) == nil {
		t.Fatal("accepted unknown destination during switch")
	}
	expectFile(t, filepath.Join(c.Root, "unknown"), "keep")
	check(t, verifyPrior(c.Backup))
	expectFile(t, filepath.Join(c.Stage, "new"), "")
	c = readyTree(t)
	check(t, c.Publish(c.Root, checkoutKey, verifyPrior))
	if err := c.Cleanup(c.Root, checkoutKey, func(string) error { return dirty }); !errors.Is(err, dirty) {
		t.Fatalf("ignored old verification: %v", err)
	}
	check(t, os.WriteFile(filepath.Join(c.Backup, "unknown"), []byte("keep"), 0600))
	if c.Cleanup(c.Root, checkoutKey, verifyPrior) == nil {
		t.Fatal("deleted newly added data")
	}
	expectFile(t, filepath.Join(c.Backup, "unknown"), "keep")
	check(t, verifyPrior(c.Backup))
}
