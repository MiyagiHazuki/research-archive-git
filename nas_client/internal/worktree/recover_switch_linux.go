//go:build linux && cgo

package worktree

import (
	"errors"
	"io"
	"path/filepath"
)

// Only these placements of the recorded inodes have a safe interpretation.
type placement int

const (
	prepared  placement = iota + 1 // stage ready or building, destination untouched
	backedUp                       // old moved aside; destination absent
	installed                      // new at destination, old in backup
	clean                          // new at destination, backup absent
	discarded                      // stage gone, destination untouched
)

type localSwitch struct {
	*Checkout
	parentDir *node
	guardDir  *node
	rootName  string
	stageName string
}

func (c *Checkout) openSwitch(root, key string) (*localSwitch, error) {
	p, err := c.parent(root, key)
	if err != nil {
		return nil, err
	}
	guard, err := c.guard(p)
	if err != nil {
		p.Close()
		return nil, err
	}
	return &localSwitch{c, p, guard, filepath.Base(root), filepath.Base(c.Stage)}, nil
}

func (s *localSwitch) close() {
	if s.guardDir != nil {
		s.guardDir.Close()
	}
	s.parentDir.Close()
}

func slot(dir *node, name string) (identity, error) {
	info, err := inspect(dir, name)
	if err != nil || info == nil {
		return identity{}, err
	}
	if !info.IsDir() {
		return identity{}, ErrUnsafe
	}
	return inode(info), nil
}

// Re-resolve the parent and private container after potentially lengthy
// checks or callbacks. All mutations still use the original pinned handles.
func (s *localSwitch) placement() (placement, error) {
	if err := outside(s.Root, s.Stage, filepath.Dir(s.Backup)); err != nil {
		return 0, err
	}
	p, err := s.parent(s.Root, s.Key)
	if err != nil {
		return 0, err
	}
	defer p.Close()
	guard, err := s.guard(p)
	if err != nil {
		return 0, err
	}
	var backup, absent identity
	if guard != nil {
		defer guard.Close()
		names, err := guard.Readdirnames(2)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if len(names) > 1 || len(names) == 1 && names[0] != "old" {
			return 0, ErrChanged
		}
		backup, err = slot(guard, "old")
		if err != nil {
			return 0, err
		}
	}
	if (guard == nil) != (s.guardDir == nil) {
		return 0, ErrChanged
	}
	stage, err := slot(p, s.stageName)
	if err != nil {
		return 0, err
	}
	root, err := slot(p, s.rootName)
	if err != nil {
		return 0, err
	}
	switch {
	case stage == s.StageID && guard != nil:
		if root == s.OldID && backup == absent {
			return prepared, nil
		}
		if s.Replace && root == absent && backup == s.OldID {
			return backedUp, nil
		}
		if !s.Replace && root != absent {
			return 0, ErrDestination
		}
	case stage == absent && root == s.StageID:
		if s.Replace && backup == s.OldID {
			return installed, nil
		}
		if backup == absent {
			return clean, nil
		}
	case stage == absent && root == s.OldID && backup == absent:
		return discarded, nil
	}
	return 0, ErrChanged
}

func (s *localSwitch) require(want placement) error {
	got, err := s.placement()
	if err != nil {
		return err
	}
	if got != want {
		return ErrChanged
	}
	return nil
}

func (s *localSwitch) checkNew(name string) error {
	mark, err := inventory(s.parentDir, name, s.StageID)
	if err != nil {
		return err
	}
	// A headless clone has no root object and receives no Put calls.
	emptyClone := !s.Replace && mark.Count == 1
	if !s.Ready && !emptyClone || mark != s.NewTree {
		return ErrChanged
	}
	return nil
}

func (s *localSwitch) checkOld(at placement, verify func(string) error) error {
	if !s.Replace {
		return nil
	}
	if verify == nil {
		return ErrUnsafe
	}
	dir, name, path := s.guardDir, "old", s.Backup
	if at == prepared {
		dir, name, path = s.parentDir, s.rootName, s.Root
	}
	if err := verify(path); err != nil {
		return err
	}
	if at == installed {
		// erase will check and record this inventory for deletion.
		return nil
	}
	mark, err := inventory(dir, name, s.OldID)
	if err != nil {
		return err
	}
	if mark != s.OldTree {
		return ErrChanged
	}
	return nil
}

// Publish completes or replays the switch. An interrupted pair of renames
// leaves both trees in known slots. Never roll over an unexpected new root.
func (c *Checkout) Publish(root, key string, verifyOld func(string) error) error {
	s, err := c.openSwitch(root, key)
	if err != nil {
		return err
	}
	defer s.close()
	at, err := s.placement()
	if err != nil {
		return err
	}
	if at == discarded || at == clean && c.Replace && s.guardDir != nil {
		return ErrChanged
	}
	if at == prepared || at == backedUp {
		if err := s.checkOld(at, verifyOld); err != nil {
			return err
		}
		if err := s.checkNew(s.stageName); err != nil {
			return err
		}
		if at == backedUp {
			// A crash may have interrupted the first rename's fsyncs.
			if err := errors.Join(s.guardDir.Sync(), s.parentDir.Sync()); err != nil {
				return err
			}
		}
		if err := s.require(at); err != nil {
			return err
		}
		if at == prepared && c.Replace {
			if err := move(s.parentDir, s.rootName, s.guardDir, "old"); err != nil {
				return err
			}
			if err := s.require(backedUp); err != nil {
				return err
			}
		}
		if err := move(s.parentDir, s.stageName, s.parentDir, s.rootName); err != nil {
			return err
		}
		at = clean
		if c.Replace {
			at = installed
		}
	}
	if err := s.checkNew(s.rootName); err != nil {
		return err
	}
	if err := s.require(at); err != nil {
		return err
	}
	// On replay the previous process might have died before either fsync.
	if s.guardDir != nil {
		return errors.Join(s.guardDir.Sync(), s.parentDir.Sync())
	}
	return s.parentDir.Sync()
}

// Cleanup is called only after the new baseline is committed. Recheck both
// sides, including local edits made through a handle to the old tree.
func (c *Checkout) Cleanup(root, key string, verifyOld func(string) error) error {
	s, err := c.openSwitch(root, key)
	if err != nil {
		return err
	}
	defer s.close()
	at, err := s.placement()
	if err != nil {
		return err
	}
	if at == installed {
		if err := s.checkOld(at, verifyOld); err != nil {
			return err
		}
		if err := s.checkNew(s.rootName); err != nil {
			return err
		}
		if err := s.erase(installed); err != nil {
			return err
		}
	}
	return s.finish(clean)
}

// Discard is idempotent only while the original destination is untouched.
// Once either rename happened, the caller must resume Publish instead.
func (c *Checkout) Discard(root, key string) error {
	s, err := c.openSwitch(root, key)
	if err != nil {
		return err
	}
	defer s.close()
	at, err := s.placement()
	if err != nil {
		return err
	}
	if at == prepared {
		if err := s.erase(prepared); err != nil {
			return err
		}
	}
	return s.finish(discarded)
}

func (s *localSwitch) finish(want placement) error {
	if err := s.require(want); err != nil {
		return err
	}
	if s.guardDir == nil {
		return s.parentDir.Sync()
	}
	return removeDir(s.parentDir, filepath.Base(filepath.Dir(s.Backup)))
}
