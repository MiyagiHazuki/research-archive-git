//go:build linux && cgo

package state

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func isolated(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	return base
}

func openTest(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(root)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

func refused(t *testing.T, root string, want error) {
	t.Helper()
	s, err := Open(root)
	if s != nil {
		s.Close()
		t.Fatal("unexpected workspace opened")
	}
	if !errors.Is(err, want) {
		t.Fatalf("Open error = %v, want %v", err, want)
	}
}

func TestRegistryContentionHonorsDeadline(t *testing.T) {
	base := isolated(t)
	registry := filepath.Join(base, "state", "rag", "workspaces")
	must(t, os.MkdirAll(registry, 0700))
	other, err := os.Open(registry)
	must(t, err)
	defer other.Close()
	must(t, exclusive(other))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		s, err := OpenChecked(ctx, filepath.Join(base, "target"), nil)
		if s != nil {
			s.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("registry wait: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the blocked lock ignored cancellation")
	}
}

func TestOpenCanonicalBindingAndLock(t *testing.T) {
	base := isolated(t)
	alias := filepath.Join(base, "alias")
	must(t, os.Symlink(base, alias))
	root := filepath.Join(base, "target")
	s := openTest(t, filepath.Join(alias, "target"))
	wantDir := filepath.Join(base, "state", "rag", "workspaces", fmt.Sprintf("%x", sha256.Sum256([]byte(root))))
	if s.Root != root || s.Dir != wantDir {
		t.Fatal("incorrect canonical workspace paths")
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opening an absent destination created the tree")
	}
	info, err := os.Stat(s.Dir)
	must(t, err)
	if info.Mode().Perm() != 0700 {
		t.Fatal("state directory is not private")
	}
	refused(t, root, ErrLocked)
	must(t, os.Mkdir(root, 0700))
	refused(t, filepath.Join(root, "subdir"), ErrLocked)
	ctx := context.Background()
	var record map[string]int
	if err := s.Load(ctx, &record); !errors.Is(err, ErrNotFound) {
		t.Fatalf("initial Load: %v", err)
	}
	must(t, s.Save(ctx, map[string]int{"step": 2}, false))
	must(t, s.Close())
	refused(t, filepath.Join(root, "subdir"), ErrUnsafe)
	s = openTest(t, root)
	must(t, s.Load(ctx, &record))
	if record["step"] != 2 {
		t.Fatal("lost saved record")
	}
}

func TestProcessLockThroughParentAlias(t *testing.T) {
	if os.Getenv("RAG_TEST_LOCK") == "child" {
		refused(t, filepath.Join(os.Getenv("HOME"), "nested", "target"), ErrLocked)
		return
	}
	base := isolated(t)
	inner := filepath.Join(base, "nested", "child")
	must(t, os.MkdirAll(inner, 0700))
	alias := filepath.Join(base, "alias")
	must(t, os.Symlink(inner, alias))
	s := openTest(t, alias+"/../target")
	if s.Root != filepath.Join(base, "nested", "target") {
		t.Fatal("selected a different tree after a symlink and ..")
	}
	exe, err := os.Executable()
	must(t, err)
	cmd := exec.Command(exe, "-test.run=^TestProcessLockThroughParentAlias$")
	cmd.Env = []string{"HOME=" + base, "XDG_STATE_HOME=" + filepath.Join(base, "state"), "RAG_TEST_LOCK=child"}
	must(t, cmd.Run())
}

func TestNestedParentAndIndependentRoots(t *testing.T) {
	base := isolated(t)
	outer := filepath.Join(base, "tree")
	must(t, os.Mkdir(outer, 0700))
	inner := filepath.Join(outer, "sub")
	probe := openTest(t, inner)
	refused(t, outer, ErrLocked)
	must(t, probe.Close())
	must(t, openTest(t, outer).Close()) // An unbound probe is no longer active.
	s := openTest(t, inner)
	must(t, s.Save(context.Background(), "bound", false))
	must(t, s.Close())
	refused(t, outer, ErrUnsafe)
	openTest(t, outer+"-sibling")
	openTest(t, filepath.Join(outer, "sub2"))
}

func TestRefuseUnsafeRootsAndState(t *testing.T) {
	base := isolated(t)
	root := filepath.Join(base, "target")
	must(t, os.Mkdir(root, 0700))
	alias := filepath.Join(base, "alias")
	must(t, os.Symlink(root, alias))
	file := filepath.Join(base, "file")
	must(t, os.WriteFile(file, nil, 0600))
	for _, name := range []string{"", "/", file, alias, alias + "/", filepath.Join(base, "missing", "leaf"), base} {
		refused(t, name, ErrUnsafe)
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "hidden"))
	refused(t, root, ErrUnsafe)
	t.Setenv("XDG_STATE_HOME", "relative")
	refused(t, root, ErrUnsafe)
	stateAlias := filepath.Join(base, "state-alias")
	must(t, os.Symlink(base, stateAlias))
	t.Setenv("XDG_STATE_HOME", filepath.Join(stateAlias, "inside"))
	refused(t, root, ErrUnsafe)
	if _, err := os.Lstat(filepath.Join(base, "inside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state created through a symlink")
	}
	t.Setenv("XDG_STATE_HOME", "")
	s := openTest(t, root)
	if filepath.Dir(s.Dir) != filepath.Join(base, ".local", "state", "rag", "workspaces") {
		t.Fatal("wrong fallback state directory")
	}
	must(t, s.Close())
	must(t, os.Chmod(s.Dir, 0755))
	refused(t, root, ErrUnsafe)
	must(t, os.Chmod(s.Dir, 0700))
	db := filepath.Join(s.Dir, "state.db")
	must(t, os.Link(db, filepath.Join(base, "other")))
	refused(t, root, ErrUnsafe)
}

func TestRejectSubstitutedDatabaseAndSidecars(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		t.Run("state.db"+suffix, func(t *testing.T) {
			base := isolated(t)
			root := filepath.Join(base, "tree")
			s := openTest(t, root)
			must(t, s.Close())
			name := filepath.Join(s.Dir, "state.db"+suffix)
			if suffix == "" {
				must(t, os.Remove(name))
			}
			must(t, os.Symlink(filepath.Join(base, "outside"), name))
			refused(t, root, ErrUnsafe)
		})
	}
}

func TestPinnedSQLiteDirectory(t *testing.T) {
	base := isolated(t)
	ctx := context.Background()
	s := openTest(t, filepath.Join(base, "tree"))
	// Force subsequent calls through a fresh sqlite3_open_v2. A VFS which
	// resolves the fd to a path would follow the replacement DB symlink.
	s.db.SetMaxIdleConns(0)
	moved := filepath.Join(base, "moved")
	outside := filepath.Join(base, "outside")
	must(t, os.Mkdir(outside, 0700))
	must(t, os.Rename(s.Dir, moved))
	must(t, os.Symlink(outside, s.Dir))
	must(t, s.Save(ctx, "pinned", false))
	entries, err := os.ReadDir(outside)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("SQLite followed substituted directory")
	}
	db := filepath.Join(moved, "state.db")
	other := filepath.Join(outside, "state.db")
	must(t, os.Rename(db, other))
	must(t, os.Symlink(other, db))
	if err := s.Save(ctx, "redirected", false); err == nil {
		t.Fatal("SQLite followed substituted database")
	}
	must(t, os.Remove(db))
	must(t, os.Rename(other, db))
	var record string
	must(t, s.Load(ctx, &record))
	if record != "pinned" {
		t.Fatal("substitution changed the saved record")
	}
}

func TestBindingCheckedOnReopen(t *testing.T) {
	base := isolated(t)
	root := filepath.Join(base, "tree")
	s := openTest(t, root)
	_, err := s.db.Exec("UPDATE workspace SET root = ?", root+"-other")
	must(t, err)
	must(t, s.Close())
	refused(t, root, ErrUnsafe)
	refused(t, filepath.Join(base, "sibling"), ErrUnsafe)
}
