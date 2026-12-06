package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"rag.local/nas/pkg/adminapi"
)

// maxMaintenanceResponse bounds a /maintenance reply; anything larger is malformed.
const maxMaintenanceResponse = 16 << 20

// Bounds of an audit listing.
const (
	defaultAuditLimit = 100
	maxAuditLimit     = 1000
)

// Server-side rules duplicated so ragctl depends on the wire package only:
// admin.JobStates, admin.AuditActions and the job ID rule, which is the
// opaque 32 lowercase hex digits of sessionIDPattern.
var (
	jobStates    = []string{"running", "done", "failed", "canceled"}
	auditActions = []string{
		"audit.list", "backup.list", "backup.meta", "backup.restore", "backup.verify", "doctor", "gc.run", "gc.status", "job.cancel",
		"job.inspect", "job.list", "maintenance",
		"operation", "quota.set", "quota.show", "reconcile", "repo.delete", "repo.inspect", "repo.list",
		"status", "storage.stats", "token.issue", "token.list", "token.revoke", "tx.abort", "tx.inspect",
		"tx.list", "user.create", "user.delete", "user.disable", "user.enable", "user.inspect", "user.list",
		"verify",
	}
)

// maintenanceRequest posts one maintenance action and returns the raw data
// of the 2xx envelope.
func (c *cli) maintenanceRequest(ctx context.Context, action string, req adminapi.MaintenanceRequest) (json.RawMessage, error) {
	return c.postAction(ctx, adminapi.MaintenancePath+action, req, maxMaintenanceResponse)
}

// runMaintenance sends one validated maintenance action and prints its
// reply. header is the complete heading of a read-only reply, rendered by the
// command from a raw identifier or worded by its own template; an outcome
// names its target from the request's own facts, so no heading or sentence
// is assembled from a rendered phrase.
func (c *cli) runMaintenance(cmd *cobra.Command, action string, req adminapi.MaintenanceRequest, header string) error {
	if err := c.checkSocket(); err != nil {
		return err
	}
	data, err := c.maintenanceRequest(cmd.Context(), action, req)
	if err != nil {
		return err
	}
	return c.printMaintenance(action, req, header, data)
}

// doctorReport is the result of doctor: whether every check passed and one
// entry per check. An unhealthy report also arrives as the details of a
// diagnostic_failed refusal.
type doctorReport struct {
	Healthy *bool         `json:"healthy"`
	Checks  []doctorCheck `json:"checks"`
}

type doctorCheck struct {
	Check  string `json:"check"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// invalidMaintenanceResponse is the failure for a malformed maintenance
// reply. It is built per use so the message is rendered in the reader's
// language.
func (c *cli) invalidMaintenanceResponse() *failure {
	return &failure{exitRuntime, "invalid_response", c.t("cli.maintenance.error.invalid_response")}
}

// printMaintenance emits the reply of one maintenance action. The reply is
// validated against the action's shape first, so --json never presents a
// malformed reply as success; it is then emitted as received, or rendered as
// text.
func (c *cli) printMaintenance(action string, req adminapi.MaintenanceRequest, header string, data json.RawMessage) error {
	lines, err := c.maintenanceLines(action, req, header, data)
	if err != nil {
		return err
	}
	if c.asJSON {
		return c.writeJSON(adminapi.Envelope[json.RawMessage]{OK: true, Data: &data})
	}
	for _, line := range lines {
		if err := c.printLine(line); err != nil {
			return err
		}
	}
	return nil
}

// decodeOnce decodes exactly one JSON document into v.
func (c *cli) decodeOnce(data json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		return c.invalidMaintenanceResponse()
	}
	return nil
}

// oneJob decodes a Job and requires its identity, and the echoed ID when the
// request named one: a reply about another job describes another change.
func (c *cli) oneJob(data json.RawMessage, id string) (adminapi.Job, error) {
	var j adminapi.Job
	if c.decodeOnce(data, &j) != nil || j.ID == "" || j.Action == "" || (id != "" && j.ID != id) {
		return adminapi.Job{}, c.invalidMaintenanceResponse()
	}
	return j, nil
}

func (c *cli) oneProgress(data json.RawMessage) (adminapi.MaintenanceProgress, error) {
	var p adminapi.MaintenanceProgress
	if c.decodeOnce(data, &p) != nil || p.Phase == "" {
		return adminapi.MaintenanceProgress{}, c.invalidMaintenanceResponse()
	}
	return p, nil
}

// headerLine is the heading of a read-only reply whose target is a raw
// identifier, such as a job or a backup: the action and the identifier. A
// filtered listing, and a reply over a class such as every job, renders a
// heading of its own.
func (c *cli) headerLine(action, target string) string {
	return c.t("cli.maintenance.header", "action", action, "target", target)
}

// enumerate renders stable codes, such as job states or audit actions, as
// one enumeration in the reader's language.
func (c *cli) enumerate(items []string) string {
	return strings.Join(items, c.t("cli.maintenance.list_separator"))
}

// maintenanceLines renders the reply of one maintenance action as text. A
// read-only action leads with its heading; a preview or a confirmed change
// leads with its outcome. The reply must echo the request.
func (c *cli) maintenanceLines(action string, req adminapi.MaintenanceRequest, header string, data json.RawMessage) ([]string, error) {
	switch action {
	case "job.list":
		var page struct {
			Jobs *[]adminapi.Job `json:"jobs"`
		}
		if c.decodeOnce(data, &page) != nil || page.Jobs == nil {
			return nil, c.invalidMaintenanceResponse()
		}
		lines := []string{header}
		if len(*page.Jobs) == 0 {
			return append(lines, c.t("cli.maintenance.job.list.empty")), nil
		}
		for _, j := range *page.Jobs {
			lines = append(lines, c.jobLine(j))
		}
		return lines, nil
	case "job.inspect":
		j, err := c.oneJob(data, req.Job)
		if err != nil {
			return nil, err
		}
		return []string{header, c.jobLine(j)}, nil
	case "job.cancel":
		j, err := c.oneJob(data, req.Job)
		if err != nil {
			return nil, err
		}
		if req.DryRun {
			return []string{c.previewJob(action, req.Job, j)}, nil
		}
		return []string{c.executedJob(action, req.Job, j)}, nil
	case "gc.run", "reconcile":
		if req.DryRun {
			p, err := c.oneProgress(data)
			if err != nil {
				return nil, err
			}
			return []string{c.previewProgress(action, p)}, nil
		}
		j, err := c.oneJob(data, "")
		if err != nil {
			return nil, err
		}
		return []string{c.startedJob(action, systemTarget, j)}, nil
	case "gc.status":
		// A missing last is malformed; an explicit null means no run was accepted yet.
		var page struct {
			Last json.RawMessage `json:"last"`
		}
		if c.decodeOnce(data, &page) != nil || len(page.Last) == 0 {
			return nil, c.invalidMaintenanceResponse()
		}
		lines := []string{header}
		if bytes.Equal(bytes.TrimSpace(page.Last), []byte("null")) {
			return append(lines, c.t("cli.maintenance.gc.status.last_none")), nil
		}
		j, err := c.oneJob(page.Last, "")
		if err != nil {
			return nil, err
		}
		return append(lines, c.lastJob(j)), nil
	case "verify":
		if req.Deep {
			j, err := c.oneJob(data, "")
			if err != nil {
				return nil, err
			}
			target := systemTarget
			if req.User != "" {
				target = jobTarget{user: req.User}
			}
			return []string{c.startedJob(action, target, j)}, nil
		}
		p, err := c.oneProgress(data)
		if err != nil {
			return nil, err
		}
		return []string{header, c.progressLine(p)}, nil
	case "doctor":
		var report doctorReport
		if c.decodeOnce(data, &report) != nil || report.Healthy == nil || report.Checks == nil {
			return nil, c.invalidMaintenanceResponse()
		}
		lines := append([]string{header, c.t("cli.maintenance.doctor.healthy", "healthy", *report.Healthy)}, c.doctorLines(report)...)
		return lines, nil
	case "audit.list":
		var page struct {
			Entries *[]adminapi.AuditEntry `json:"entries"`
		}
		if c.decodeOnce(data, &page) != nil || page.Entries == nil {
			return nil, c.invalidMaintenanceResponse()
		}
		lines := []string{header}
		if len(*page.Entries) == 0 {
			return append(lines, c.t("cli.maintenance.audit.list.empty")), nil
		}
		for _, e := range *page.Entries {
			lines = append(lines, c.t("cli.maintenance.audit.list.entry",
				"time", timeText(e.TimeNS), "uid", e.UID, "gid", e.GID, "action", e.Action, "target", e.Target, "outcome", e.Outcome))
		}
		return lines, nil
	case "backup.meta", "backup.list", "backup.verify", "backup.restore":
		return c.backupLines(action, req, header, data)
	}
	return nil, c.invalidMaintenanceResponse()
}

// doctorRefusal turns a diagnosis that found problems into the text output.
// The daemon refuses it as diagnostic_failed with the report as details; under
// --json Run emits those as is, in text mode the report replaces the generic
// message so it is shown once, with the count of failed checks as the summary.
func (c *cli) doctorRefusal(err error) error {
	var d *detailFailure
	if c.asJSON || !errors.As(err, &d) || d.code != "diagnostic_failed" {
		return err
	}
	report, ok := doctorDetails(d.details)
	if !ok {
		return err
	}
	failed := 0
	for _, ch := range report.Checks {
		if ch.Status == "fail" {
			failed++
		}
	}
	key := "cli.maintenance.doctor.refused_many"
	if failed == 1 {
		key = "cli.maintenance.doctor.refused_one"
	}
	d.message = c.t(key, "failed", failed, "report", strings.Join(c.doctorLines(report), "\n"))
	return d
}

// doctorDetails recovers a report from the details of a refusal.
func doctorDetails(details map[string]any) (doctorReport, bool) {
	var report doctorReport
	raw, err := json.Marshal(details)
	if err != nil || json.Unmarshal(raw, &report) != nil || report.Healthy == nil || report.Checks == nil {
		return doctorReport{}, false
	}
	return report, true
}

// doctorLines renders one line per check.
func (c *cli) doctorLines(report doctorReport) []string {
	lines := make([]string, 0, len(report.Checks))
	for _, ch := range report.Checks {
		lines = append(lines, c.doctorLine(ch))
	}
	return lines
}

// doctorLine words one check with a whole template chosen by the raw
// status, so the status word is the translator's; a status this build does
// not know, from a newer daemon, is shown as it came. The check name is an
// identifier and the detail is the daemon's own complete sentence, already
// in the reader's language: both are inserted unchanged.
func (c *cli) doctorLine(ch doctorCheck) string {
	args := []any{"check", ch.Check}
	kind, status := "cli.maintenance.doctor.check", ch.Status
	if ch.Detail != "" {
		kind = "cli.maintenance.doctor.check_detail"
	}
	if status != "ok" && status != "fail" && status != "skipped" {
		args = append(args, "status", status)
		status = "unknown"
	}
	if ch.Detail != "" {
		args = append(args, "detail", ch.Detail)
	}
	return c.t(kind+"."+status, args...)
}

// jobArgs are the facts of a job record as named arguments, shared by the
// standalone row and by every outcome sentence that carries a job. The
// values are raw: the catalog's template alone decides where a field stands
// in the sentence and which optional facts appear.
func (c *cli) jobArgs(j adminapi.Job) []any {
	end := time.Now().UnixNano()
	if j.FinishedNS != nil {
		end = *j.FinishedNS
	}
	reason, code, object := "", "", ""
	if j.Error != "" {
		reason, code, object = c.jobReason(j.Error)
	}
	p := j.Progress
	return []any{
		"id", j.ID, "action", j.Action, "state", j.State, "user", j.User,
		"time", timeText(j.StartedNS), "duration", c.durationText(end - j.StartedNS),
		"finished", j.FinishedNS != nil, "cancel", j.CancelRequested,
		"reason", reason, "code", code, "object", object,
		"phase", p.Phase, "scanned", p.Scanned, "bytes", p.Bytes,
		"candidates", p.Candidates, "candidate_bytes", p.CandidateBytes,
		"reclaimed", p.Reclaimed, "reclaimed_bytes", p.ReclaimedBytes, "problems", p.Problems}
}

// jobLine renders one job record as a row of a listing or as an inspection.
// Its catalog controls the words and punctuation for present and absent fields.
func (c *cli) jobLine(j adminapi.Job) string {
	return c.t("cli.maintenance.job.line", c.jobArgs(j)...)
}

// outcomeArgs lead an outcome sentence with the action the operator ran and
// its target, a raw identifier shown as data; command is distinct from the
// job's own action.
func outcomeArgs(command, target string) []any { return []any{"command", command, "target", target} }

// jobTarget is the target of a started job as its template's facts see it:
// exactly one class is named, the system or a custom destination, or the
// request's user, or a raw identifier shown as data. The catalog words each
// class itself; a destination's path is never among the facts.
type jobTarget struct {
	system, destination bool
	user, id            string
}

var (
	systemTarget      = jobTarget{system: true}
	destinationTarget = jobTarget{destination: true}
)

// args are the lead of a started job's sentence: the command and the facts.
func (t jobTarget) args(command string) []any {
	return []any{"command", command, "system", t.system, "destination", t.destination, "target_user", t.user, "target", t.id}
}

// An outcome is one whole sentence per shape: the preview of a progress, the
// preview, the execution or the start of a job, and the last collection.
// Each template names the command, the target and the record's fields
// directly, so a translator owns their order and punctuation.
func (c *cli) previewJob(command, target string, j adminapi.Job) string {
	return c.t("cli.maintenance.outcome.preview_job", append(outcomeArgs(command, target), c.jobArgs(j)...)...)
}

func (c *cli) executedJob(command, target string, j adminapi.Job) string {
	return c.t("cli.maintenance.outcome.executed_job", append(outcomeArgs(command, target), c.jobArgs(j)...)...)
}

func (c *cli) startedJob(command string, target jobTarget, j adminapi.Job) string {
	return c.t("cli.maintenance.outcome.started_job", append(target.args(command), c.jobArgs(j)...)...)
}

// previewProgress is the preview of a collection over the system, the only
// target a progress has; its template words it.
func (c *cli) previewProgress(command string, p adminapi.MaintenanceProgress) string {
	return c.t("cli.maintenance.outcome.preview_progress", append([]any{"command", command}, c.progressArgs(p)...)...)
}

func (c *cli) lastJob(j adminapi.Job) string {
	return c.t("cli.maintenance.gc.status.last", c.jobArgs(j)...)
}

// jobCodes are every classification a job record's error may carry: the
// manager's own fixed codes and the workers' typed codes, as the daemon's
// admin/jobErrorCodes. The record stores the code and, when the failure is
// about one object, its identifier after a colon; nothing else.
var jobCodes = []string{"interrupted", "shutdown", "worker_failed", "store_error", "invalid_progress",
	"volume", "storage", "ledger", "object_missing", "object_corrupt", "refused", "incomplete"}

// jobReason classifies a job record's error for the reader as three separate
// facts: the sentence the catalog holds for the classification, the stable
// code and, when the failure is about one object, its validated identifier.
// The record is never rewritten (--json shows it as stored), and a value that
// is not a known code with a valid identifier, such as a legacy free-text
// reason, yields only the generic sentence with no code and no object, so the
// stored text is never echoed.
func (c *cli) jobReason(token string) (reason, code, object string) {
	code, object, found := strings.Cut(token, ":")
	if !slices.Contains(jobCodes, code) || found && !jobObjectID(object) {
		return c.t("cli.maintenance.job.reason.unknown"), "", ""
	}
	return c.t("cli.maintenance.job.reason." + code), code, object
}

// jobObjectID reports whether s is a 32 or 64 digit lowercase hexadecimal
// object identifier, the only value that may follow a code in a job record.
func jobObjectID(s string) bool {
	if len(s) != 32 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < '0' || b > '9' && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

func (c *cli) progressArgs(p adminapi.MaintenanceProgress) []any {
	return []any{
		"phase", p.Phase, "scanned", p.Scanned, "bytes", p.Bytes,
		"candidates", p.Candidates, "candidate_bytes", p.CandidateBytes,
		"reclaimed", p.Reclaimed, "reclaimed_bytes", p.ReclaimedBytes, "problems", p.Problems}
}

// progressLine renders one progress record as a row of a read-only reply.
func (c *cli) progressLine(p adminapi.MaintenanceProgress) string {
	return c.t("cli.maintenance.progress", c.progressArgs(p)...)
}

// timeText renders nanoseconds since the epoch as an unambiguous UTC time.
func timeText(ns int64) string {
	return time.Unix(0, ns).UTC().Format(time.RFC3339Nano)
}

// jobCommand builds `ragctl job`: list, inspect and cancel.
func (c *cli) jobCommand() *cobra.Command {
	job := &cobra.Command{
		Use: "job", Short: c.t("cli.maintenance.job.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.maintenance.job.subcommand_required")}
		},
	}
	job.AddCommand(c.jobListCommand(), c.jobInspectCommand(), c.jobCancelCommand())
	return job
}

func (c *cli) jobListCommand() *cobra.Command {
	var state string
	cmd := &cobra.Command{
		Use: "list [--state <running|done|failed|canceled>]", Short: c.t("cli.maintenance.job.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			req, header := adminapi.MaintenanceRequest{}, c.t("cli.maintenance.job.list.header.all", "action", "job.list")
			if cmd.Flags().Changed("state") {
				s, err := c.parseJobState(state)
				if err != nil {
					return err
				}
				req.State, header = s, c.t("cli.maintenance.job.list.header.state", "action", "job.list", "state", s)
			}
			return c.runMaintenance(cmd, "job.list", req, header)
		},
	}
	cmd.Flags().StringVar(&state, "state", "", c.t("cli.maintenance.job.list.flag.state", "states", c.enumerate(jobStates)))
	return cmd
}

func (c *cli) jobInspectCommand() *cobra.Command {
	return &cobra.Command{
		Use: "inspect <job_id>", Short: c.t("cli.maintenance.job.inspect.short"), Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := c.checkJobID(args[0]); err != nil {
				return err
			}
			return c.runMaintenance(cmd, "job.inspect", adminapi.MaintenanceRequest{Job: args[0]}, c.headerLine("job.inspect", args[0]))
		},
	}
}

func (c *cli) jobCancelCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{Use: "cancel <job_id> (--dry-run | --confirm)", Args: cobra.ExactArgs(1)}
	check := c.confirmationCheck(cmd, &req.DryRun, &req.Confirm)
	cmd.Short = c.t("cli.maintenance.job.cancel.short")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := c.checkJobID(args[0]); err != nil {
			return err
		}
		req.Job = args[0]
		if err := check(); err != nil {
			return err
		}
		return c.runMaintenance(cmd, "job.cancel", req, "")
	}
	return cmd
}

// gcCommand builds `ragctl gc`: run and status.
func (c *cli) gcCommand() *cobra.Command {
	gc := &cobra.Command{
		Use: "gc", Short: c.t("cli.maintenance.gc.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.maintenance.gc.subcommand_required")}
		},
	}
	gc.AddCommand(c.gcRunCommand(), c.gcStatusCommand())
	return gc
}

func (c *cli) gcRunCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{Use: "run (--dry-run | --confirm)", Args: cobra.NoArgs}
	check := c.confirmationCheck(cmd, &req.DryRun, &req.Confirm)
	cmd.Short = c.t("cli.maintenance.gc.run.short")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := check(); err != nil {
			return err
		}
		return c.runMaintenance(cmd, "gc.run", req, "")
	}
	return cmd
}

func (c *cli) gcStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use: "status", Short: c.t("cli.maintenance.gc.status.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.runMaintenance(cmd, "gc.status", adminapi.MaintenanceRequest{}, c.t("cli.maintenance.gc.status.header", "action", "gc.status"))
		},
	}
}

// verifyCommand builds `ragctl verify`: the quick check, or with --deep the
// asynchronous hash verification job.
func (c *cli) verifyCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{
		Use: "verify [--user <username>] [--deep]", Short: c.t("cli.maintenance.verify.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			header := c.t("cli.maintenance.verify.header.system", "action", "verify")
			if cmd.Flags().Changed("user") {
				if !adminapi.ValidUsername(req.User) {
					return c.invalidUsername(req.User)
				}
				header = c.t("cli.maintenance.verify.header.user", "action", "verify", "user", req.User)
			}
			return c.runMaintenance(cmd, "verify", req, header)
		},
	}
	cmd.Flags().StringVar(&req.User, "user", "", c.t("cli.maintenance.verify.flag.user"))
	cmd.Flags().BoolVar(&req.Deep, "deep", false, c.t("cli.maintenance.verify.flag.deep"))
	return cmd
}

func (c *cli) reconcileCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	cmd := &cobra.Command{Use: "reconcile (--dry-run | --confirm)", Args: cobra.NoArgs}
	check := c.confirmationCheck(cmd, &req.DryRun, &req.Confirm)
	cmd.Short = c.t("cli.maintenance.reconcile.short")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := check(); err != nil {
			return err
		}
		return c.runMaintenance(cmd, "reconcile", req, "")
	}
	return cmd
}

func (c *cli) doctorCommand() *cobra.Command {
	return &cobra.Command{
		Use: "doctor", Short: c.t("cli.maintenance.doctor.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := c.checkSocket(); err != nil {
				return err
			}
			data, err := c.maintenanceRequest(cmd.Context(), "doctor", adminapi.MaintenanceRequest{})
			if err != nil {
				return c.doctorRefusal(err)
			}
			return c.printMaintenance("doctor", adminapi.MaintenanceRequest{}, c.t("cli.maintenance.doctor.header", "action", "doctor"), data)
		},
	}
}

// auditCommand builds `ragctl audit`: list.
func (c *cli) auditCommand() *cobra.Command {
	audit := &cobra.Command{
		Use: "audit", Short: c.t("cli.maintenance.audit.short"), Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return &failure{exitArgument, "invalid_argument", c.t("cli.maintenance.audit.subcommand_required")}
		},
	}
	audit.AddCommand(c.auditListCommand())
	return audit
}

func (c *cli) auditListCommand() *cobra.Command {
	var req adminapi.MaintenanceRequest
	var limit string
	cmd := &cobra.Command{
		Use: "list [--since <time>] [--action <type>] [--limit <n>]", Short: c.t("cli.maintenance.audit.list.short"), Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("since") && !validTimestamp(req.Since) {
				return &failure{exitArgument, "invalid_since", c.t("cli.maintenance.audit.list.error.since")}
			}
			if cmd.Flags().Changed("action") && !slices.Contains(auditActions, req.Action) {
				return c.invalidAuditAction(req.Action)
			}
			n, err := strconv.Atoi(limit)
			if err != nil || n < 1 || n > maxAuditLimit {
				return &failure{exitArgument, "invalid_limit", c.t("cli.maintenance.error.invalid_limit", "max", maxAuditLimit, "limit", limit)}
			}
			req.Limit = n
			header := c.t("cli.maintenance.audit.list.header.all", "action", "audit.list")
			switch {
			case req.Since != "" && req.Action != "":
				header = c.t("cli.maintenance.audit.list.header.since_action", "action", "audit.list", "since", req.Since, "record_action", req.Action)
			case req.Since != "":
				header = c.t("cli.maintenance.audit.list.header.since", "action", "audit.list", "since", req.Since)
			case req.Action != "":
				header = c.t("cli.maintenance.audit.list.header.action", "action", "audit.list", "record_action", req.Action)
			}
			return c.runMaintenance(cmd, "audit.list", req, header)
		},
	}
	cmd.Flags().StringVar(&req.Since, "since", "", c.t("cli.maintenance.audit.list.flag.since"))
	cmd.Flags().StringVar(&req.Action, "action", "", c.t("cli.maintenance.audit.list.flag.action", "actions", c.enumerate(auditActions)))
	cmd.Flags().StringVar(&limit, "limit", strconv.Itoa(defaultAuditLimit), c.t("cli.maintenance.audit.list.flag.limit", "max", maxAuditLimit, "value", defaultAuditLimit))
	return cmd
}

func (c *cli) invalidAuditAction(action string) error {
	return &failure{exitArgument, "invalid_action", c.t("cli.maintenance.audit.list.error.action", "actions", c.enumerate(auditActions), "action", action)}
}

// checkJobID accepts the opaque job identifier of a job command.
func (c *cli) checkJobID(id string) error {
	if !sessionIDPattern.MatchString(id) {
		return &failure{exitArgument, "invalid_job_id", c.t("cli.maintenance.error.invalid_job_id")}
	}
	return nil
}

// parseJobState accepts a job state in any letter case and returns the
// daemon's spelling.
func (c *cli) parseJobState(s string) (string, error) {
	state := strings.ToLower(s)
	if !slices.Contains(jobStates, state) {
		return "", &failure{exitArgument, "invalid_state", c.t("cli.maintenance.job.list.error.state", "states", c.enumerate(jobStates))}
	}
	return state, nil
}

// validTimestamp mirrors the daemon's --since rule.
func validTimestamp(s string) bool {
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}
