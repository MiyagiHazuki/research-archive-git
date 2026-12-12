// Command ragd is the Research Archive Git server daemon.
//
// The daemon owns the SQLite metadata database and serves local management requests.
// ragd runs in the foreground until SIGINT or SIGTERM, then removes the
// socket it created and exits 0. Help and command-line diagnostics follow the
// system locale. A flag the parser refuses exits 2; a configuration problem
// or a positional argument exits 1 before anything is opened; a startup
// failure exits 1 with a classified message and a record that names the
// condition, the paths and the errno, never the underlying error text.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"rag.local/nas/internal/admin"
	"rag.local/nas/internal/adminsocket"
	"rag.local/nas/internal/auth"
	"rag.local/nas/internal/config"
	"rag.local/nas/internal/httpapi"
	"rag.local/nas/internal/storage"
	"rag.local/nas/internal/transfer"
)

func main() {
	configureGoMemory()
	lang := systemLanguage()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: logAttr}))
	slog.SetDefault(logger)
	cfg, err := settings(os.Args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		writeUsage(os.Stdout, lang)
		return
	case err != nil:
		os.Exit(refuse(err, lang, logger))
	}
	if err := serve(cfg); err != nil {
		report(lang, logger, err)
		os.Exit(1)
	}
}

// report writes the foreground diagnostic of a failure in the reader's
// language, then the record operators and tests read: the stable event and
// the classified code with its safe values. Nothing of the underlying error
// is logged; its errno class is all a record may add.
func report(lang string, logger *slog.Logger, err error) {
	var e *startupError
	if errors.As(err, &e) {
		fmt.Fprintln(os.Stderr, text(lang, e.code, e.args...))
		logger.Error("ragd stopped with an error", e.attrs()...)
		return
	}
	fmt.Fprintln(os.Stderr, text(lang, "daemon.error.stopped"))
	attrs := []any{"code", "daemon.error.stopped"}
	if c := causeOf(err); c.errno != 0 {
		attrs = append(attrs, "cause", c.class, "errno", c.errno)
	}
	logger.Error("ragd stopped with an error", attrs...)
}

func serve(cfg config.Config) error {
	gid, err := adminsocket.ResolveAdminGID(cfg.AdminGID)
	if err != nil {
		return adminGroupFailure(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if cfg.Database == "" {
		if cfg.Database, err = defaultDatabase(); err != nil {
			return err
		}
	}
	if err := storage.LimitSQLiteMemory(ctx); err != nil {
		return metadataFailure(cfg.Database, err)
	}
	store, err := storage.OpenDaemon(ctx, cfg.Database)
	if err != nil {
		return metadataFailure(cfg.Database, err)
	}
	defer store.Close()
	tokens := auth.NewTokens(store, nil)
	var volume *storage.Volume
	var pushes []httpapi.Pushes
	var runners []runner
	if cfg.DataDir != "" {
		volume, err = storage.OpenVolumeChecked(cfg.DataDir, cfg.VolumeID, cfg.FilesystemUUID)
		if err != nil {
			return volumeFailure(cfg.DataDir, err)
		}
		defer volume.Close()
		if err := store.BindVolume(ctx, volume); err != nil {
			if errors.Is(err, storage.ErrVolume) {
				return fail("daemon.error.volume_binding_mismatch", err, "path", cfg.DataDir, "id", cfg.VolumeID)
			}
			return recoveryFailure("volume_binding", err)
		}
	}
	catalog := storage.Catalog{Store: store, Volume: volume}
	m := newMaintenance(catalog, cfg.Socket, gid, cfg.MaintenanceBytesPerSecond, cfg.BackupInterval)
	if err := catalog.RecoverRestoreStage(ctx); err != nil {
		return recoveryFailure("restore_stage", err)
	}
	if err := store.ReplayRestoreAudit(ctx); err != nil {
		return recoveryFailure("restore_audit", err)
	}
	if volume != nil {
		if err := catalog.RecoverBackupPins(ctx); err != nil {
			return recoveryFailure("backup_pins", err)
		}
		if err := catalog.RecoverBackupJobs(ctx, cfg.BackupInterval); err != nil {
			return recoveryFailure("backup_jobs", err)
		}
		runners = append(runners, runner{"backups", m.scheduleBackups})
	}
	m.jobs.Logger = slog.Default()
	if err := m.jobs.Recover(ctx); err != nil {
		return recoveryFailure("jobs", err)
	}
	// A metadata-only restart is safe if nothing awaits a durable unlink.
	// RecoverGC checks for claims before requiring the bound volume.
	if err := catalog.RecoverGC(ctx); err != nil {
		return recoveryFailure("collection", err)
	}
	coord := transfer.New(store, volume)
	coord.BackgroundAdmission = m.admission.Enter
	if err := coord.Recover(ctx); err != nil {
		return recoveryFailure("transfers", err)
	}
	if volume != nil {
		pushes = append(pushes, coord)
	}
	runners = append(runners, runner{"transfers", coord.Run})
	svc := admin.NewService(admin.Options{AdminGID: gid, Users: store, Tokens: tokens, Operations: coord, Maintenance: m})
	svc.Observe(store, m.status)
	srv, err := adminsocket.New(adminsocket.Config{SocketPath: cfg.Socket, AdminGID: gid, Admission: m.admission}, svc)
	if err != nil {
		return fail("daemon.error.socket_unavailable", err, "path", cfg.Socket)
	}
	remote := httpapi.TLSConfig{Address: cfg.HTTPSListen, CertFile: cfg.TLSCert, KeyFile: cfg.TLSKey}
	https, err := httpapi.Listen(remote, httpapi.WithAdmission(m.admission, httpapi.NewManaged(tokens, store, coord, pushes...)))
	if err != nil {
		return listenFailure(cfg, err)
	}
	m.remote = https
	if https != nil {
		runners = append(runners, runner{"https", https.Run})
	}
	runners = append(runners, runner{"socket", srv.Run})
	return supervise(ctx, cfg, gid, runners, m.jobs.Shutdown)
}

// recoveryFailure names the startup step that could not be recovered: the
// record keeps the stable code and the step's name, and the catalog words
// the step's whole sentence. Nothing of the underlying error is repeated.
func recoveryFailure(step string, err error) error {
	return fail("daemon.error.recovery_failed", err, "stage", stage(step))
}

// runner is a component that serves until the context is cancelled.
type runner struct {
	name string
	run  func(context.Context) error
}

// supervise runs every component until one returns, then cancels the others
// and waits for each to finish its current bounded operation. A component
// that fails while nothing else has stopped the daemon names the refusal.
func supervise(ctx context.Context, cfg config.Config, gid uint32, runners []runner, shutdown func(context.Context) error) error {
	group, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		name string
		err  error
	}
	finished := make(chan outcome, len(runners))
	for _, r := range runners {
		go func() { finished <- outcome{r.name, r.run(group)} }()
	}
	var result error
	for range runners {
		o := <-finished
		if result == nil && group.Err() == nil && o.err != nil {
			o.err = runnerFailure(cfg, gid, o.name, o.err)
		}
		result = errors.Join(result, o.err)
		cancel()
	}
	// Keep the verified volume descriptor and metadata lock until every job
	// has finished its current bounded operation and recorded its outcome.
	return errors.Join(result, shutdown(context.Background()))
}

// runnerFailure classifies the component that brought the daemon down by
// itself: the admin socket and the HTTPS listener are the ones an operator
// acts on.
func runnerFailure(cfg config.Config, gid uint32, name string, err error) error {
	switch name {
	case "socket":
		return socketFailure(cfg, gid, err)
	case "https":
		return fail("daemon.error.https_stopped", err, "address", cfg.HTTPSListen, "cause", causeOf(err))
	}
	return err
}

// adminGroupFailure classifies the admin group lookup: a missing group is
// the operator's to create or to name with --admin-gid.
func adminGroupFailure(err error) error {
	var unknown user.UnknownGroupError
	var number *strconv.NumError
	switch {
	case errors.As(err, &unknown):
		return fail("daemon.error.admin_group_missing", err, "group", adminsocket.DefaultAdminGroup)
	case errors.As(err, &number):
		return fail("daemon.error.admin_gid_invalid", err)
	}
	return fail("daemon.error.admin_group_failed", err, "group", adminsocket.DefaultAdminGroup, "cause", causeOf(err))
}

// metadataFailure separates a second daemon from an operating system failure
// on the path and from the metadata file's own rules. The rules are read back
// from the filesystem so the refusal names the directory or the file; the
// listener's checks remain the authority.
func metadataFailure(path string, err error) error {
	var errno syscall.Errno
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return fail("daemon.error.metadata_in_use", err, "path", path)
	case errors.As(err, &errno):
		return fail("daemon.error.metadata_failed", err, "path", path, "cause", causeOf(err))
	}
	dir := filepath.Dir(path)
	if info, statErr := os.Stat(dir); statErr == nil && (!info.IsDir() || info.Mode().Perm()&0o022 != 0) {
		return fail("daemon.error.metadata_directory", err, "path", path, "dir", dir, "mode", octal(info.Mode()))
	}
	for _, p := range []string{path, path + ".lock"} {
		if info, statErr := os.Lstat(p); statErr == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
			return fail("daemon.error.metadata_file", err, "path", p, "mode", octal(info.Mode()))
		}
	}
	return fail("daemon.error.metadata_refused", err, "path", path)
}

// volumeCauses are the device states a configured filesystem UUID refuses a
// volume in, by the sentinel the storage package wraps with the state.
var volumeCauses = []struct {
	state    string
	sentinel error
}{
	{storage.VolumeUUIDMismatch, storage.ErrUUIDMismatch},
	{storage.VolumeUUIDUnknown, storage.ErrUUIDUnknown},
	{storage.VolumeUUIDUnknown, storage.ErrUdevRecord},
	{storage.VolumeDeviceMissing, storage.ErrDeviceMissing},
	{storage.VolumeDeviceUnreadable, storage.ErrDeviceUnreadable},
	{storage.VolumeDeviceInsecure, storage.ErrDeviceInsecure},
}

// volumeFailure names the device state the volume was refused in when the
// filesystem check says, and otherwise whether the directory, its marker or
// its lock failed. A device state is all the UUID refusal repeats: the data
// directory, the configured UUID and the udev record never reach a log.
func volumeFailure(path string, err error) error {
	for _, c := range volumeCauses {
		if errors.Is(err, c.sentinel) {
			return fail("daemon.error.volume_refused", err, "state", c.state)
		}
	}
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return fail("daemon.error.volume_in_use", err, "path", path)
	case errors.Is(err, storage.ErrVolume):
		return fail("daemon.error.volume_invalid", err, "path", path)
	}
	return fail("daemon.error.volume_failed", err, "path", path, "cause", causeOf(err))
}

// socketFailure classifies the admin socket's refusal. The listener reports
// an existing path and its directory rules as plain sentences, so the facts
// are read back here: the path, and each directory up to / the way the
// listener checks them. The listener stays the authority; this only names
// what it refused.
func socketFailure(cfg config.Config, gid uint32, err error) error {
	path := cfg.Socket
	if _, statErr := os.Lstat(path); statErr == nil {
		return fail("daemon.error.socket_exists", err, "path", path)
	}
	var op *net.OpError
	var pathErr *os.PathError
	var errno syscall.Errno
	switch {
	case errors.As(err, &op):
		return fail("daemon.error.socket_failed", err, "path", path, "cause", causeOf(err))
	case errors.As(err, &pathErr) && pathErr.Op == "lchown":
		return fail("daemon.error.socket_group", err, "path", path, "gid", gid)
	case errors.As(err, &errno):
		return fail("daemon.error.socket_failed", err, "path", path, "cause", causeOf(err))
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, statErr := os.Lstat(dir)
		if statErr != nil {
			break
		}
		st := info.Sys().(*syscall.Stat_t)
		switch {
		case !info.IsDir():
			return fail("daemon.error.socket_directory", err, "path", path, "dir", dir)
		case st.Uid != 0 && int(st.Uid) != os.Geteuid():
			return fail("daemon.error.socket_owner", err, "path", path, "dir", dir, "uid", int(st.Uid))
		case info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0:
			return fail("daemon.error.socket_directory_writable", err, "path", path, "dir", dir, "mode", octal(info.Mode()))
		}
		if dir == "/" {
			break
		}
	}
	return fail("daemon.error.socket_unavailable", err, "path", path)
}

// listenFailure separates an unreadable certificate or key from material
// that cannot be used, and a listener the system refuses.
func listenFailure(cfg config.Config, err error) error {
	var path *os.PathError
	var op *net.OpError
	switch {
	case errors.As(err, &path):
		return fail("daemon.error.tls_unreadable", err, "cert", cfg.TLSCert, "key", cfg.TLSKey)
	case errors.As(err, &op):
		return fail("daemon.error.https_listen_failed", err, "address", cfg.HTTPSListen, "cause", causeOf(err))
	}
	return fail("daemon.error.tls_invalid", err, "cert", cfg.TLSCert, "key", cfg.TLSKey)
}

func defaultDatabase() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fail("daemon.error.state_dir_unresolved", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	dir := filepath.Join(base, "ragd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fail("daemon.error.directory_failed", err, "path", dir, "cause", causeOf(err))
	}
	return filepath.Join(dir, "metadata.sqlite"), nil
}
