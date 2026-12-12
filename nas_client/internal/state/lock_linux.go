//go:build linux && cgo

package state

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// OpenChecked checks the canonical root before creating any state or taking
// locks. This also works for a destination that has not been created yet.
func OpenChecked(ctx context.Context, root string, check func(string) error) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := canonicalRoot(root)
	if err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(root); err != nil {
			return nil, err
		}
	}
	home, err := stateHome()
	if err != nil {
		return nil, err
	}
	state := filepath.Join(home, "rag")
	if overlaps(root, state) || !registerVFS() {
		return nil, ErrUnsafe
	}
	private, err := openPrivate(home)
	if err != nil {
		return nil, err
	}
	defer private.Close()
	registry, err := childDir(private, "workspaces", true, true)
	if err != nil {
		return nil, err
	}
	defer registry.Close()
	// Serialize just the overlap check + registration. The workspace's own
	// directory lock survives this section and is released on process death.
	if err := lockRegistry(ctx, registry); err != nil {
		return nil, err
	}
	key := workspaceKey(root)
	if err := checkOthers(ctx, registry, root, key); err != nil {
		return nil, err
	}
	s := &Store{Root: root, Dir: filepath.Join(state, "workspaces", key)}
	dir, err := childDir(registry, key, false, true)
	if errors.Is(err, syscall.ENOENT) {
		err = s.register(private, registry, key)
	} else if err == nil {
		err = s.acquire(dir, false)
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Publish a new directory only after the root and schema are durable. A
// crash before rename must not leave an unreadable entry in the registry.
func (s *Store) register(private, registry *os.File, key string) error {
	tmp, err := os.MkdirTemp(fdPath(private), ".opening-")
	if err != nil {
		return err
	}
	dir, err := childDir(private, filepath.Base(tmp), false, true)
	if err != nil {
		return err
	}
	if err := s.acquire(dir, true); err != nil {
		return err
	}
	if err := syscall.Renameat(int(private.Fd()), filepath.Base(tmp), int(registry.Fd()), key); err != nil {
		s.Close()
		return err
	}
	if err := errors.Join(registry.Sync(), private.Sync()); err != nil {
		s.Close()
		return err
	}
	return nil
}

func stateHome() (string, error) {
	home := os.Getenv("XDG_STATE_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(userHome) {
			return "", ErrUnsafe
		}
		home = strings.TrimRight(userHome, "/") + "/.local/state"
	}
	home = strings.TrimRight(home, "/")
	if !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return "", ErrUnsafe
	}
	return home, nil
}

func fdPath(f *os.File) string { return fmt.Sprintf("/proc/self/fd/%d", f.Fd()) }

func canonicalRoot(root string) (string, error) {
	root = strings.TrimRight(root, "/")
	for strings.HasSuffix(root, "/.") {
		root = strings.TrimRight(strings.TrimSuffix(root, "/."), "/")
	}
	if root == "" || strings.ContainsRune(root, 0) {
		return "", ErrUnsafe
	}
	// Let the kernel resolve parent aliases, including "alias/..". A
	// lexical Clean before opening the parent could select a different tree.
	parentPath, leaf := filepath.Split(root)
	if parentPath == "" {
		parentPath = "."
	}
	if leaf == "." || leaf == ".." {
		parentPath, leaf = root, ""
	}
	fd, err := syscall.Open(parentPath, syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", ErrUnsafe
	}
	parent := os.NewFile(uintptr(fd), "workspace parent")
	defer parent.Close()
	resolved, err := os.Readlink(fdPath(parent))
	if err != nil || !filepath.IsAbs(resolved) || resolved == "/" && leaf == "" {
		return "", ErrUnsafe
	}
	if leaf == "" {
		return resolved, nil
	}
	// Inspect the leaf via that same parent without following symlinks.
	fi, err := os.Lstat(filepath.Join(fdPath(parent), leaf))
	if err == nil && !fi.IsDir() || err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", ErrUnsafe
	}
	return filepath.Join(resolved, leaf), nil
}

func workspaceKey(root string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(root))) }

func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// Resolve each state component with openat(O_NOFOLLOW), checking the actual
// opened directory. Only root/user-owned ancestors and sticky /tmp-style
// parents may precede the private 0700 subtree.
func openPrivate(home string) (*os.File, error) {
	dir, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(home[1:], "/")
	for i, name := range append(parts, "rag") {
		next, err := childDir(dir, name, true, i == len(parts))
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

func childDir(parent *os.File, name string, create, private bool) (*os.File, error) {
	const flags = syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	pfd := int(parent.Fd())
	fd, err := syscall.Openat(pfd, name, flags, 0)
	if create && errors.Is(err, syscall.ENOENT) {
		err = syscall.Mkdirat(pfd, name, 0700)
		if err == nil {
			if err := parent.Sync(); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, syscall.EEXIST) {
			return nil, err
		}
		fd, err = syscall.Openat(pfd, name, flags, 0)
	}
	if err != nil {
		return nil, errors.Join(ErrUnsafe, err)
	}
	dir := os.NewFile(uintptr(fd), name)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		dir.Close()
		return nil, err
	}
	owned := st.Uid == uint32(os.Geteuid())
	trusted := (owned || st.Uid == 0) && (st.Mode&0022 == 0 || st.Mode&syscall.S_ISVTX != 0)
	if !trusted || private && (!owned || st.Mode&0777 != 0700) {
		dir.Close()
		return nil, ErrUnsafe
	}
	return dir, nil
}

func exclusive(dir *os.File) error {
	err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}

func (s *Store) acquire(dir *os.File, fresh bool) (err error) {
	s.lock = dir
	defer func() {
		if err != nil {
			dir.Close()
		}
	}()
	if err := exclusive(dir); err != nil {
		return err
	}
	if fresh {
		fd, err := syscall.Openat(int(s.lock.Fd()), "state.db", syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		if err := syscall.Close(fd); err != nil {
			return err
		}
	}
	db, err := database(s.lock, false)
	if err != nil {
		return err
	}
	s.db = db
	if err := s.initialize(fresh); err != nil {
		db.Close()
		return err
	}
	if err := s.lock.Sync(); err != nil {
		db.Close()
		return err
	}
	return nil
}

func database(dir *os.File, readOnly bool) (*sql.DB, error) {
	path := fdPath(dir) + "/state.db"
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		fi, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
			return nil, ErrUnsafe
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
			return nil, ErrUnsafe
		}
	}
	params := "mode=rw&_journal_mode=WAL&_synchronous=FULL"
	if readOnly {
		params = "mode=ro&_query_only=1"
	}
	// Every pooled connection uses the pinned directory and the same
	// durability settings. WAL allows Each readers to call SavePart.
	return sql.Open("sqlite3", "file:"+path+"?vfs=rag-pinned&"+params)
}

// Only the short-lived registry lock waits. Workspace locks still return
// ErrLocked immediately, and Ctrl+C or a deadline interrupts this wait.
func lockRegistry(ctx context.Context, registry *os.File) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := exclusive(registry); !errors.Is(err, ErrLocked) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func checkOthers(ctx context.Context, registry *os.File, root, key string) error {
	for {
		names, err := registry.Readdirnames(64)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if name == key {
				continue
			}
			if err := checkOverlap(ctx, registry, name, root); err != nil {
				return err
			}
		}
	}
}

func checkOverlap(ctx context.Context, registry *os.File, key, root string) error {
	dir, err := childDir(registry, key, false, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	// Take the lock before observing an unbound record: a racing Save
	// followed by Close must not turn a stale read into a new registration.
	lockErr := exclusive(dir)
	if lockErr != nil && !errors.Is(lockErr, ErrLocked) {
		return lockErr
	}
	db, err := database(dir, true)
	if err != nil {
		return err
	}
	defer db.Close()
	var other string
	var bound bool
	err = db.QueryRowContext(ctx, "SELECT root, record IS NOT NULL FROM workspace WHERE singleton = 1").Scan(&other, &bound)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || workspaceKey(other) != key {
		return ErrUnsafe
	}
	if !overlaps(root, other) {
		return nil
	}
	// An unbound status probe only reserves its path while open.
	if lockErr != nil {
		return lockErr
	}
	if bound {
		return ErrUnsafe
	}
	return nil
}
