//go:build linux

package storage

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// UdevDataDir is where udev, running as root, keeps one record per device it
// has processed: b<major>:<minor> for a block device, holding the properties
// its rules derived, ID_FS_UUID among them. The record is written once the
// device is processed, which systemd has every mount wait for. ragd only
// reads it: no program is run and nothing is written, so the check works
// under PrivateDevices=yes, which hides /dev but leaves /run readable.
const UdevDataDir = "/run/udev/data"

// Bounds of one record, which udev writes as short KEY:value lines ended by
// a newline: a filesystem UUID is at most 36 bytes and a record is a few
// dozen lines. Anything longer is not a record udev wrote.
const (
	maxUdevLine   = 4096
	maxUdevRecord = 64 << 10
)

// The reasons a device check refuses a volume. Each is a cause of ErrVolume
// and corresponds to a state the doctor and the maintenance gate report.
var (
	ErrDeviceMissing    = &volumeCause{"udev has no record for the device holding the data volume"}
	ErrDeviceUnreadable = &volumeCause{"the udev record of the device holding the data volume cannot be read"}
	ErrDeviceInsecure   = &volumeCause{"the udev record of the device holding the data volume is not root-owned and private"}
	ErrUdevRecord       = &volumeCause{"malformed udev device record"}
	ErrUUIDUnknown      = &volumeCause{"the udev record names no single canonical filesystem UUID"}
	ErrUUIDMismatch     = &volumeCause{"the filesystem UUID of the data volume's device differs from the configured one"}
)

// volumeCause is one reason the device check refused a volume: Error is the
// text the operator reads and Unwrap makes errors.Is match ErrVolume as well.
type volumeCause struct{ text string }

func (c *volumeCause) Error() string { return c.text }

func (c *volumeCause) Unwrap() error { return ErrVolume }

// CheckFilesystemUUID reports whether udev's database under dataDir vouches
// that the filesystem holding dir carries the UUID want. The device is the
// one the kernel names for the open descriptor, the st_dev of dir, never the
// path or a mount-table entry: the record is dataDir/b<major>:<minor>. The
// state is VolumeOK when the record names want. Otherwise it is the state
// that refused the volume and err a cause of ErrVolume that also reaches the
// operating-system error when there is one: device_missing when there is no
// record (no udev, or a filesystem on no block device it processed: tmpfs,
// NFS, overlay, a btrfs subvolume), device_unreadable when it cannot be
// opened or read, device_insecure when the database directory or the record
// is not root's or writable by others, uuid_unknown when the record is
// malformed or names no single canonical lowercase UUID, and uuid_mismatch
// when it names another. The daemon passes UdevDataDir.
func CheckFilesystemUUID(dataDir string, dir *os.File, want string) (state string, err error) {
	_, uuid, state, err := deviceRecord(dataDir, dir)
	if err != nil {
		return state, err
	}
	if uuid != want {
		return VolumeUUIDMismatch, ErrUUIDMismatch
	}
	return VolumeOK, nil
}

// deviceRecord reads udev's record for the device the kernel names for dir:
// the record's name b<major>:<minor>, the canonical filesystem UUID it
// holds, and VolumeOK, or the state and error that refused it.
func deviceRecord(dataDir string, dir *os.File) (device, uuid, state string, err error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &st); err != nil {
		return "", "", VolumeDeviceUnreadable, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
	}
	device = deviceName(&st)
	record, err := readUdevRecord(dataDir, device)
	if err != nil {
		return device, "", recordState(err), err
	}
	uuid, err = UdevFilesystemUUID(record)
	if err != nil {
		return device, "", VolumeUUIDUnknown, err
	}
	return device, uuid, VolumeOK, nil
}

// recordState is the volume state of a record that could not be read.
func recordState(err error) string {
	switch {
	case errors.Is(err, ErrDeviceMissing):
		return VolumeDeviceMissing
	case errors.Is(err, ErrDeviceInsecure):
		return VolumeDeviceInsecure
	case errors.Is(err, ErrUdevRecord), errors.Is(err, ErrUUIDUnknown):
		return VolumeUUIDUnknown
	}
	return VolumeDeviceUnreadable
}

// errnoCause is the operating-system error in err's chain, or nil when the
// refusal is a rule rather than an I/O failure: a report names the state and
// at most this errno, never the record or its path.
func errnoCause(err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return nil
}

// UdevFilesystemUUID returns the ID_FS_UUID of one udev device record, the
// bytes of /run/udev/data/b<major>:<minor> as udev wrote them: KEY:value
// lines ended by a newline, one key letter each, E:KEY=VALUE carrying the
// properties. The record must name ID_FS_UUID exactly once, in the canonical
// lowercase form blkid reports for an ext4, XFS or LUKS filesystem. A line
// without its separator, a line or a record beyond the bounds, a record not
// ended by a newline, a second ID_FS_UUID or a value of another form is
// refused with a cause of ErrVolume, so a record that is truncated, corrupt
// or of another form never vouches for a volume. An empty record is one udev
// writes for a device without properties and names no UUID. Other keys and
// properties are skipped, as udev's own reader skips them.
func UdevFilesystemUUID(record []byte) (string, error) {
	if len(record) > maxUdevRecord {
		return "", fmt.Errorf("%w: %d bytes", ErrUdevRecord, len(record))
	}
	if len(record) > 0 && record[len(record)-1] != '\n' {
		return "", fmt.Errorf("%w: not ended by a newline", ErrUdevRecord)
	}
	uuid, seen := "", false
	for len(record) > 0 {
		line := record
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line, record = line[:i], record[i+1:]
		}
		if len(line) > maxUdevLine {
			return "", fmt.Errorf("%w: line of %d bytes", ErrUdevRecord, len(line))
		}
		if len(line) < 2 || line[1] != ':' {
			return "", fmt.Errorf("%w: line without a key", ErrUdevRecord)
		}
		if line[0] != 'E' {
			continue
		}
		name, value, ok := strings.Cut(string(line[2:]), "=")
		if !ok || name != "ID_FS_UUID" {
			continue
		}
		if seen {
			return "", fmt.Errorf("%w: ID_FS_UUID appears twice", ErrUUIDUnknown)
		}
		uuid, seen = value, true
	}
	if !seen {
		return "", fmt.Errorf("%w: ID_FS_UUID is absent", ErrUUIDUnknown)
	}
	if !validUUID(uuid) {
		return "", fmt.Errorf("%w: ID_FS_UUID is not canonical", ErrUUIDUnknown)
	}
	return uuid, nil
}

// readUdevRecord opens udev's record name below dataDir without following a
// symlink and reads it whole. The database directory must be root's and not
// writable by others, as udev leaves /run/udev/data, and so must the record,
// a regular file: a record another account could write vouches for nothing.
func readUdevRecord(dataDir, name string) ([]byte, error) {
	data, err := openAbsoluteDirectory(dataDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w (no database): %w", ErrDeviceMissing, err)
		}
		return nil, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
	}
	defer data.Close()
	if ok, err := rootDirectory(data); !ok {
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
		}
		return nil, fmt.Errorf("%w (%s)", ErrDeviceInsecure, "database directory")
	}
	f, err := fileAt(data, name, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", ErrDeviceMissing, err)
		}
		return nil, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Mode&0022 != 0 || st.Uid != 0 {
		return nil, fmt.Errorf("%w (%s)", ErrDeviceInsecure, "record")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxUdevRecord+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDeviceUnreadable, err)
	}
	if len(raw) > maxUdevRecord {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrUdevRecord, maxUdevRecord)
	}
	return raw, nil
}

// rootDirectory requires a directory root owns that group and others cannot
// write, as udev leaves /run/udev/data: one another account could write
// could hold a record of its own making.
func rootDirectory(dir *os.File) (ok bool, err error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(dir.Fd()), &st); err != nil {
		return false, err
	}
	return st.Mode&syscall.S_IFMT == syscall.S_IFDIR && st.Mode&0022 == 0 && st.Uid == 0, nil
}

// deviceName is udev's record name for the device the kernel reports for a
// file: b<major>:<minor>, the two numbers glibc's major() and minor() read
// from st_dev, as udev writes them.
func deviceName(st *syscall.Stat_t) string {
	dev := uint64(st.Dev)
	major := (dev>>8)&0xfff | uint64(uint32(dev>>32)&^uint32(0xfff))
	minor := dev&0xff | uint64(uint32(dev>>12)&^uint32(0xff))
	return "b" + strconv.FormatUint(major, 10) + ":" + strconv.FormatUint(minor, 10)
}

// validUUID accepts the canonical form blkid reports for an ext4, XFS or
// LUKS filesystem and udev stores as ID_FS_UUID: 32 lowercase hex digits in
// the 8-4-4-4-12 groups. config mirrors it.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if s[i] != '-' {
				return false
			}
		case '0' <= s[i] && s[i] <= '9' || 'a' <= s[i] && s[i] <= 'f':
		default:
			return false
		}
	}
	return true
}
