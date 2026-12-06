//go:build linux

package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// The marker name versions the physical layout independently of the object
// hash format and SQLite schema. An unsupported layout has no matching marker.
const VolumeMarker = ".rag-volume-v1-id"

var ErrVolume = errors.New("invalid NAS data volume")
var ErrBusyBlock = errors.New("object currently has a writer")

// Volume holds a descriptor to the verified mount, rather than repeatedly
// resolving a configurable absolute path while users stream data.
type Volume struct {
	root           *os.File
	path           string // original verified path; maintenance compares it to the open inode
	id             string
	uuid           string // filesystem UUID the device behind root must carry; empty when the marker alone admits the volume
	mu             sync.Mutex
	writing        map[string]bool
	capacity       sync.Mutex // serializes sampling, extent allocation and cleanup; never held while streaming
	allocated      map[extentKey]int64
	backupReserved map[uint64]uint64 // by device; protected by capacity, restored by releasing the job's hold
}

func validHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// OpenVolume refuses to initialize an absent mount. The operator provisions the
// marker once on the intended filesystem; ragd never creates it implicitly.
func OpenVolume(path, id string) (*Volume, error) {
	return OpenVolumeChecked(path, id, "")
}

// OpenVolumeChecked is OpenVolume with an optional filesystem UUID check.
// When uuid is set, the device the kernel names for the open root descriptor
// must be one udev recorded that UUID for, before the marker is read and the
// volume admitted, so a marker copied onto another filesystem is refused
// however valid it looks; the check is repeated whenever maintenance and the
// doctor re-read the marker. Nothing is written to the volume here.
func OpenVolumeChecked(path, id, uuid string) (*Volume, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || !validHex(id, 32) || (uuid != "" && !validUUID(uuid)) {
		return nil, ErrVolume
	}
	root, err := openAbsoluteDirectory(path)
	if err != nil {
		return nil, fmt.Errorf("open data directory: %w", err)
	}
	fail := func(err error) (*Volume, error) { root.Close(); return nil, err }
	if err = privateDirectory(root); err != nil {
		return fail(err)
	}
	if uuid != "" {
		if state, err := CheckFilesystemUUID(UdevDataDir, root, uuid); err != nil {
			return fail(fmt.Errorf("%s: %w", state, err))
		}
	}
	marker, err := fileAt(root, VolumeMarker, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fail(fmt.Errorf("open data volume marker: %w", err))
	}
	defer marker.Close()
	st, err := marker.Stat()
	if err != nil {
		return fail(err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() < 32 || st.Size() > 33 {
		return fail(ErrVolume)
	}
	raw, err := io.ReadAll(io.LimitReader(marker, 34))
	if err != nil {
		return fail(err)
	}
	if string(raw) != id && string(raw) != id+"\n" {
		return fail(ErrVolume)
	}
	// Lock the stable root inode. Two daemons with different metadata DBs must
	// not garbage-collect or admit concurrent writes onto the same volume.
	if err = syscall.Flock(int(root.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fail(fmt.Errorf("lock data volume: %w", err))
	}
	return &Volume{root: root, path: path, id: id, uuid: uuid, writing: make(map[string]bool), allocated: make(map[extentKey]int64)}, nil
}

func (v *Volume) Close() error { return v.root.Close() }

func openAbsoluteDirectory(path string) (*os.File, error) {
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	current := os.NewFile(uintptr(fd), "/")
	for _, part := range strings.Split(path[1:], "/") {
		next, err := fileAt(current, part, syscall.O_DIRECTORY|syscall.O_RDONLY, 0)
		current.Close()
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

func privateDirectory(dir *os.File) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || st.Mode&0022 != 0 || uint32(os.Geteuid()) != st.Uid {
		return ErrVolume
	}
	return nil
}

// All names passed to fileAt are single validated or program-generated components.
func fileAt(parent *os.File, name string, flags int, mode uint32) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return nil, ErrVolume
	}
	fd, err := syscall.Openat(int(parent.Fd()), name, flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, mode)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Open and optionally create a verified leaf's parent by descriptor. Sync the
// parent even on EEXIST: a previous operation may have failed before its sync.
func (v *Volume) blockDir(ownerKey, id string, create bool) (*os.File, error) {
	if !validHex(ownerKey, 32) || !validHex(id, 64) {
		return nil, ErrVolume
	}
	current := v.root
	for _, name := range []string{"users", ownerKey, "blocks", id[:2]} {
		opener := func() (*os.File, error) {
			if create {
				if err := syscall.Mkdirat(int(current.Fd()), name, 0700); err != nil && !errors.Is(err, syscall.EEXIST) {
					return nil, err
				}
				if err := current.Sync(); err != nil {
					return nil, err
				}
			}
			next, err := fileAt(current, name, syscall.O_DIRECTORY|syscall.O_RDONLY, 0)
			if err != nil {
				return nil, err
			}
			if err := privateDirectory(next); err != nil {
				next.Close()
				return nil, err
			}
			return next, nil
		}
		next, err := opener()
		if current != v.root {
			current.Close()
		}
		if err != nil {
			return nil, err
		}
		current = next
	}
	return current, nil
}

// Allocatable returns availability for the unprivileged daemon, in bytes.
func (v *Volume) Allocatable() (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(int(v.root.Fd()), &st); err != nil {
		return 0, err
	}
	unit := st.Frsize
	if unit <= 0 {
		unit = st.Bsize
	}
	if unit <= 0 || st.Bavail > ^uint64(0)/uint64(unit) {
		return 0, ErrVolume
	}
	return st.Bavail * uint64(unit), nil
}
