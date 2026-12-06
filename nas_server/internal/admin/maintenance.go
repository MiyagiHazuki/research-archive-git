package admin

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"rag.local/nas/pkg/adminapi"
)

// ActionMaintenance labels an attempt outside the maintenance allowlist; the
// action string itself never reaches the audit trail.
const ActionMaintenance = "maintenance"

// CodeDiagnosticFailed reports a doctor run that found problems. The report
// is the Details of the failure.
const CodeDiagnosticFailed = "diagnostic_failed"

// CodeBackupInvalid refuses a metadata backup image that failed verification:
// truncated, corrupt or not a backup. It is a refusal, never a state of an
// image in a reply; an image that verifies is ready.
const CodeBackupInvalid = "backup_invalid"

// Maintenance is the backend of the maintenance actions behind
// /maintenance/{action}; transfer implements it and cmd/ragd wires it in.
// Maintain receives an action from the fixed allowlist below and a request
// already validated against that action. The result is JSON-encodable and
// its shape depends on the action: adminapi.Job for job.inspect and
// job.cancel, and for the confirmed starts of gc.run and reconcile and the
// deep verify, which return once the job is accepted; adminapi.MaintenanceProgress
// for the gc.run and reconcile previews and the quick verify; {jobs: []Job}
// for job.list; {last: *Job} for gc.status, null until a run was accepted;
// the doctor report; {entries: []adminapi.AuditEntry} for audit.list,
// newest first, at most limit entries (100 when zero); adminapi.Job for
// backup.meta, whose ID is the backup's, and for a confirmed backup.restore;
// adminapi.BackupPage for backup.list, at most limit entries (100 when zero)
// after the cursor; and adminapi.BackupInfo, in state ready, for backup.verify
// and a backup.restore preview. The backend checks a custom destination of
// backup.meta for privacy and never reports it in a result.
//
// A failure classifies as for operations: an *Error passes through with its
// Details, the storage and transaction sentinels map to their codes and
// anything else is internal. A job that is not running is reported with
// CodeConflict. Doctor reports unhealthy findings as a DetailError whose
// Cause has Code CodeDiagnosticFailed and whose Details are the report.
type Maintenance interface {
	Maintain(ctx context.Context, action string, req adminapi.MaintenanceRequest) (any, error)
}

// JobStates is every job state a listing may filter by, the values of the
// state constants in jobs.go.
var JobStates = []string{JobRunning, JobDone, JobFailed, JobCanceled}

// Bounds of the audit and backup listings.
const (
	DefaultAuditLimit  = 100
	MaxAuditLimit      = 1000
	DefaultBackupLimit = 100
	MaxBackupLimit     = 200
)

// AuditActions is every label the audit trail records, sorted: the
// management operations, the maintenance actions, the status, account and
// token routes (users.go, tokens.go) and the labels of attempts outside an
// allowlist. It is the only filter an audit listing accepts.
var AuditActions = slices.Sorted(slices.Values(slices.Concat(
	slices.Collect(maps.Keys(operations)),
	slices.Collect(maps.Keys(maintenances)),
	[]string{ActionStatus, ActionMaintenance, "operation",
		"user.create", "user.inspect", "user.list", "token.issue", "token.list", "token.revoke"},
)))

// maintenance is one allowlist entry, in the shape of operation: the fields
// that name its target, the ones it accepts, and whether it changes durable
// state and so needs dry_run or confirm. The key is also the audit label and
// the only action string that reaches the backend.
type maintenance struct {
	kind        string // target kind for the audit trail and messages
	user        fieldRule
	job         fieldRule
	state       fieldRule
	since       fieldRule
	action      fieldRule // audit action label filter
	limit       fieldRule // audit entries or backups
	maxLimit    int       // the largest limit the action takes; zero when it takes none
	deep        fieldRule
	backup      fieldRule // backup image identifier
	dest        fieldRule // custom destination directory of backup.meta
	after       fieldRule // backup listing cursor
	destructive bool      // exactly one of dry_run or confirm
}

// A backup image is identified by the job that wrote it, so backup and after
// follow the job ID rule and a listing's cursor is a backup identifier.
var maintenances = map[string]maintenance{
	"job.list":       {kind: "job", state: optional},
	"job.inspect":    {kind: "job", job: required},
	"job.cancel":     {kind: "job", job: required, destructive: true},
	"gc.run":         {kind: "garbage collection", destructive: true},
	"gc.status":      {kind: "garbage collection"},
	"verify":         {kind: "verification", user: optional, deep: optional},
	"reconcile":      {kind: "ledger", destructive: true},
	"doctor":         {kind: "diagnosis"},
	"audit.list":     {kind: "audit log", since: optional, action: optional, limit: optional, maxLimit: MaxAuditLimit},
	"backup.meta":    {kind: "metadata backup", dest: optional},
	"backup.list":    {kind: "metadata backup", after: optional, limit: optional, maxLimit: MaxBackupLimit},
	"backup.verify":  {kind: "metadata backup", backup: required},
	"backup.restore": {kind: "metadata backup", backup: required, destructive: true},
}

// Maintain performs one maintenance action for a local caller. The action
// selects a fixed allowlist entry and the request is validated against it
// before the backend runs; only a validated target reaches the audit trail,
// and exactly one outcome is recorded per call.
func (s *Service) Maintain(ctx context.Context, c Caller, action string, req adminapi.MaintenanceRequest) (any, error) {
	spec, known := maintenances[action]
	label := action
	if !known {
		label = ActionMaintenance // an arbitrary action string never reaches the log
	}
	if err := s.authorize(ctx, c, label); err != nil {
		return nil, err
	}
	if !known {
		err := &Error{Code: CodeUnknownAction, Key: "unknown_maintenance_action"}
		s.auditOperation(ctx, c, ActionMaintenance, "(unknown)", err)
		return nil, err
	}
	target, err := spec.validate(req)
	if err != nil {
		s.auditOperation(ctx, c, action, "(invalid)", err)
		return nil, err
	}
	if s.maint == nil {
		err = &Error{Code: CodeServiceUnavailable, Key: "maintenance_unavailable"}
	} else {
		var result any
		if result, err = s.maint.Maintain(ctx, action, req); err == nil {
			s.auditOperation(ctx, c, action, target, nil)
			return result, nil
		}
		err = backendFailure(spec.kind, err)
	}
	s.auditOperation(ctx, c, action, target, err)
	return nil, err
}

// validate checks the field values first, so a malformed value is never part
// of an error or the audit trail, then their presence for this action. It
// returns the audit target.
func (m maintenance) validate(r adminapi.MaintenanceRequest) (string, error) {
	var err error
	switch {
	case r.User != "" && !adminapi.ValidUsername(r.User):
		err = invalid("user")
	case r.Job != "" && !ValidJobID(r.Job):
		err = invalid("job")
	case r.State != "" && !slices.Contains(JobStates, r.State):
		err = invalid("job_state")
	case r.Since != "" && !validTimestamp(r.Since):
		err = invalid("since")
	case r.Action != "" && !slices.Contains(AuditActions, r.Action):
		err = invalid("audit_action")
	case r.Limit != 0 && (r.Limit < 1 || r.Limit > m.limitMax()):
		err = &Error{Code: CodeInvalidArgument, Key: "invalid.limit", Params: []Param{{"max", strconv.Itoa(m.limitMax())}}}
	case r.Backup != "" && !ValidJobID(r.Backup):
		err = invalid("backup")
	case r.After != "" && !ValidJobID(r.After):
		err = invalid("cursor")
	case r.Dest != "" && !adminapi.ValidBackupDestination(r.Dest):
		err = invalid("dest")
	case m.destructive && r.DryRun == r.Confirm:
		err = confirmationRequired()
	case !m.destructive && (r.DryRun || r.Confirm):
		err = confirmationUnexpected()
	}
	err = presence(err,
		presenceRule{m.user, "user", r.User != ""},
		presenceRule{m.job, "job", r.Job != ""},
		presenceRule{m.state, "state", r.State != ""},
		presenceRule{m.since, "since", r.Since != ""},
		presenceRule{m.action, "action", r.Action != ""},
		presenceRule{m.limit, "limit", r.Limit != 0},
		presenceRule{m.deep, "deep", r.Deep},
		presenceRule{m.backup, "backup", r.Backup != ""},
		presenceRule{m.dest, "dest", r.Dest != ""},
		presenceRule{m.after, "after", r.After != ""},
	)
	if err != nil {
		return "", err
	}
	return m.target(r), nil
}

// limitMax is the largest limit the action takes. An action that takes none
// still has a limit checked against the audit bound before the field is
// refused, so a malformed value is never part of an error.
func (m maintenance) limitMax() int {
	if m.maxLimit > 0 {
		return m.maxLimit
	}
	return MaxAuditLimit
}

// target is the audit subject: the job, backup or user named, the state or
// action filter of a listing, the cursor of a backup listing, or every
// resource. It is a validated identifier or a fixed marker, which is all the
// audit store persists, so a listing's other filters are not spelled out and
// a custom destination never becomes one.
func (m maintenance) target(r adminapi.MaintenanceRequest) string {
	switch {
	case m.job == required:
		return r.Job
	case m.backup == required:
		return r.Backup
	case r.User != "":
		return r.User // a verification scoped to one user
	case r.State != "":
		return r.State
	case r.Action != "":
		return r.Action
	case r.After != "":
		return r.After
	}
	return "*"
}

// validTimestamp accepts an RFC 3339 time, the form --since takes.
func validTimestamp(s string) bool {
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}
