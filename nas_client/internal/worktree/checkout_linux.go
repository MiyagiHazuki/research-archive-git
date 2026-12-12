//go:build linux && cgo

package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"rag.local/nas/pkg/objectfmt"
)

func inode(info fs.FileInfo) identity {
	st := info.Sys().(*syscall.Stat_t)
	return identity{uint64(st.Dev), st.Ino}
}

// Inspect even unreadable files through O_PATH. Only ENOENT at the leaf
// denotes absence; in particular a dangling symlink is never a free slot.
func inspect(dir *node, name string) (fs.FileInfo, error) {
	if !validName(name) {
		return nil, ErrUnsafe
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, pinFlags, 0)
	if err == syscall.ENOENT {
		return nil, nil
	}
	if err != nil {
		return nil, openError(err)
	}
	pin := os.NewFile(uintptr(fd), name)
	defer pin.Close()
	info, err := pin.Stat()
	if err != nil {
		return nil, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, ErrUnsafe
	}
	if mount, err := mountID(fmt.Sprint(fd)); err != nil || mount != dir.mount {
		return nil, ErrUnsafe
	}
	return info, nil
}

func validRoot(root string) bool {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return false
	}
	for _, part := range strings.Split(root[1:], "/") {
		if !validName(part) {
			return false
		}
	}
	return true
}

func checkoutParent(root string) (*node, error) {
	if !validRoot(root) {
		return nil, ErrUnsafe
	}
	p, err := openRoot(filepath.Dir(root))
	if err != nil {
		return nil, err
	}
	if err := syscall.Faccessat(int(p.Fd()), ".", 3, 0); err != nil { // write and search
		p.Close()
		return nil, err
	}
	return p, nil
}

func outside(paths ...string) error {
	cwd, err := os.Readlink("/proc/self/cwd")
	if err != nil {
		return err
	}
	for _, path := range paths {
		if cwd == path || strings.HasPrefix(cwd, path+"/") {
			return fmt.Errorf("%w: run checkout outside the workspace", ErrUnsafe)
		}
	}
	return nil
}

// Preflight checks the destination and, for replacement, the entire old
// tree including mount boundaries. NewCheckout repeats it after downloading.
func Preflight(root string, replace bool) error {
	p, err := checkoutParent(root)
	if err != nil {
		return err
	}
	defer p.Close()
	_, _, err = destination(p, root, replace)
	return err
}

func destination(p *node, root string, replace bool) (identity, treeMark, error) {
	name := filepath.Base(root)
	info, err := inspect(p, name)
	if err != nil {
		return identity{}, treeMark{}, err
	}
	if !replace {
		if info != nil {
			return identity{}, treeMark{}, ErrDestination
		}
		return identity{}, treeMark{}, nil
	}
	if info == nil {
		return identity{}, treeMark{}, ErrChanged
	}
	if !info.IsDir() {
		return identity{}, treeMark{}, ErrUnsafe
	}
	if err := outside(root); err != nil {
		return identity{}, treeMark{}, err
	}
	// Taking the old root into a private container changes its ".."
	// entry. Linux requires write permission on that directory itself.
	old, err := p.child(name)
	if err != nil {
		return identity{}, treeMark{}, err
	}
	defer old.Close()
	if err := syscall.Faccessat(int(old.Fd()), ".", 2, 0); err != nil {
		return identity{}, treeMark{}, err
	}
	id := inode(info)
	mark, err := inventory(p, name, id)
	return id, mark, err
}

// CheckSpace budgets the expanded files, the separate block cache and at
// least one filesystem block per entry for rounding and directory metadata.
func CheckSpace(root, stateDir string, treeBytes, blockBytes, entries int64) error {
	if treeBytes < 0 || blockBytes < 0 || entries < 0 {
		return ErrSpace
	}
	p, err := checkoutParent(root)
	if err != nil {
		return err
	}
	defer p.Close()
	state, err := openRoot(stateDir)
	if err != nil {
		return err
	}
	defer state.Close()
	if inode(p.info).Device == inode(state.info).Device {
		return checkBudget(p, entries, treeBytes, blockBytes)
	}
	if err := checkBudget(p, entries, treeBytes); err != nil {
		return err
	}
	return checkBudget(state, 0, blockBytes)
}

func checkBudget(dir *node, entries int64, sizes ...int64) error {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &st); err != nil {
		return err
	}
	block := int64(st.Bsize)
	if block <= 0 || st.Files != 0 && uint64(entries) > uint64(st.Ffree) {
		return ErrSpace
	}
	// Saturate the available space and subtract costs, never add sizes
	// supplied by the caller. Keep 1 MiB for the journal and switch itself.
	free := int64(min(uint64(st.Bavail), uint64(math.MaxInt64/block)))*block - 1<<20
	for _, size := range sizes {
		if size > free {
			return ErrSpace
		}
		free -= size
	}
	if entries > free/max(block, 4096) {
		return ErrSpace
	}
	return nil
}

func checkoutNames(root, key string) (stage, backup string, err error) {
	if !validRoot(root) || len(key) != 32 || strings.Trim(key, "0123456789abcdef") != "" {
		return "", "", ErrUnsafe
	}
	parent := filepath.Dir(root)
	stage = filepath.Join(parent, ".rag-stage-"+key)
	backup = filepath.Join(parent, ".rag-backup-"+key, "old")
	if root == stage || root == filepath.Dir(backup) {
		return "", "", ErrUnsafe
	}
	return stage, backup, nil
}

// NewCheckout reserves a fresh sibling. Never adopt a previous attempt,
// even when the supplied key matches an existing directory name.
func NewCheckout(root, key string, replace bool) (*Checkout, error) {
	stage, backup, err := checkoutNames(root, key)
	if err != nil {
		return nil, err
	}
	p, err := checkoutParent(root)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	old, mark, err := destination(p, root, replace)
	if err != nil {
		return nil, err
	}
	guardName := filepath.Base(filepath.Dir(backup))
	if info, err := inspect(p, guardName); err != nil {
		return nil, err
	} else if info != nil {
		return nil, ErrDestination
	}
	dir, err := makeDir(p, filepath.Base(stage))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	guard, err := makeDir(p, guardName)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	c := &Checkout{Root: root, Key: key, Stage: stage, Backup: backup, Replace: replace,
		ParentID: inode(p.info), StageID: inode(dir.info), GuardID: inode(guard.info), OldID: old, OldTree: mark}
	// A headless clone receives no objects, so bind its original empty
	// root as well. The first Put starts a fresh postorder inventory.
	c.NewTree.add(".", dir.info)
	if err := errors.Join(c.remember(guard), dir.Sync(), guard.Sync(), p.Sync()); err != nil {
		return nil, err
	}
	return c, nil
}

func makeDir(parent *node, name string) (*node, error) {
	if err := syscall.Mkdirat(int(parent.Fd()), name, 0700); err != nil {
		if err == syscall.EEXIST {
			return nil, errors.Join(ErrDestination, ErrUnsafe)
		}
		return nil, openError(err)
	}
	dir, err := parent.child(name)
	if err != nil {
		return nil, err
	}
	if !dir.info.IsDir() || dir.info.Mode().Perm() != 0700 || dir.info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		dir.Close()
		return nil, ErrUnsafe
	}
	return dir, nil
}

func checkoutParts(rel string, file bool) ([]string, error) {
	if rel == "." && !file {
		return nil, nil
	}
	if len(rel) > objectfmt.MaxDepth*(objectfmt.MaxNameBytes+1) {
		return nil, ErrUnsafe
	}
	parts := strings.Split(rel, "/")
	if len(parts) > objectfmt.MaxDepth || !file && len(parts) == objectfmt.MaxDepth {
		return nil, ErrUnsafe
	}
	for _, part := range parts {
		if !validName(part) {
			return nil, ErrUnsafe
		}
	}
	return parts, nil
}

// Revisit only directories created by this walk. An alias on a folding
// filesystem collides at mkdirat/O_EXCL just like a duplicate name.
func (s *localSwitch) stageDir(ctx context.Context, parts []string) (*node, error) {
	dir, err := s.parentDir.child(s.stageName)
	if err != nil {
		return nil, err
	}
	if !dir.info.IsDir() || inode(dir.info) != s.StageID {
		dir.Close()
		return nil, ErrChanged
	}
	var path string
	for _, part := range parts {
		if err := ctx.Err(); err != nil {
			dir.Close()
			return nil, err
		}
		path = filepath.Join(path, part)
		var child *node
		if id, exists := s.pending[path]; exists {
			child, err = dir.child(part)
			if err == nil && (!child.info.IsDir() || inode(child.info) != id) {
				child.Close()
				err = ErrChanged
			}
		} else {
			child, err = makeDir(dir, part)
			if err == nil {
				s.pending[path] = inode(child.info)
				s.owned.addOwner(path, child.info)
			}
		}
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = child
	}
	return dir, nil
}

// Put consumes verified file and tree values in postorder, ending with
// ".". On a failed write, Discard and rebuild from verified blocks.
func (c *Checkout) Put(ctx context.Context, rel string, obj objectfmt.Object, read func(objectfmt.BlockRef) ([]byte, error)) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	file, isFile := obj.(objectfmt.FileData)
	tree, isTree := obj.(objectfmt.TreeData)
	if c == nil || c.Ready || c.failed || !isFile && !isTree {
		return ErrUnsafe
	}
	parts, err := checkoutParts(rel, isFile)
	if err != nil {
		return err
	}
	if _, err := obj.Encode(); err != nil {
		return err
	}
	s, err := c.openSwitch(c.Root, c.Key)
	if err != nil {
		return err
	}
	defer s.close()
	if s.guardDir == nil || rel == "." && len(c.pending) != 0 {
		return ErrChanged
	}
	if c.pending == nil {
		c.pending = make(map[string]identity)
		c.NewTree = treeMark{}
	}
	before := c.owned
	defer func() {
		if before != c.owned {
			err = errors.Join(err, c.remember(s.guardDir))
			c.failed = err != nil
		}
	}()
	if isFile {
		parts = parts[:len(parts)-1]
	}
	dir, err := s.stageDir(ctx, parts)
	if err != nil {
		return err
	}
	defer dir.Close()
	if isFile {
		return c.writeFile(ctx, dir, rel, filepath.Base(rel), file, read)
	}
	info, err := setMetadata(dir.File, tree.Mode, tree.Mtime)
	if err != nil {
		return err
	}
	delete(c.pending, rel)
	c.NewTree.add(rel, info)
	if rel == "." {
		if err := errors.Join(s.guardDir.Sync(), s.parentDir.Sync()); err != nil {
			return err
		}
		c.Ready = true
	}
	return ctx.Err()
}

func (c *Checkout) writeFile(ctx context.Context, dir *node, rel, name string, file objectfmt.FileData, read func(objectfmt.BlockRef) ([]byte, error)) (err error) {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err == syscall.EEXIST {
		return errors.Join(ErrDestination, ErrUnsafe)
	}
	if err != nil {
		return openError(err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() {
		// A partial file remains owned by this checkout for Discard.
		if err != nil {
			if info, statErr := f.Stat(); statErr == nil {
				c.owned.addOwner(rel, info)
			}
		}
		err = errors.Join(err, f.Close())
	}()
	for _, ref := range file.Blocks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if read == nil {
			return ErrUnsafe
		}
		data, err := read(ref)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		id, err := objectfmt.PayloadID(objectfmt.Block, data)
		if err != nil || id != ref.ID || int64(len(data)) != ref.Length {
			return ErrChanged
		}
		if _, err := f.Write(data); err != nil {
			return err
		}
	}
	info, err := setMetadata(f, file.Mode, file.Mtime)
	if err != nil {
		return err
	}
	if info.Size() != file.Size || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return ErrChanged
	}
	c.owned.addOwner(rel, info)
	c.NewTree.add(rel, info)
	return nil
}

func setMetadata(f *os.File, mode uint16, ns int64) (fs.FileInfo, error) {
	if err := f.Chmod(fs.FileMode(mode)); err != nil {
		return nil, err
	}
	// Futimes truncates to microseconds. Address only the pinned inode.
	ts := syscall.NsecToTimespec(ns)
	if err := syscall.UtimesNano(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), []syscall.Timespec{ts, ts}); err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm() != fs.FileMode(mode) || !info.ModTime().Equal(time.Unix(0, ns)) {
		return nil, fmt.Errorf("%w: filesystem did not preserve mode or mtime", ErrUnsafe)
	}
	return info, nil
}
