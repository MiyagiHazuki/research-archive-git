package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"rag.local/nas/internal/config"
	"rag.local/nas/internal/redact"
	"rag.local/nas/pkg/adminapi"
)

// configCommand builds `ragctl config`: validate. Configuration files are
// checked entirely offline; no command here opens the admin socket.
func (c *cli) configCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use: "config", Short: c.t("config.command.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("config.subcommand_required")}
		},
	}
	cmd.AddCommand(c.configValidateCommand())
	return cmd
}

func (c *cli) configValidateCommand() *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "validate [--config <path>]",
		Short: c.t("config.validate.short"),
		Long:  c.t("config.validate.long", "path", config.DefaultPath),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.runConfigValidate(path, cmd.Flags().Changed("config"))
		},
	}
	cmd.Flags().StringVar(&path, "config", config.DefaultPath, c.t("config.validate.flag.config", "value", config.DefaultPath))
	return cmd
}

// configView is the --json rendering of a configuration; the interval is a Go
// duration string rather than a nanosecond count.
type configView struct {
	Socket                    string `json:"socket"`
	Database                  string `json:"database"`
	AdminGID                  string `json:"admin_gid"`
	HTTPSListen               string `json:"https_listen"`
	TLSCert                   string `json:"tls_cert"`
	TLSKey                    string `json:"tls_key"`
	DataDir                   string `json:"data_dir"`
	VolumeID                  string `json:"volume_id"`
	FilesystemUUID            string `json:"filesystem_uuid,omitempty"`
	MaintenanceBytesPerSecond int64  `json:"maintenance_bytes_per_second"`
	BackupInterval            string `json:"backup_interval"`
}

// configReport is what `config validate` returns: the file it looked at,
// whether the values came from that file ("file") or the built-in defaults
// ("defaults"), and the effective configuration.
type configReport struct {
	Path   string     `json:"path"`
	Source string     `json:"source"`
	Config configView `json:"config"`
}

func (c *cli) runConfigValidate(path string, explicit bool) error {
	if explicit && path == "" {
		return &failure{exitArgument, "invalid_argument", c.t("config.validate.path_required")}
	}
	cfg, err := config.Load(path)
	source := "file"
	if err != nil {
		// Only the implicit default path may be absent: ragd then runs on
		// its built-in defaults, so that is what gets validated and shown.
		if !explicit && errors.Is(err, fs.ErrNotExist) {
			cfg, source, err = config.Default(), "defaults", nil
		} else {
			return c.configFailure(path, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return c.configFailure(path, err)
	}
	// Project configuration into the public report only after validating the
	// real paths. JSON bypasses the text catalog and needs the same masking.
	report := configReport{Path: redact.Bearer(path), Source: source, Config: configView{
		Socket: redact.Bearer(cfg.Socket), Database: redact.Bearer(cfg.Database), AdminGID: cfg.AdminGID,
		HTTPSListen: redact.Bearer(cfg.HTTPSListen), TLSCert: redact.Bearer(cfg.TLSCert), TLSKey: redact.Bearer(cfg.TLSKey),
		DataDir: redact.Bearer(cfg.DataDir), VolumeID: cfg.VolumeID, FilesystemUUID: cfg.FilesystemUUID,
		MaintenanceBytesPerSecond: cfg.MaintenanceBytesPerSecond, BackupInterval: cfg.BackupInterval.String(),
	}}
	if c.asJSON {
		return c.writeJSON(adminapi.Envelope[configReport]{OK: true, Data: &report})
	}
	return c.printConfig(report)
}

// configFailure maps a Load or Validate error to an exit code: permission
// problems are 3, everything else about the file or its content is an
// argument error. Each message is one whole diagnostic in the selected
// language, rendered from the error's classification and its raw path, limit
// or errno: a file failure is never quoted inside another sentence. Problems
// ride along as JSON details, worded like the message; their line, column and
// code are the same in every language. Neither form quotes file content.
func (c *cli) configFailure(path string, err error) error {
	f := &failure{exit: exitArgument, code: "invalid_config"}
	var p config.Problems
	var e *config.LoadError
	switch {
	case errors.As(err, &p):
		// The heading names the file; each problem is then a complete line of
		// its own beneath it, rendered separately.
		f.message = c.t("config.validate.failed", "path", path) + "\n" + p.Text(c.lang)
		return &detailFailure{failure: f, details: map[string]any{"problems": p.Render(c.lang)}}
	case errors.Is(err, fs.ErrPermission):
		return &failure{exitPermission, "permission_denied", c.t("config.validate.permission_denied", "path", path)}
	case errors.Is(err, fs.ErrNotExist):
		f.message = c.t("config.validate.missing", "path", path)
	case errors.As(err, &e):
		f.message = e.Text(c.lang)
	default:
		f.message = c.t("config.error.unknown")
	}
	return f
}

// printConfig writes the report one catalog sentence per line, each filled
// from raw values only: an unset database or admin GID selects the sentence
// that says so, and the interval line words its units itself from the same
// components cli.time.duration uses (see humanDuration), so no line receives
// another rendered message as a parameter.
func (c *cli) printConfig(r configReport) error {
	status := c.t("config.report.ok", "path", r.Path)
	if r.Source == "defaults" {
		status = c.t("config.report.defaults", "path", r.Path)
	}
	database, gid := c.t("config.report.database", "value", r.Config.Database), c.t("config.report.admin_gid", "value", r.Config.AdminGID)
	if r.Config.Database == "" {
		database = c.t("config.report.database_default")
	}
	if r.Config.AdminGID == "" {
		gid = c.t("config.report.gid_default")
	}
	interval, err := c.intervalLine(r.Config.BackupInterval)
	if err != nil {
		return err
	}
	for _, line := range []string{
		status,
		c.t("config.report.socket", "value", r.Config.Socket),
		database,
		gid,
		c.t("config.report.https", "listen", r.Config.HTTPSListen, "cert", r.Config.TLSCert, "key", r.Config.TLSKey),
		c.t("config.report.volume", "dir", r.Config.DataDir, "id", r.Config.VolumeID, "uuid", r.Config.FilesystemUUID),
		c.t("config.report.rate", "value", r.Config.MaintenanceBytesPerSecond),
		interval,
	} {
		if err := c.printLine(line); err != nil {
			return err
		}
	}
	return nil
}

// intervalLine words the backup interval as one sentence whose template owns
// the units, keeping the fraction of a second the configuration accepts. The
// report holds the Go duration string that --json shows, so it is parsed
// back here; a value that does not parse is shown as it is. The components
// are those of cli.time.duration; a template may end a component another can
// follow with its separator, hence the right trim.
func (c *cli) intervalLine(s string) (string, error) {
	d, err := time.ParseDuration(s)
	if err != nil {
		return c.t("config.report.interval_raw", "value", s), nil
	}
	if d < 0 {
		d = 0
	}
	secs := d % time.Minute
	seconds := strconv.FormatInt(int64(secs/time.Second), 10)
	if frac := secs % time.Second; frac != 0 {
		seconds += "." + strings.TrimRight(fmt.Sprintf("%09d", frac), "0")
	}
	return strings.TrimRight(c.t("config.report.interval",
		"hours", int64(d/time.Hour), "has_hours", d >= time.Hour,
		"minutes", int64(d%time.Hour/time.Minute), "has_minutes", d%time.Hour >= time.Minute,
		"seconds", seconds, "has_seconds", secs != 0,
		"zero", d == 0), " "), nil
}
