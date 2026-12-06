//go:build linux

package storage

import (
	"context"
	"errors"
	"math"
	"os"
	"sync"
	"syscall"
)

// reserveBackupSpace admits image, registry or restore staging space against
// the actual device of the open directory. Count every live transfer promise
// before granting a hold; subsequent reserves see the hold until release.
// Bytes already written by the backup are conservatively double counted until
// it finishes. No lock is held during copying, hashing or job pacing.
func (c Catalog) reserveBackupSpace(ctx context.Context, dir *os.File, want uint64) (func(), error) {
	if c.Volume == nil || c.Store == nil || dir == nil || want == 0 {
		return nil, ErrVolume
	}
	v := c.Volume
	v.capacity.Lock()
	defer v.capacity.Unlock()
	var dst, sys, data syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &dst); err != nil {
		return nil, err
	}
	if dst.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return nil, ErrVolume
	}
	if err := syscall.Stat(c.Store.path, &sys); err != nil {
		return nil, err
	}
	if err := syscall.Fstat(int(v.root.Fd()), &data); err != nil {
		return nil, err
	}
	dev := uint64(dst.Dev)
	b, err := c.diskBudgetLocked()
	if err != nil {
		return nil, err
	}
	tx, err := c.Store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rounded, missing, rows, sessions, err := pendingPhysical(ctx, tx, "")
	if err != nil {
		return nil, err
	}
	if sessions > math.MaxInt64-rows {
		return nil, ErrVolume
	}
	dataNeed, sysNeed, err := physicalNeeds(rounded, missing, 0, rows+sessions)
	if err != nil {
		return nil, err
	}
	credit, err := creditAllocated(ctx, tx, "", b)
	if err != nil {
		return nil, err
	}
	if credit > uint64(rounded) || credit > dataNeed {
		return nil, ErrVolume
	}
	dataNeed -= credit
	switch dev {
	case uint64(sys.Dev):
		n, ok := addUint64(sysNeed, want)
		if !ok {
			return nil, ErrVolume
		}
		sysNeed = n
	case uint64(data.Dev):
		n, ok := addUint64(dataNeed, want)
		if !ok {
			return nil, ErrVolume
		}
		dataNeed = n
	default:
		var st syscall.Statfs_t
		if err := syscall.Fstatfs(int(dir.Fd()), &st); err != nil {
			return nil, err
		}
		unit := st.Frsize
		if unit <= 0 {
			unit = st.Bsize
		}
		if unit <= 0 || st.Bavail > math.MaxUint64/uint64(unit) {
			return nil, ErrVolume
		}
		required, ok := addUint64(v.backupReserved[dev], want)
		if !ok {
			return nil, ErrVolume
		}
		if err := checkDeviceSpace("backup", st.Bavail*uint64(unit), 64<<20, required); err != nil {
			return nil, err
		}
	}
	if err := admitPhysicalSpace(b, sysNeed, dataNeed); err != nil {
		return nil, err
	}
	total, ok := addUint64(v.backupReserved[dev], want)
	if !ok {
		return nil, errors.New("backup capacity overflow")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if v.backupReserved == nil {
		v.backupReserved = map[uint64]uint64{}
	}
	v.backupReserved[dev] = total
	return sync.OnceFunc(func() {
		v.capacity.Lock()
		defer v.capacity.Unlock()
		v.backupReserved[dev] -= want
		if v.backupReserved[dev] == 0 {
			delete(v.backupReserved, dev)
		}
	}), nil
}
