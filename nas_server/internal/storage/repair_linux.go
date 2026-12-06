//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"rag.local/nas/pkg/adminapi"
)

// writerActive reports whether a Block of key and id has a writer now: a
// temporary of that identifier belongs to the write in progress.
func (v *Volume) writerActive(key, id string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.writing[key+"/"+id]
}

// Repair recomputes every account's quota ledger from its durable references
// and removes the expired orphan temporary files below the volume's Block
// layout, previewing both when dry is set and changing nothing. Problems
// counts the accounts whose stored counters differ from what refreshQuota
// derives; a confirmed repair refreshes each one in its own short
// transaction, as startup does, and a missing ledger row is a ledger failure.
//
// The volume pass walks users/ by descriptors, a shard and a chunk of names
// at a time, and requires every directory it opens to be private as the
// daemon made it; one that is not is a volume failure and nothing below the
// layout is cleaned. A temporary is a .tmp- name of a valid identifier that
// is a regular file with a single link, in the shard the identifier names,
// last modified at least GCGrace ago, so a write that just crashed and its
// startup recovery keep it first; a temporary is a candidate once no writer
// holds the identifier, no session leases it and no crash journal entry names
// it, which also belong to a write in flight or to the startup recovery
// (RecoverIntents) and are left alone. Final Block names, symlinks,
// directories and foreign names are never touched, whatever the index says of
// them; they are the collector's, with its grace period. A confirmed repair
// takes the identifier's writer gate before it unlinks, syncs the shard
// directory after it and releases the gate, so a name that vanished meanwhile
// is skipped and an unlink that fails for any other reason stops the repair.
// Candidates and CandidateBytes are what a confirmed repair may remove,
// Reclaimed and ReclaimedBytes what it did.
//
// The open volume must stand as it was admitted, marker and binding alike,
// before anything is cleaned; without a volume only the ledger pass runs.
// report runs after every account and every chunk of names and its error
// ends the repair; the context is observed at the same points, and the work
// done before it ends is durable. The caller owns admission: no remote
// request or capacity reservation may be in flight against the scope.
func (c Catalog) Repair(ctx context.Context, dry bool, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error) {
	p := adminapi.MaintenanceProgress{Phase: MaintenancePhaseLedger}
	if c.Store == nil {
		return p, errNoStore
	}
	stop := func(err error) (adminapi.MaintenanceProgress, error) {
		return unwrapped(p, "repair stopped", err)
	}
	if err := c.requireVolume(ctx); err != nil {
		return stop(err)
	}
	emit := func() error {
		if report == nil {
			return nil
		}
		if err := report(p); err != nil {
			return reportError{err}
		}
		return nil
	}
	err := c.Store.eachAccount(ctx, func(key, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		want, got, err := expectedLedger(ctx, c.Store.db, key)
		if err != nil {
			return err
		}
		if skewed(want, got) {
			p.Problems++
			if !dry {
				if err := c.Store.reconcileAccount(ctx, key); err != nil {
					if errors.Is(err, errLedgerMissing) {
						return maintenanceError(JobErrLedger, key, "account has no quota ledger row", err)
					}
					return err
				}
			}
		}
		p.Scanned++
		return emit()
	})
	if err != nil {
		return stop(err)
	}
	if c.Volume == nil {
		p.Phase = MaintenancePhaseDone
		if err := emit(); err != nil {
			return stop(err)
		}
		return p, nil
	}
	if dry {
		p.Phase = MaintenancePhaseScan
	} else {
		p.Phase = MaintenancePhaseClean
	}
	cutoff := time.Now().Add(-GCGrace).Unix()
	if err := c.repairTemporaries(ctx, dry, cutoff, &p, emit); err != nil {
		return stop(err)
	}
	p.Phase = MaintenancePhaseDone
	if err := emit(); err != nil {
		return stop(err)
	}
	return p, nil
}

// repairTemporaries walks the Block layout by descriptors and examines the
// temporary names it meets, a chunk at a time, cleaning the expired orphans
// among them when confirmed. A directory that is absent since it was read or
// is not a directory is skipped; one that is not private, and any I/O error,
// ends the walk.
func (c Catalog) repairTemporaries(ctx context.Context, dry bool, cutoff int64, p *adminapi.MaintenanceProgress, emit func() error) error {
	users, err := openLayoutDir(c.Volume.root, "users")
	if users == nil {
		return err
	}
	defer users.Close()
	return adminEachEntry(ctx, users, func(owner string) error {
		if !validHex(owner, 32) {
			return nil
		}
		dir, err := openLayoutDir(users, owner)
		if dir == nil {
			return err
		}
		defer dir.Close()
		blocks, err := openLayoutDir(dir, "blocks")
		if blocks == nil {
			return err
		}
		defer blocks.Close()
		return adminEachEntry(ctx, blocks, func(shard string) error {
			if !validHex(shard, 2) {
				return nil
			}
			sd, err := openLayoutDir(blocks, shard)
			if sd == nil {
				return err
			}
			defer sd.Close()
			return adminEachChunk(ctx, sd, func(names []string) error {
				if err := c.repairChunk(ctx, dry, owner, shard, sd, names, cutoff, p); err != nil {
					return err
				}
				p.Scanned += int64(len(names))
				return emit()
			})
		})
	})
}

// openLayoutDir opens a directory of the Block layout by descriptor without
// following a symlink and requires it to be private, as every directory the
// daemon creates is: a name that is absent since it was read, a symlink or a
// file yields nil without an error, a directory that is not private is a
// volume failure, since another account could plant names below it, and an
// I/O error is returned.
func openLayoutDir(parent *os.File, name string) (*os.File, error) {
	d, err := fileAt(parent, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
		return nil, nil
	default:
		return nil, err
	}
	if err := privateDirectory(d); err != nil {
		d.Close()
		if errors.Is(err, ErrVolume) {
			return nil, maintenanceError(JobErrVolume, "", "Block layout directory is not private", ErrVolume)
		}
		return nil, err
	}
	return d, nil
}

// repairChunk examines the temporary names of one chunk of shard, which must
// be the shard their identifier names. Final Blocks and foreign names are
// passed over without being opened.
func (c Catalog) repairChunk(ctx context.Context, dry bool, owner, shard string, sd *os.File, names []string, cutoff int64, p *adminapi.MaintenanceProgress) error {
	for _, name := range names {
		id, ok := strings.CutPrefix(name, tempPrefix)
		if !ok || !validHex(id, 64) || id[:2] != shard {
			continue
		}
		st, present, err := entryStat(sd, name)
		if err != nil {
			return fmt.Errorf("stat temporary %s: %w", id, err)
		}
		if !present || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 {
			continue // vanished since the read, not a file, or linked elsewhere: not ours to clean
		}
		p.Bytes += st.Blocks * 512
		if st.Mtim.Sec >= cutoff {
			continue // younger than the grace period: recovery may still own it
		}
		if c.Volume.writerActive(owner, id) {
			continue
		}
		held, err := c.temporaryHeld(ctx, owner, id)
		if err != nil {
			return err
		}
		if held {
			continue
		}
		p.Candidates++
		p.CandidateBytes += st.Blocks * 512
		if dry {
			continue
		}
		release, err := c.Volume.beginWrite(owner, id)
		if errors.Is(err, ErrBusyBlock) {
			continue // a writer started since the name was read
		}
		if err != nil {
			return err
		}
		removed, err := removeTemporary(sd, name)
		release()
		if err != nil {
			return fmt.Errorf("remove temporary %s: %w", id, err)
		}
		if removed {
			p.Reclaimed++
			p.ReclaimedBytes += st.Blocks * 512
		}
	}
	return nil
}

// temporaryHeld reports whether a session leases the identifier or a crash
// journal entry names it: such a temporary belongs to the session or to the
// startup recovery and is left alone.
func (c Catalog) temporaryHeld(ctx context.Context, owner, id string) (bool, error) {
	var one int
	err := c.Store.db.QueryRowContext(ctx, "SELECT 1 FROM leases WHERE storage_key=? AND id=? UNION SELECT 1 FROM block_intents WHERE storage_key=? AND id=? LIMIT 1", owner, id, owner, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// removeTemporary unlinks name below dir and syncs the directory so the
// removal survives a crash. A name that is already gone is no removal and no
// error; anything else is.
func removeTemporary(dir *os.File, name string) (bool, error) {
	err := syscall.Unlinkat(int(dir.Fd()), name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := dir.Sync(); err != nil {
		return true, err
	}
	return true, nil
}
