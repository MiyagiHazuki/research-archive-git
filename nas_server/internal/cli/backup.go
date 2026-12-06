package cli

import (
	"encoding/json"
	"strconv"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// Bounds of a backup listing, mirroring admin.DefaultBackupLimit and
// admin.MaxBackupLimit.
const (
	defaultBackupLimit = 100
	maxBackupLimit     = 200
)

// backupReady is the only state an image has in a verify or a restore
// preview; the daemon refuses any other image with backup_invalid instead.
const backupReady = "ready"

// backupCommand builds `ragctl backup`: meta, list, verify and restore.
func (c *cli) backupCommand() *cobra.Command {
	backup := &cobra.Command{
		Use: "backup", Short: c.t("cli.backup.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.backup.subcommand_required")}
		},
	}
	backup.AddCommand(c.backupMetaCommand(), c.backupListCommand(), c.backupVerifyCommand(), c.backupRestoreCommand())
	return backup
}

// backupMetaCommand starts an asynchronous metadata backup. The job's ID is
// the backup's; a custom destination is the daemon's to check and, as a
// fact of the request, only tells the sentence that it is custom: the path
// never reaches the text output, the audit trail or the log.
func (c *cli) backupMetaCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{
		Use: "meta [--dest <dir>]", Short: c.t("cli.backup.meta.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("dest") && !adminapi.ValidBackupDestination(req.Dest) {
				return c.invalidDest()
			}
			return c.runMaintenance(cmd, "backup.meta", req, "")
		},
	}
	cmd.Flags().StringVar(&req.Dest, "dest", "", c.t("cli.backup.meta.flag.dest"))
	return cmd
}

// backupListCommand lists backups newest first; --after continues after the
// cursor a previous page returned.
func (c *cli) backupListCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	var limit string
	cmd := &cobra.Command{
		Use: "list [--after <backup_id>] [--limit <n>]", Short: c.t("cli.backup.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			n, err := strconv.Atoi(limit)
			if err != nil || n < 1 || n > maxBackupLimit {
				return &failure{exitArgument, "invalid_limit", c.t("cli.maintenance.error.invalid_limit", "max", maxBackupLimit, "limit", limit)}
			}
			req.Limit = n
			header := c.t("cli.backup.list.header.all", "action", "backup.list")
			if cmd.Flags().Changed("after") {
				if err := c.checkBackupID(req.After); err != nil {
					return err
				}
				header = c.t("cli.backup.list.header.after", "action", "backup.list", "after", req.After)
			}
			return c.runMaintenance(cmd, "backup.list", req, header)
		},
	}
	cmd.Flags().StringVar(&req.After, "after", "", c.t("cli.backup.list.flag.after"))
	cmd.Flags().StringVar(&limit, "limit", strconv.Itoa(defaultBackupLimit), c.t("cli.backup.list.flag.limit", "max", maxBackupLimit, "value", defaultBackupLimit))
	return cmd
}

func (c *cli) backupVerifyCommand() *cobra.Command {
	return &cobra.Command{
		Use: "verify <backup_id>", Short: c.t("cli.backup.verify.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := c.checkBackupID(args[0]); err != nil {
				return err
			}
			return c.runMaintenance(cmd, "backup.verify", adminapi.MaintenanceRequest{Backup: args[0]}, c.headerLine("backup.verify", args[0]))
		},
	}
}

func (c *cli) backupRestoreCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{Use: "restore <backup_id> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationCheck(cmd, &req.DryRun, &req.Confirm)
	cmd.Short = c.t("cli.backup.restore.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := c.checkBackupID(args[0]); err != nil {
			return err
		}
		req.Backup = args[0]
		if err := check(); err != nil {
			return err
		}
		return c.runMaintenance(cmd, "backup.restore", req, "")
	}
	return cmd
}

// backupLines renders the reply of one backup action as text. The reply must
// echo the request: a verify and a restore preview describe the backup named
// in the ready state, a confirmed restore and a backup start are jobs of
// that action, and a listing's cursor is a backup identifier or absent.
func (c *cli) backupLines(action string, req adminapi.MaintenanceRequest, header string, data json.RawMessage) ([]string, error) {
	switch action {
	case "backup.list":
		var page adminapi.BackupPage
		if c.decodeOnce(data, &page) != nil || page.Backups == nil || page.Next != "" && !validBackupID(page.Next) {
			return nil, c.invalidMaintenanceResponse()
		}
		lines := []string{header}
		if len(page.Backups) == 0 {
			lines = append(lines, c.t("cli.backup.list.empty"))
		}
		for _, b := range page.Backups {
			if !validBackupInfo(b) {
				return nil, c.invalidMaintenanceResponse()
			}
			lines = append(lines, c.backupLine(b))
		}
		if page.Next != "" {
			lines = append(lines, c.t("cli.backup.list.next", "next", page.Next))
		}
		return lines, nil
	case "backup.verify":
		b, err := c.oneBackup(data, req.Backup)
		if err != nil {
			return nil, err
		}
		return []string{header, c.backupLine(b)}, nil
	case "backup.restore":
		if req.DryRun {
			b, err := c.oneBackup(data, req.Backup)
			if err != nil {
				return nil, err
			}
			return []string{c.previewBackup(action, req.Backup, b)}, nil
		}
		j, err := c.oneStartedBackup(action, data)
		if err != nil {
			return nil, err
		}
		return []string{c.startedJob(action, jobTarget{id: req.Backup}, j)}, nil
	case "backup.meta":
		j, err := c.oneStartedBackup(action, data)
		if err != nil {
			return nil, err
		}
		// The second line names the backup the operator will verify or
		// restore by: it is the job's ID.
		target := systemTarget
		if req.Dest != "" {
			target = destinationTarget
		}
		return []string{c.startedJob(action, target, j), c.t("cli.backup.meta.backup_id", "id", j.ID)}, nil
	}
	return nil, c.invalidMaintenanceResponse()
}

// oneStartedBackup decodes the Job a confirmed backup.meta or backup.restore
// returns once accepted; a job of another action describes another change.
func (c *cli) oneStartedBackup(action string, data json.RawMessage) (adminapi.Job, error) {
	j, err := c.oneJob(data, "")
	if err != nil || j.Action != action {
		return adminapi.Job{}, c.invalidMaintenanceResponse()
	}
	return j, nil
}

// oneBackup decodes a BackupInfo and requires the identity the request named
// and the ready state: a reply about another backup, or one that is not
// ready, is not the verification the operator asked for.
func (c *cli) oneBackup(data json.RawMessage, id string) (adminapi.BackupInfo, error) {
	var b adminapi.BackupInfo
	if c.decodeOnce(data, &b) != nil || !validBackupInfo(b) || b.ID != id || b.State != backupReady {
		return adminapi.BackupInfo{}, c.invalidMaintenanceResponse()
	}
	return b, nil
}

// validBackupInfo requires an identifier, a state and non-negative facts.
func validBackupInfo(b adminapi.BackupInfo) bool {
	return validBackupID(b.ID) && b.State != "" && b.CreatedNS >= 0 && b.Bytes >= 0
}

// backupArgs are the facts of one backup as named arguments, shared by the
// standalone row and the restore preview; backupLine renders the row.
func (c *cli) backupArgs(b adminapi.BackupInfo) []any {
	return []any{"id", b.ID, "state", b.State, "created", timeText(b.CreatedNS), "bytes", b.Bytes}
}

// backupLine renders one backup: identity, state, time and size.
func (c *cli) backupLine(b adminapi.BackupInfo) string {
	return c.t("cli.backup.line", c.backupArgs(b)...)
}

// previewBackup is the preview of a restore: one whole sentence naming the
// command, its target and the verified backup's fields.
func (c *cli) previewBackup(command, target string, b adminapi.BackupInfo) string {
	return c.t("cli.maintenance.outcome.preview_backup", append(outcomeArgs(command, target), c.backupArgs(b)...)...)
}

// checkBackupID accepts the identifier of a backup command's argument. A
// backup is identified by the job that wrote it.
func (c *cli) checkBackupID(id string) error {
	if !validBackupID(id) {
		return &failure{exitArgument, "invalid_backup_id", c.t("cli.backup.error.invalid_backup_id")}
	}
	return nil
}

func validBackupID(id string) bool { return sessionIDPattern.MatchString(id) }

// invalidDest never quotes the value: a path is the operator's to see on
// their own command line, not to be repeated into an error that may be logged.
func (c *cli) invalidDest() error {
	return &failure{exitArgument, "invalid_dest", c.t("cli.backup.meta.error.dest")}
}
