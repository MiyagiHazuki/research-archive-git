//go:build linux

package storage

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// Job states as stored in jobs.state and named on the local socket. A job
// is running until its worker returns; cancel_requested is a flag on a
// running job, not a state.
const (
	JobRunning  = "running"
	JobDone     = "done"
	JobFailed   = "failed"
	JobCanceled = "canceled"
)

// Job actions; each names one fixed maintenance command.
const (
	ActionGCRun         = "gc.run"
	ActionVerify        = "verify"
	ActionReconcile     = "reconcile"
	ActionBackupMeta    = "backup.meta"
	ActionBackupRestore = "backup.restore"
)

// JobErrorInterrupted is the code recorded for a job found running when the
// daemon starts: its worker died with the previous process.
const JobErrorInterrupted = "interrupted"

// MaxJobList caps one listing.
const MaxJobList = 1000

var (
	jobStates     = []string{JobRunning, JobDone, JobFailed, JobCanceled}
	jobActions    = []string{ActionGCRun, ActionVerify, ActionReconcile, ActionBackupMeta, ActionBackupRestore}
	jobErrorCodes = []string{"interrupted", "shutdown", "worker_failed", "store_error", "invalid_progress",
		"volume", "storage", "ledger", "object_missing", "object_corrupt", "refused", "incomplete"}
)

// jobColumns lists jobs in the order jobScan reads them.
const jobColumns = "id, action, state, user, started_ns, finished_ns, cancel_requested, phase, scanned, bytes, candidates, candidate_bytes, reclaimed, reclaimed_bytes, problems, error"

// progressColumns is the progress of a job as SET and read; progressFields
// is its column count.
const (
	progressColumns = "phase, scanned, bytes, candidates, candidate_bytes, reclaimed, reclaimed_bytes, problems"
	progressFields  = 8
)

// jobProgressArgs is progress p as SQL arguments.
func jobProgressArgs(p adminapi.MaintenanceProgress) []any {
	return []any{p.Phase, p.Scanned, p.Bytes, p.Candidates, p.CandidateBytes, p.Reclaimed, p.ReclaimedBytes, p.Problems}
}

// jobProgressSet advances the stored counters to at least p's; a stale
// checkpoint never lowers a total.
const jobProgressSet = "phase=?, scanned=MAX(scanned,?), bytes=MAX(bytes,?), candidates=MAX(candidates,?), candidate_bytes=MAX(candidate_bytes,?), reclaimed=MAX(reclaimed,?), reclaimed_bytes=MAX(reclaimed_bytes,?), problems=MAX(problems,?)"

func jobScan(row adminScanner) (adminapi.Job, error) {
	var j adminapi.Job
	var finished sql.NullInt64
	var cancel int
	err := row.Scan(&j.ID, &j.Action, &j.State, &j.User, &j.StartedNS, &finished, &cancel, &j.Progress.Phase, &j.Progress.Scanned, &j.Progress.Bytes,
		&j.Progress.Candidates, &j.Progress.CandidateBytes, &j.Progress.Reclaimed, &j.Progress.ReclaimedBytes, &j.Progress.Problems, &j.Error)
	if err != nil {
		return j, err
	}
	if finished.Valid {
		v := finished.Int64
		j.FinishedNS = &v
	}
	j.CancelRequested = cancel == 1
	return j, nil
}

// validJobProgress reports whether p may be stored: counters never negative,
// a phase a short lowercase label or absent.
func validJobProgress(p adminapi.MaintenanceProgress) bool {
	if p.Phase != "" && !jobPhasePattern.MatchString(p.Phase) {
		return false
	}
	for _, v := range []int64{p.Scanned, p.Bytes, p.Candidates, p.CandidateBytes, p.Reclaimed, p.ReclaimedBytes, p.Problems} {
		if v < 0 {
			return false
		}
	}
	return true
}

// validJobError reports whether code is a fixed code, optionally naming one
// object by its 32 or 64 hexadecimal digit identifier.
func validJobError(code string) bool {
	name, object, _ := strings.Cut(code, ":")
	if !slices.Contains(jobErrorCodes, name) {
		return false
	}
	return object == "" || validHex(object, 32) || validHex(object, 64)
}

// validJobID reports whether id is a job identifier.
func validJobID(id string) bool { return validHex(id, 32) }

// AdmitJob inserts job as the only running job. One INSERT statement admits
// or refuses, so two callers racing are ordered by SQLite and the second
// learns which job holds the slot; a finished job never blocks.
func (s *Store) AdmitJob(ctx context.Context, job adminapi.Job) error {
	if !validJobID(job.ID) || !slices.Contains(jobActions, job.Action) || job.State != JobRunning || job.FinishedNS != nil ||
		job.CancelRequested || job.Error != "" || job.StartedNS <= 0 || !validJobProgress(job.Progress) ||
		(job.User != "" && !adminapi.ValidUsername(job.User)) {
		return transaction.ErrInvalid
	}
	args := append([]any{job.ID, job.Action, job.State, job.User, job.StartedNS}, jobProgressArgs(job.Progress)...)
	res, err := s.db.ExecContext(ctx, `INSERT INTO jobs(id,action,state,user,started_ns,`+progressColumns+`)
		SELECT ?,?,?,?,?,`+inList(progressFields)+` WHERE NOT EXISTS (SELECT 1 FROM jobs WHERE state='running')`, args...)
	if err != nil {
		return reserveBusy(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 1 {
		return nil
	}
	var other string
	err = s.db.QueryRowContext(ctx, "SELECT id FROM jobs WHERE state='running' ORDER BY started_ns, id LIMIT 1").Scan(&other)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return refuse("conflict", transaction.ErrConflict, "a job is running", map[string]any{"job": other})
}

// RequestJobCancel flags the running job id; its worker stops at its next
// checkpoint. Asking again is accepted. A job that already ended is a
// conflict and an unknown one is not found.
func (s *Store) RequestJobCancel(ctx context.Context, id string) error {
	if !validJobID(id) {
		return transaction.ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET cancel_requested=1 WHERE id=? AND state='running'", id)
	if err != nil {
		return reserveBusy(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}
	return s.jobEnded(ctx, id)
}

// jobEnded classifies a write that matched no running job.
func (s *Store) jobEnded(ctx context.Context, id string) error {
	var state string
	err := s.db.QueryRowContext(ctx, "SELECT state FROM jobs WHERE id=?", id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return refuse("not_found", transaction.ErrNotFound, "job not found", nil)
	}
	if err != nil {
		return err
	}
	return refuse("conflict", transaction.ErrConflict, "job already ended", map[string]any{"state": state})
}

// UpdateJobProgress stores one checkpoint of the running job id.
func (s *Store) UpdateJobProgress(ctx context.Context, id string, p adminapi.MaintenanceProgress) error {
	if !validJobID(id) || !validJobProgress(p) {
		return transaction.ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET "+jobProgressSet+" WHERE id=? AND state='running'", append(jobProgressArgs(p), id)...)
	if err != nil {
		return reserveBusy(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}
	return s.jobEnded(ctx, id)
}

// FinishJob ends the running job id at finishedNS with its final progress:
// a done or canceled job carries no error code, a failed one only a fixed
// code. A job that already ended is left as it is.
func (s *Store) FinishJob(ctx context.Context, id, state string, p adminapi.MaintenanceProgress, code string, finishedNS int64) error {
	if !validJobID(id) || !validJobProgress(p) || finishedNS <= 0 {
		return transaction.ErrInvalid
	}
	switch state {
	case JobFailed:
		if !validJobError(code) || code == JobErrorInterrupted {
			return transaction.ErrInvalid
		}
	case JobDone, JobCanceled:
		if code != "" {
			return transaction.ErrInvalid
		}
	default:
		return transaction.ErrInvalid
	}
	args := append([]any{state, finishedNS}, jobProgressArgs(p)...)
	args = append(args, code, id)
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET state=?, finished_ns=?, "+jobProgressSet+", error=? WHERE id=? AND state='running'", args...)
	if err != nil {
		return reserveBusy(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 1 {
		return nil
	}
	// A successful database restore publishes its terminal job record inside
	// the restored image. Finish may observe it after a successful commit.
	if state == JobDone {
		var done int
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j,backup_control b WHERE j.id=? AND j.action='backup.restore' AND j.state='done' AND b.restore_generation=j.id)`, id).Scan(&done)
		if err != nil {
			return err
		}
		if done == 1 {
			return nil
		}
	}
	return s.jobEnded(ctx, id)
}

// InspectJob answers job id as stored.
func (s *Store) InspectJob(ctx context.Context, id string) (adminapi.Job, error) {
	if !validJobID(id) {
		return adminapi.Job{}, transaction.ErrInvalid
	}
	job, err := jobScan(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return adminapi.Job{}, refuse("not_found", transaction.ErrNotFound, "job not found", nil)
	}
	return job, err
}

// ListJobs lists the newest limit jobs, newest first, in state or every
// state when empty. The bound is explicit: a caller asking for more than
// MaxJobList is refused rather than served an unbounded page.
func (s *Store) ListJobs(ctx context.Context, state string, limit int) ([]adminapi.Job, error) {
	if (state != "" && !slices.Contains(jobStates, state)) || limit < 1 || limit > MaxJobList {
		return nil, transaction.ErrInvalid
	}
	query := "SELECT " + jobColumns + " FROM jobs"
	var args []any
	if state != "" {
		query += " WHERE state=?"
		args = append(args, state)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY started_ns DESC, id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []adminapi.Job{}
	for rows.Next() {
		job, err := jobScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// LastJob answers the most recently started job of action, or nil.
func (s *Store) LastJob(ctx context.Context, action string) (*adminapi.Job, error) {
	if !slices.Contains(jobActions, action) {
		return nil, transaction.ErrInvalid
	}
	job, err := jobScan(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE action=? ORDER BY started_ns DESC, id DESC LIMIT 1", action))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &job, nil
}

// FailInterruptedJobs ends every job still marked running at finishedNS with
// the fixed interrupted code; the daemon calls it before opening listeners,
// so only a job whose worker died with the previous process matches. The
// jobs' own journals are recovered by their workers.
func (s *Store) FailInterruptedJobs(ctx context.Context, finishedNS int64) (int64, error) {
	if finishedNS <= 0 {
		return 0, transaction.ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET state=?, finished_ns=?, error=? WHERE state=?", JobFailed, finishedNS, JobErrorInterrupted, JobRunning)
	if err != nil {
		return 0, reserveBusy(err)
	}
	return res.RowsAffected()
}

// jobPhasePattern bounds a phase label.
var jobPhasePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
