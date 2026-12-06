//go:build linux

package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// The image scratch journal closes the gap between creating an image's stage
// and recording it in the registry. A stage is an exclusive private file in
// the artifact directory, the registry's images directory or an operator's
// custom destination, and may be gigabytes. The registry hears of it only
// once Record has committed; a SIGKILL before that leaves a stage nothing
// owns, settlement never sees, and the space it holds is denied to every
// later upload. So the job first writes a journal entry on the system disk,
// beside the metadata database, which names the job, the destination and,
// once the stage exists, the device and inode of the stage itself. The
// system disk carries it because the data volume may be exactly what is
// full, and it is durable before a single byte reaches the stage.
//
// A journal is <metadata>.backup-stage.<id>, a private regular file of text:
//
//	version=1
//	dest=<custom destination, empty for the registry's images directory>
//	stage=<device> <inode>
//
// The stage line is present once the stage exists. Each version is written
// atomically, through a private temporary, fsync, rename and a directory
// sync, so a crash leaves the previous version or the new one, never a torn
// one. The two versions are the two states recovery distinguishes: with the
// stage bound, only that inode is removed, whatever it holds; without it,
// nothing has been written yet, so only a regular empty file of the daemon
// account at the stage name is removed. Anything else at the name is
// preserved: an operator's file in a custom destination is never touched.
//
// Recovery runs at startup, before any entry is settled, and before a new
// backup stages. A journal whose id the registry holds an entry for is
// removed and its stage left to settlement, which finishes or discards it.
// A destination that cannot be opened keeps its journal and stage until it
// is back. A leftover temporary of the journal itself is removed.

// backupStageJournalSuffix separates a scratch journal's name from the
// metadata database's, followed by the job identifier.
const backupStageJournalSuffix = ".backup-stage."

// stageJournalPath is the journal of job id beside the metadata database at
// dbPath.
func stageJournalPath(dbPath, id string) string { return dbPath + backupStageJournalSuffix + id }

// stageBinding is what a journal records about one stage.
type stageBinding struct {
	dest   string // the custom destination, empty for the registry's own directory
	dev    uint64
	ino    uint64
	staged bool // the stage exists and dev and ino are its own
}

// text is the journal's content.
func (b stageBinding) text() string {
	var s strings.Builder
	fmt.Fprintf(&s, "version=1\ndest=%s\n", b.dest)
	if b.staged {
		fmt.Fprintf(&s, "stage=%d %d\n", b.dev, b.ino)
	}
	return s.String()
}

// parseStageJournal reads a journal's content and refuses anything but its
// own format, a destination it may open and a version it knows.
func parseStageJournal(raw []byte) (stageBinding, error) {
	var b stageBinding
	version := 0
	sawDest := false
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return b, fmt.Errorf("%w: scratch journal is malformed", ErrBackupInvalid)
		}
		switch key {
		case "version":
			n, err := strconv.Atoi(value)
			if err != nil || n != 1 {
				return b, fmt.Errorf("%w: scratch journal is of another version", ErrBackupInvalid)
			}
			version = n
		case "dest":
			if value != "" && !adminapi.ValidBackupDestination(value) {
				return b, fmt.Errorf("%w: scratch journal names an invalid destination", ErrBackupInvalid)
			}
			b.dest, sawDest = value, true
		case "stage":
			dev, ino, ok := strings.Cut(value, " ")
			if !ok {
				return b, fmt.Errorf("%w: scratch journal binds no stage", ErrBackupInvalid)
			}
			devN, err := strconv.ParseUint(dev, 10, 64)
			if err != nil {
				return b, fmt.Errorf("%w: scratch journal binds no stage", ErrBackupInvalid)
			}
			inoN, err := strconv.ParseUint(ino, 10, 64)
			if err != nil {
				return b, fmt.Errorf("%w: scratch journal binds no stage", ErrBackupInvalid)
			}
			b.dev, b.ino, b.staged = devN, inoN, true
		default:
			return b, fmt.Errorf("%w: scratch journal is malformed", ErrBackupInvalid)
		}
	}
	if version != 1 || !sawDest {
		return b, fmt.Errorf("%w: scratch journal is malformed", ErrBackupInvalid)
	}
	return b, nil
}

// writeStageJournal makes b the durable content of the journal at path.
func writeStageJournal(path string, b stageBinding) error {
	tmp := path + ".tmp"
	fd, err := syscall.Open(tmp, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), tmp)
	_, werr := f.WriteString(b.text())
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncMetadataDir(path)
}

// readStageJournal is the journal at path; an absent one is fs.ErrNotExist.
func readStageJournal(path string) (stageBinding, error) {
	st, present, err := adminLstat(path)
	if err != nil || !present {
		if err == nil {
			err = fs.ErrNotExist
		}
		return stageBinding{}, err
	}
	if privateStageEntry(&st) != nil || st.Size > 8192 {
		return stageBinding{}, fmt.Errorf("%w: scratch journal is not a private regular file", ErrBackupInvalid)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return stageBinding{}, err
	}
	return parseStageJournal(raw)
}

// removeStageJournal unlinks the journal at path and syncs its directory.
func removeStageJournal(path string) error {
	if _, present, err := adminLstat(path); err != nil || !present {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncMetadataDir(path)
}

// syncMetadataDir makes a change beside the metadata database durable.
func syncMetadataDir(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeBoundStage removes the stage of id below dir when it is the file the
// journal bound and nothing else: the inode recorded, or, before any was,
// a regular empty file of the daemon account. A file of another inode, one
// that holds bytes without a binding, or an entry of another type is left
// alone; an absent name is nothing to do.
func removeBoundStage(dir *os.File, id string, b stageBinding) error {
	st, present, err := entryStat(dir, backupStageName(id))
	if err != nil || !present {
		return err
	}
	if privateStageEntry(&st) != nil {
		return nil
	}
	if b.staged {
		if uint64(st.Dev) != b.dev || uint64(st.Ino) != b.ino {
			return nil
		}
		// SQLite may die inside a step, leaving the rollback journal next
		// to an incomplete image. Keep the bound inode until every companion
		// has gone, so interrupted cleanup can be retried after restart.
		for _, suffix := range []string{"-journal", "-wal", "-shm"} {
			name := backupStageName(id) + suffix
			side, found, err := entryStat(dir, name)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			if privateStageEntry(&side) != nil {
				return ErrBackupInvalid
			}
			if err := syscall.Unlinkat(int(dir.Fd()), name); err != nil {
				return err
			}
		}
	} else if st.Size != 0 || uint32(os.Geteuid()) != st.Uid {
		return nil
	}
	return removeStage(dir, id)
}

// beginImageScratch starts the image in progress of job id below dir, the
// artifact directory of dest, which the caller opened through ImageDir and
// keeps open. It writes the journal first, creates the stage exclusively and
// privately, and binds the stage's device and inode into the journal. The
// caller then writes the stage through imagePath and must not create the
// name itself. On a failure after the stage exists, everything this call
// created is removed again. A job whose journal already exists, or whose
// stage name is already held, is refused and the journal is left as it was.
func (r *backupRegistry) beginImageScratch(ctx context.Context, id, dest string, dir *os.File) error {
	if r == nil || r.c.Store == nil {
		return errNoStore
	}
	if !validBackupID(id) || (dest != "" && !adminapi.ValidBackupDestination(dest)) {
		return fmt.Errorf("%w: invalid backup identifier or destination", ErrBackupInvalid)
	}
	if err := ownerOnlyDirectory(dir); err != nil {
		return registryRefusal("artifact directory", err)
	}
	journal := stageJournalPath(r.c.Store.path, id)
	if _, present, err := adminLstat(journal); err != nil {
		return err
	} else if present {
		return fmt.Errorf("%w: this job already has a scratch journal", ErrBackupExists)
	}
	// Claim a fresh set of names. In particular, never hand SQLite a
	// pre-existing rollback journal belonging to a custom destination.
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		_, found, err := entryStat(dir, backupStageName(id)+suffix)
		if err != nil {
			return err
		}
		if found {
			return ErrBackupExists
		}
	}
	if err := writeStageJournal(journal, stageBinding{dest: dest}); err != nil {
		return registryRefusal("scratch journal not written", err)
	}
	stage, err := openBackupStage(dir, id)
	if err != nil {
		return errors.Join(err, removeStageJournal(journal))
	}
	defer stage.Close()
	st, err := stage.Stat()
	if err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			err = writeStageJournal(journal, stageBinding{dest: dest, dev: uint64(sys.Dev), ino: uint64(sys.Ino), staged: true})
		} else {
			err = errors.New("stage has no inode")
		}
	}
	if err != nil {
		return errors.Join(registryRefusal("stage not bound", err), removeStage(dir, id), removeStageJournal(journal))
	}
	return nil
}

// endImageScratch ends the scratch of job id once its stage has been
// published or is to be abandoned. A stage the registry holds an entry for
// belongs to settlement and is left alone; an unrecorded one is removed when
// it is the file the journal bound. Then the journal is removed. A
// destination that cannot be opened, or a registry that cannot answer,
// leaves the journal in place for recovery; an absent journal is nothing to
// end.
func (r *backupRegistry) endImageScratch(ctx context.Context, id string) error {
	if r == nil || r.c.Store == nil {
		return errNoStore
	}
	if !validBackupID(id) {
		return fmt.Errorf("%w: invalid backup identifier", ErrBackupInvalid)
	}
	journal := stageJournalPath(r.c.Store.path, id)
	b, err := readStageJournal(journal)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := r.Entry(ctx, id); err == nil {
		return removeStageJournal(journal)
	} else if !errors.Is(err, transaction.ErrNotFound) {
		return err
	}
	dir, err := r.ImageDir(b.dest)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := removeBoundStage(dir, id, b); err != nil {
		return err
	}
	return removeStageJournal(journal)
}

// recoverImageScratch resolves every journal beside the metadata database.
// One whose id the registry holds an entry for is removed and its stage left
// to settlement. Otherwise the destination is opened and the stage removed
// when it is the file the journal bound; a destination that cannot be opened
// changes nothing and keeps its journal for the next start. A leftover
// temporary of a journal is removed with its own identifier; a file of
// another name below the journal prefix is not this system's and stays. The
// first failure stops the walk and is returned, so nothing is left behind a
// normal start.
func (r *backupRegistry) recoverImageScratch(ctx context.Context) error {
	if r == nil || r.c.Store == nil {
		return errNoStore
	}
	prefix := r.c.Store.path + backupStageJournalSuffix
	// Quote glob syntax in the operator's database path.
	pattern := strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[").Replace(prefix)
	matches, err := filepath.Glob(pattern + "*")
	if err != nil {
		return err
	}
	for _, path := range matches {
		name := strings.TrimPrefix(path, prefix)
		if tmp, ok := strings.CutSuffix(name, ".tmp"); ok {
			if !validBackupID(tmp) {
				continue
			}
			if err := removeJournalTemporary(path); err != nil {
				return err
			}
			continue
		}
		if !validBackupID(name) {
			continue
		}
		if err := r.recoverOneScratch(ctx, path, name); err != nil {
			return err
		}
	}
	return nil
}

// recoverOneScratch resolves the journal at path of job id.
func (r *backupRegistry) recoverOneScratch(ctx context.Context, path, id string) error {
	b, err := readStageJournal(path)
	if err != nil {
		return err
	}
	if _, err := r.Entry(ctx, id); err == nil {
		return removeStageJournal(path)
	} else if !errors.Is(err, transaction.ErrNotFound) {
		return err
	}
	dir, err := r.ImageDir(b.dest)
	if err != nil {
		if errors.Is(err, ErrBackupDest) {
			// Offline: the stage and its journal stay until it is back.
			return nil
		}
		return err
	}
	defer dir.Close()
	if err := removeBoundStage(dir, id, b); err != nil {
		return err
	}
	return removeStageJournal(path)
}

// removeJournalTemporary removes a journal's own leftover temporary, which is
// this system's only when it is a private regular file; anything else at the
// name is left alone.
func removeJournalTemporary(path string) error {
	st, present, err := adminLstat(path)
	if err != nil || !present {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0077 != 0 {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncMetadataDir(path)
}

// BeginImageScratch, EndImageScratch and RecoverImageScratch are the scratch
// journal's public names, for callers outside this package.
func (r *BackupRegistry) BeginImageScratch(ctx context.Context, id, dest string, dir *os.File) error {
	return r.beginImageScratch(ctx, id, dest, dir)
}
func (r *BackupRegistry) EndImageScratch(ctx context.Context, id string) error {
	return r.endImageScratch(ctx, id)
}
func (r *BackupRegistry) RecoverImageScratch(ctx context.Context) error {
	return r.recoverImageScratch(ctx)
}
