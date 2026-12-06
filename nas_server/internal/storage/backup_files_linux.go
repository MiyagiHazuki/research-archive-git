//go:build linux

package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"rag.local/nas/pkg/adminapi"
)

// Backup images and their registry live in a private tree of the verified
// data volume. Every directory is opened by descriptor without following a
// symlink, every file name is generated from a validated backup identifier,
// and a custom destination is checked in full on every open: the registry
// records where an image is, never trust in it.

const (
	// backupRootName is the registry's directory below the volume root,
	// registryFileName the registry database inside it and imagesDirName the
	// default artifact directory beside it.
	backupRootName   = ".rag-backups"
	registryFileName = "registry.sqlite"
	imagesDirName    = "images"

	// The stage is the image in progress under its backup's identifier; the
	// published image carries the same identifier.
	backupStageSuffix = ".tmp"
	backupImageSuffix = ".sqlite"

	// dirMode is the mode of every directory the backup system creates,
	// registryMode of the registry database, whose WAL sidecars follow its
	// mode and owner, stageMode of an image in progress and imageMode of a
	// published one, which leaves it read-only as Blocks are.
	dirMode      uint32 = 0700
	registryMode uint32 = 0600
	stageMode    uint32 = 0600
	imageMode    uint32 = 0400
)

var (
	// ErrBackupDest refuses a custom destination: an existing, cleaned
	// absolute path of directories that the daemon account owns and that
	// grant nothing to group or other, which is neither the metadata
	// database's directory, the registry's nor one of the Block layout.
	ErrBackupDest = fmt.Errorf("%w: destination refused", ErrBackupInvalid)
	// ErrBackupExists reports a stage or image name already held; nothing
	// here replaces a published image.
	ErrBackupExists = fmt.Errorf("%w: image already exists", ErrBackupInvalid)
	// errNotOwnerOnly is the one condition every directory of the backup
	// tree and every custom destination must fail to have.
	errNotOwnerOnly = errors.New("directory is not owned by the daemon account or is accessible to group or other")
)

// validBackupID reports whether id names a backup: the 32 lowercase
// hexadecimal digits of the job that wrote it.
func validBackupID(id string) bool { return validHex(id, 32) }

func backupStageName(id string) string { return id + backupStageSuffix }
func backupImageName(id string) string { return id + backupImageSuffix }

// imagePath is the path by which a library that takes a path, such as the
// SQLite backup API, opens name below the open directory descriptor: Linux
// resolves /proc/self/fd/<dirfd> to the directory itself, so no configurable
// path is resolved a second time and no symlink in it is followed. The
// descriptor must stay open for as long as the name is used, sidecars
// included.
func imagePath(dir *os.File, name string) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(dir.Fd()), 10) + "/" + name
}

// ownerOnlyDirectory requires dir to be a directory the daemon account owns
// that grants nothing to group or other: the stricter rule of the backup
// tree below the volume's own private check.
func ownerOnlyDirectory(dir *os.File) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || st.Mode&0077 != 0 || uint32(os.Geteuid()) != st.Uid {
		return errNotOwnerOnly
	}
	return nil
}

// ownedByDaemon reports whether st describes a file of the daemon account.
func ownedByDaemon(st os.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && uint32(os.Geteuid()) == sys.Uid
}

// openPrivateSubdir opens name below parent, creating it with dirMode when
// absent and syncing the parent on creation, and requires it owner-only.
func openPrivateSubdir(parent *os.File, name string) (*os.File, error) {
	dir, err := fileAt(parent, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		if err := syscall.Mkdirat(int(parent.Fd()), name, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		// Sync even after a lost creation race: an earlier mkdir may have
		// failed before its own sync.
		if err := parent.Sync(); err != nil {
			return nil, err
		}
		dir, err = fileAt(parent, name, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
	}
	if err != nil {
		return nil, err
	}
	if err := ownerOnlyDirectory(dir); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// within reports whether path is dir or lies below it.
func within(dir, path string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// ImageDir opens the directory an image lives in: the default below the
// registry when dest is empty, otherwise the custom destination, which must
// exist. The caller closes the descriptor. A custom destination is checked
// in full on every open: each component of the path must be a directory
// reached without following a symlink, the last must be owned by the daemon
// account and inaccessible to group and other, by identity it must be none
// of the registry's directory, the volume root or the metadata database's
// directory, and by path it must lie outside the Block layout and the
// registry's directory. The default named explicitly is the default.
func (r *backupRegistry) ImageDir(dest string) (*os.File, error) {
	if dest == "" {
		return openPrivateSubdir(r.dir, imagesDirName)
	}
	if !adminapi.ValidBackupDestination(dest) {
		return nil, fmt.Errorf("%w: not a cleaned absolute path", ErrBackupDest)
	}
	root := r.c.Volume.path
	registryPath := filepath.Join(root, backupRootName)
	if dest == root || within(filepath.Join(root, "users"), dest) || (within(registryPath, dest) && dest != filepath.Join(registryPath, imagesDirName)) {
		return nil, fmt.Errorf("%w: inside the volume's own directories", ErrBackupDest)
	}
	dir, err := openAbsoluteDirectory(dest)
	if err != nil {
		return nil, fmt.Errorf("%w: destination is not a directory path free of symlinks: %s", ErrBackupDest, failureClass(err))
	}
	if err := ownerOnlyDirectory(dir); err != nil {
		dir.Close()
		if errors.Is(err, errNotOwnerOnly) {
			return nil, fmt.Errorf("%w: %v", ErrBackupDest, err)
		}
		return nil, fmt.Errorf("%w: destination not examined: %s", ErrBackupDest, failureClass(err))
	}
	alias, err := r.aliases(dir)
	if err != nil {
		dir.Close()
		return nil, fmt.Errorf("%w: destination not compared: %s", ErrBackupDest, failureClass(err))
	}
	if alias {
		dir.Close()
		return nil, fmt.Errorf("%w: destination is the registry's directory, the volume root or the metadata directory", ErrBackupDest)
	}
	return dir, nil
}

// imageDir is ImageDir's in-package name.
func (r *backupRegistry) imageDir(dest string) (*os.File, error) { return r.ImageDir(dest) }

// aliases reports whether dir is, by identity, the registry's directory, the
// volume root or the metadata database's directory, which catches a mount or
// a bind the path text does not show.
func (r *backupRegistry) aliases(dir *os.File) (bool, error) {
	st, err := dir.Stat()
	if err != nil {
		return false, err
	}
	for _, other := range []*os.File{r.dir, r.c.Volume.root} {
		ost, err := other.Stat()
		if err != nil {
			return false, err
		}
		if os.SameFile(st, ost) {
			return true, nil
		}
	}
	// The database's directory is resolved by path only here, for the
	// comparison; a directory that cannot be examined cannot be ruled out.
	dbDir, err := os.Stat(filepath.Dir(r.c.Store.path))
	if err != nil {
		return false, err
	}
	return os.SameFile(st, dbDir), nil
}

// openBackupStage creates the image in progress of id exclusively and
// privately below dir and syncs the directory, so recovery sees an abandoned
// stage. A name already present, a symlink included, is ErrBackupExists.
func openBackupStage(dir *os.File, id string) (*os.File, error) {
	if !validBackupID(id) {
		return nil, fmt.Errorf("%w: invalid backup identifier", ErrBackupInvalid)
	}
	f, err := fileAt(dir, backupStageName(id), syscall.O_RDWR|syscall.O_CREAT|syscall.O_EXCL, stageMode)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("%w: %s", ErrBackupExists, backupStageName(id))
		}
		return nil, fmt.Errorf("%w: stage not created: %s", ErrBackupInvalid, failureClass(err))
	}
	if err := dir.Sync(); err != nil {
		f.Close()
		return nil, fmt.Errorf("%w: directory not synced: %s", ErrBackupInvalid, failureClass(err))
	}
	return f, nil
}

// openNamedImage opens name below dir for reading and requires a regular
// file. A missing name is fs.ErrNotExist as itself; anything else at the
// name, a symlink, a directory or a device, is ErrBackupInvalid.
func openNamedImage(dir *os.File, name string) (*os.File, error) {
	f, err := fileAt(dir, name, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %s", ErrBackupInvalid, name, failureClass(err))
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%w: %s: %s", ErrBackupInvalid, name, failureClass(err))
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrBackupInvalid, name)
	}
	return f, nil
}

// openBackupImage opens the published image of id below dir.
func openBackupImage(dir *os.File, id string) (*os.File, error) {
	if !validBackupID(id) {
		return nil, fmt.Errorf("%w: invalid backup identifier", ErrBackupInvalid)
	}
	return openNamedImage(dir, backupImageName(id))
}

// hashImage reports the size and the SHA-256 of the whole content of f.
func hashImage(f *os.File) (size int64, sum string, err error) {
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	h := sha256.New()
	size, err = io.Copy(h, f)
	return size, hex.EncodeToString(h.Sum(nil)), err
}

// stageSidecars reports whether a rollback journal or a write-ahead log of
// the stage remains below dir: bytes may still be in one of them, so the
// stage is not the whole image.
func stageSidecars(dir *os.File, id string) (bool, error) {
	for _, suffix := range []string{"-journal", "-wal"} {
		_, present, err := entryStat(dir, backupStageName(id)+suffix)
		if err != nil {
			return false, err
		}
		if present {
			return true, nil
		}
	}
	return false, nil
}

// Publish turns the complete image in progress of id below dir into the
// published image: the stage's bytes are synced and it is made read-only,
// the final name is hard-linked to it, which fails rather than replace an
// existing name, the stage name is removed and the directory synced. A
// reader thus sees the stage, both names of one inode or the final name
// only, never a partial image, and a publication interrupted between the
// link and the removal completes here. The stage must be a non-empty regular
// file without a journal or log of its own, and its content is whatever the
// caller synced: the registry, not this step, judges it.
func (r *backupRegistry) Publish(dir *os.File, id string) error {
	if !validBackupID(id) {
		return fmt.Errorf("%w: invalid backup identifier", ErrBackupInvalid)
	}
	stage, final := backupStageName(id), backupImageName(id)
	f, err := openNamedImage(dir, stage)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s missing", ErrBackupInvalid, stage)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return fmt.Errorf("%w: %s not examined: %s", ErrBackupInvalid, stage, failureClass(err))
	}
	if st.Size() == 0 {
		return fmt.Errorf("%w: %s is empty", ErrBackupInvalid, stage)
	}
	if left, err := stageSidecars(dir, id); err != nil {
		return fmt.Errorf("%w: stage not examined: %s", ErrBackupInvalid, failureClass(err))
	} else if left {
		return fmt.Errorf("%w: stage still has a journal or log of its own", ErrBackupInvalid)
	}
	if err := errors.Join(f.Sync(), f.Chmod(os.FileMode(imageMode))); err != nil {
		return fmt.Errorf("%w: stage not made durable: %s", ErrBackupInvalid, failureClass(err))
	}
	if err := linkat(dir, stage, final); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%w: image not linked: %s", ErrBackupInvalid, failureClass(err))
		}
		// Both names of one inode: an earlier publication stopped between
		// the link and the removal.
		if same, err := sameInode(dir, stage, final); err != nil || !same {
			return fmt.Errorf("%w: %s", ErrBackupExists, final)
		}
	}
	if err := syscall.Unlinkat(int(dir.Fd()), stage); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: stage not removed: %s", ErrBackupInvalid, failureClass(err))
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("%w: directory not synced: %s", ErrBackupInvalid, failureClass(err))
	}
	return nil
}

// publish is Publish's in-package name.
func (r *backupRegistry) publish(dir *os.File, id string) error { return r.Publish(dir, id) }

// linkat links oldname to newname below dir without following oldname; an
// existing newname fails with EEXIST. The standard library has no wrapper
// that takes descriptors.
func linkat(dir *os.File, oldname, newname string) error {
	old, err := syscall.BytePtrFromString(oldname)
	if err != nil {
		return err
	}
	new, err := syscall.BytePtrFromString(newname)
	if err != nil {
		return err
	}
	fd := dir.Fd()
	_, _, errno := syscall.Syscall6(syscall.SYS_LINKAT, fd, uintptr(unsafe.Pointer(old)), fd, uintptr(unsafe.Pointer(new)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// sameInode reports whether two names below dir are one file.
func sameInode(dir *os.File, a, b string) (bool, error) {
	sa, pa, err := entryStat(dir, a)
	if err != nil || !pa {
		return false, err
	}
	sb, pb, err := entryStat(dir, b)
	if err != nil || !pb {
		return false, err
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino, nil
}

// removeStage removes the image in progress of id below dir when it is a
// regular file and syncs the directory; nothing else at the name is touched.
func removeStage(dir *os.File, id string) error {
	st, present, err := entryStat(dir, backupStageName(id))
	if err != nil {
		return err
	}
	if !present || st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return nil
	}
	if err := syscall.Unlinkat(int(dir.Fd()), backupStageName(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return dir.Sync()
}

// SnapshotBlockRefs streams the Blocks that the retained snapshots of the
// metadata in q depend on to yield, each once, in keyset pages of the index
// by object. q is the metadata database or an image of it, opened by the
// caller; one page is in memory at a time and a Block several snapshots
// share is yielded once. This is the reference set a backup records and the
// GC protection points it later becomes.
func SnapshotBlockRefs(ctx context.Context, q *sql.DB, yield func(storageKey, id string, size int64) error) error {
	const page = `SELECT storage_key, id, size_bytes FROM snapshot_objects WHERE kind=1 AND (storage_key, id) > (?, ?) ORDER BY storage_key, id LIMIT ?`
	var afterKey, afterID string
	for {
		rows, err := q.QueryContext(ctx, page, afterKey, afterID, backupRefPage)
		if err != nil {
			return err
		}
		read := 0
		for rows.Next() {
			var key, id string
			var size int64
			if err := rows.Scan(&key, &id, &size); err != nil {
				rows.Close()
				return err
			}
			read++
			if !validHex(key, 32) || !validHex(id, 64) || size <= 0 {
				rows.Close()
				return fmt.Errorf("%w: malformed snapshot reference", ErrBackupInvalid)
			}
			// A Block several snapshots share arrives in adjacent rows.
			if key == afterKey && id == afterID {
				continue
			}
			if err := yield(key, id, size); err != nil {
				rows.Close()
				return err
			}
			afterKey, afterID = key, id
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if read < backupRefPage {
			return nil
		}
	}
}
