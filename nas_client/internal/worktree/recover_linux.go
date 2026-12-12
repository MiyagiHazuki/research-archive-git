//go:build linux && cgo

package worktree

/*
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
*/
import "C"

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"rag.local/nas/pkg/objectfmt"
)

// Validate checks the persisted names and identities against the caller's
// workspace and key. The filesystem is checked again at each transition.
func (c *Checkout) Validate(root, key string) error {
	stage, backup, err := checkoutNames(root, key)
	if err != nil || c == nil || c.Root != root || c.Key != key || c.Stage != stage || c.Backup != backup {
		return ErrUnsafe
	}
	if c.ParentID.Inode == 0 || c.StageID.Inode == 0 || c.GuardID.Inode == 0 ||
		c.ParentID.Device != c.StageID.Device || c.ParentID.Device != c.GuardID.Device ||
		c.ParentID == c.StageID || c.ParentID == c.GuardID || c.StageID == c.GuardID ||
		c.NewTree.Count < 0 || c.Ready && c.NewTree.Count == 0 {
		return ErrUnsafe
	}
	if c.Replace {
		if c.OldID.Inode == 0 || c.OldID.Device != c.ParentID.Device || c.OldTree.Count < 1 ||
			c.OldID == c.ParentID || c.OldID == c.GuardID || c.OldID == c.StageID {
			return ErrUnsafe
		}
	} else if c.OldID != (identity{}) || c.OldTree != (treeMark{}) {
		return ErrUnsafe
	}
	return nil
}

func (c *Checkout) parent(root, key string) (*node, error) {
	if err := c.Validate(root, key); err != nil {
		return nil, err
	}
	p, err := checkoutParent(root)
	if err != nil {
		return nil, err
	}
	if inode(p.info) != c.ParentID {
		p.Close()
		return nil, ErrChanged
	}
	return p, nil
}

func (c *Checkout) guard(p *node) (*node, error) {
	dir, err := p.child(filepath.Base(filepath.Dir(c.Backup)))
	if errors.Is(err, syscall.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !dir.info.IsDir() || inode(dir.info) != c.GuardID || dir.info.Mode().Perm() != 0700 ||
		dir.info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		dir.Close()
		return nil, ErrChanged
	}
	return dir, nil
}

// Filesystem-local change detector, independent of readdir order. Each
// unique path contributes once. Renaming a tree changes only its root ctime.
// The caller separately checks the snapshot's cryptographic content ID.
func stamp(rel string, info fs.FileInfo) [sha256.Size]byte {
	st := info.Sys().(*syscall.Stat_t)
	ctime := st.Ctim
	if rel == "." {
		ctime = syscall.Timespec{}
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d:%d:%d:%d:%d:%v:%v", rel, st.Dev, st.Ino, st.Mode, st.Nlink, st.Size, st.Mtim, ctime)))
}

// Removing an earlier link changes nlink and ctime of the same inode.
// The full inventory checks both before the first unlink. For multiply
// linked files only, bind the deletion pass to the remaining stable fields.
func deletionStamp(rel string, info fs.FileInfo, linked bool) [sha256.Size]byte {
	if !linked {
		return stamp(rel, info)
	}
	return sha256.Sum256([]byte(fmt.Sprintf("%s\x00%v:%v:%d:%d", rel, inode(info), info.Mode(), info.Size(), info.ModTime().UnixNano())))
}

func (m *treeMark) add(rel string, info fs.FileInfo) {
	m.mix(stamp(rel, info))
}

func (m *treeMark) mix(sum [sha256.Size]byte) {
	for i, b := range sum {
		m.Sum[i] ^= b
	}
	m.Count++
}

// During construction directory metadata is still changing. Keep a small
// ownership receipt on the private backup container, never on the published
// tree. Even a journal saved before the first Put can then safely Discard.
func (m *treeMark) addOwner(rel string, info fs.FileInfo) {
	if !info.IsDir() {
		m.add(rel, info)
	} else if rel != "." {
		m.mix(sha256.Sum256([]byte(fmt.Sprintf("%s\x00dir:%v", rel, inode(info)))))
	}
}

func (m treeMark) receipt(id identity) []byte {
	buf := binary.BigEndian.AppendUint64(nil, id.Device)
	buf = binary.BigEndian.AppendUint64(buf, id.Inode)
	buf = binary.BigEndian.AppendUint64(buf, uint64(m.Count))
	return append(buf, m.Sum[:]...)
}

const receiptAttr = "user.rag.checkout"

func (c *Checkout) remember(guard *node) error {
	return syscall.Setxattr(fmt.Sprintf("/proc/self/fd/%d", guard.Fd()), receiptAttr, c.owned.receipt(c.StageID), 0)
}

func (c *Checkout) checkReceipt(guard *node, mark treeMark) error {
	want := mark.receipt(c.StageID)
	got := make([]byte, len(want))
	n, err := syscall.Getxattr(fmt.Sprintf("/proc/self/fd/%d", guard.Fd()), receiptAttr, got)
	if err != nil || n != len(want) || string(got) != string(want) {
		return errors.Join(ErrChanged, err)
	}
	return nil
}

func inventory(parent *node, name string, id identity) (treeMark, error) {
	var mark treeMark
	err := walkDir(parent, name, ".", id, 1, false, func(rel string, info fs.FileInfo) error {
		mark.add(rel, info)
		return nil
	})
	return mark, err
}

// Bind the deletion pass to the verified entries, not merely the directory
// containing them. An anonymous scratch file keeps memory bounded even for
// a million paths. If the entries or their order change, stop at the first
// mismatch, before touching that entry. Nothing is left to clean on crash.
func (s *localSwitch) erase(at placement) error {
	parent, name, id, want := s.parentDir, s.stageName, s.StageID, s.NewTree
	if at == installed {
		parent, name, id, want = s.guardDir, "old", s.OldID, s.OldTree
	}
	partial := at == prepared && !s.Ready
	fd, err := syscall.Openat(int(s.guardDir.Fd()), ".", C.O_TMPFILE|syscall.O_RDWR|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	proof := os.NewFile(uintptr(fd), "checkout deletion inventory")
	defer proof.Close()
	w := bufio.NewWriter(proof)
	var got treeMark
	err = walkDir(parent, name, ".", id, 1, false, func(rel string, info fs.FileInfo) error {
		if partial {
			got.addOwner(rel, info)
		} else {
			got.add(rel, info)
		}
		var linked byte
		if !info.IsDir() && info.Sys().(*syscall.Stat_t).Nlink > 1 {
			linked = 1
		}
		if err := w.WriteByte(linked); err != nil {
			return err
		}
		h := deletionStamp(rel, info, linked != 0)
		_, err := w.Write(h[:])
		return err
	})
	if err != nil {
		return err
	}
	if partial {
		if err := s.checkReceipt(s.guardDir, got); err != nil {
			return err
		}
	} else if got != want {
		return ErrChanged
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if _, err := proof.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := s.require(at); err != nil {
		return err
	}
	r := bufio.NewReader(proof)
	return walkDir(parent, name, ".", id, 1, true, func(rel string, info fs.FileInfo) error {
		linked, err := r.ReadByte()
		if err != nil {
			return err
		}
		var expected [sha256.Size]byte
		if _, err := io.ReadFull(r, expected[:]); err != nil || expected != deletionStamp(rel, info, linked != 0) {
			return errors.Join(ErrChanged, err)
		}
		return nil
	})
}

// Inspect every entry relative to a pinned directory. A visitor must
// authorize each deletion, including descent into a subdirectory.
func walkDir(parent *node, name, rel string, id identity, depth int, remove bool, visit func(string, fs.FileInfo) error) error {
	if depth > objectfmt.MaxDepth {
		return ErrUnsafe
	}
	dir, err := parent.child(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	if !dir.info.IsDir() || inode(dir.info) != id {
		return ErrChanged
	}
	if err := visit(rel, dir.info); err != nil {
		return err
	}
	if remove && dir.info.Mode().Perm()&0300 != 0300 {
		if err := dir.Chmod(dir.info.Mode().Perm() | 0700); err != nil {
			return err
		}
	}
	_, err = dir.list(context.Background(), func(child string) error {
		info, err := inspect(dir, child)
		if err != nil {
			return err
		}
		if info == nil {
			return ErrChanged
		}
		path := filepath.Join(rel, child)
		if info.IsDir() {
			return walkDir(dir, child, path, inode(info), depth+1, remove, visit)
		}
		if err := visit(path, info); err != nil || !remove {
			return err
		}
		return syscall.Unlinkat(int(dir.Fd()), child)
	})
	if err != nil {
		return err
	}
	current, err := inspect(parent, name)
	if err != nil {
		return err
	}
	if current == nil || inode(current) != id {
		return ErrChanged
	}
	if !remove {
		if !same(dir.info, current) {
			return ErrChanged
		}
		return nil
	}
	return removeDir(parent, name)
}

func removeDir(parent *node, name string) error {
	if err := syscall.Rmdir(fmt.Sprintf("/proc/self/fd/%d/%s", parent.Fd(), name)); err != nil {
		return err
	}
	return parent.Sync()
}

// No fallback to check-then-rename: an intervening empty directory must
// survive just as a populated destination would.
func move(from *node, src string, to *node, dst string) error {
	a, b := C.CString(src), C.CString(dst)
	defer C.free(unsafe.Pointer(a))
	defer C.free(unsafe.Pointer(b))
	if rc, err := C.renameat2(C.int(from.Fd()), a, C.int(to.Fd()), b, C.RENAME_NOREPLACE); rc != 0 {
		if errors.Is(err, syscall.EEXIST) {
			return ErrDestination
		}
		return err
	}
	if from == to {
		return from.Sync()
	}
	return errors.Join(from.Sync(), to.Sync())
}
