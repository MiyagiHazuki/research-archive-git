package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// Job actions the manager admits. Each names one fixed maintenance command
// and selects code in the injected worker, which decides which it serves.
const (
	ActionGCRun         = "gc.run"
	ActionVerify        = "verify"
	ActionReconcile     = "reconcile"
	ActionBackupMeta    = "backup.meta"
	ActionBackupRestore = "backup.restore"
)

// JobActions is the fixed allowlist of job actions.
var JobActions = []string{ActionGCRun, ActionVerify, ActionReconcile, ActionBackupMeta, ActionBackupRestore}

// Job states as the admin API reports them, the values of JobStates. A job
// is running until its worker returns; a cancel request is a flag on a
// running job, not a state.
const (
	JobRunning  = "running"
	JobDone     = "done"
	JobFailed   = "failed"
	JobCanceled = "canceled"
)

// Fixed error codes the manager records itself.
const (
	JobErrorInterrupted = "interrupted"      // its worker died with the previous daemon
	JobErrorShutdown    = "shutdown"         // the daemon stopped it before it ended
	JobErrorWorker      = "worker_failed"    // the worker failed without a typed code
	JobErrorStore       = "store_error"      // a checkpoint could not be persisted
	JobErrorProgress    = "invalid_progress" // the worker reported malformed progress
)

// Codes a worker may report through JobError.
const (
	JobErrVolume        = "volume"
	JobErrStorage       = "storage"
	JobErrLedger        = "ledger"
	JobErrObjectMissing = "object_missing"
	JobErrObjectCorrupt = "object_corrupt"
	JobErrRefused       = "refused"
	JobErrIncomplete    = "incomplete"
)

// JobError is the only failure a worker may describe in the job record: an
// allowlisted code and, when it is about one object, the object's 32 or 64
// hexadecimal digit identifier. Any other error a worker returns is recorded
// as worker_failed; its text never reaches the record or the log.
type JobError struct {
	Code   string
	Object string
}

func (e *JobError) Error() string {
	if e.Object == "" {
		return e.Code
	}
	return e.Code + ":" + e.Object
}

// MaintenanceDetail is the other form of a typed failure: a worker's error
// whose MaintenanceFailure string is a job record's error, a code of the
// worker allowlist with an optional ":" and one object identifier. The
// manager validates that string like a JobError; any other content is
// recorded as worker_failed.
type MaintenanceDetail interface {
	MaintenanceFailure() string
}

// jobErrorCodes is every code a job record may carry; storage's allowlist
// matches it. workerJobErrorCodes are the ones a worker may name; the
// others are the manager's own.
var (
	jobErrorCodes       = []string{JobErrorInterrupted, JobErrorShutdown, JobErrorWorker, JobErrorStore, JobErrorProgress, JobErrVolume, JobErrStorage, JobErrLedger, JobErrObjectMissing, JobErrObjectCorrupt, JobErrRefused, JobErrIncomplete}
	workerJobErrorCodes = []string{JobErrVolume, JobErrStorage, JobErrLedger, JobErrObjectMissing, JobErrObjectCorrupt, JobErrRefused, JobErrIncomplete}
)

// validJobCode reports whether code with an optional object is a worker's
// typed failure the record may carry.
func validJobCode(code, object string) bool {
	return slices.Contains(workerJobErrorCodes, code) && (object == "" || jobObjectHex.MatchString(object))
}

// JobListLimit is the most recent jobs List returns, newest first; an older
// job stays reachable by Inspect with its identifier.
const JobListLimit = 200

// DefaultScanPerSecond is the pacing floor Jobs applies to Scanned, so a
// scan of tiny items is bounded however large the byte budget is.
const DefaultScanPerSecond int64 = 2000

const (
	jobCheckpointInterval = time.Second
	jobPaceSlice          = 50 * time.Millisecond
	jobFinishTimeout      = 10 * time.Second
)

// Why the manager cancelled a running job's context; the first reason stands.
const (
	reasonCancel   = "cancel"
	reasonShutdown = "shutdown"
)

var (
	jobIDPattern    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	jobPhasePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	jobObjectHex    = regexp.MustCompile(`^[0-9a-f]{32}$|^[0-9a-f]{64}$`)
	// ErrJobProgress is returned to a worker that reported malformed progress.
	ErrJobProgress = errors.New("job progress is malformed")
)

// ValidJobID reports whether id is a job identifier: 32 lowercase hex digits.
func ValidJobID(id string) bool { return jobIDPattern.MatchString(id) }

// validProgress reports whether p may be stored: no negative counter and a
// phase that is a short lowercase label or absent.
func validProgress(p adminapi.MaintenanceProgress) bool {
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

// JobWorker performs one job. It receives the job's identifier and request,
// a context the manager cancels when the operator cancels or the daemon
// shuts down, and report, to be called at every checkpoint with cumulative
// progress: report keeps the job within its I/O budget and returns an error
// the worker should return as its own. The returned progress is the final
// one. A failure the operator should see by name is a JobError or a
// MaintenanceDetail; any other error's text is dropped. report is for the
// worker's own goroutine and keeps only the latest progress. Global
// admission of an exclusive job, such as maintenance mode, is the worker's.
type JobWorker func(ctx context.Context, jobID string, req adminapi.MaintenanceRequest, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error)

// JobStore persists jobs; storage implements it and cmd/ragd wires it in.
// Every method is one statement, so no lock or transaction is held while a
// worker runs.
type JobStore interface {
	// AdmitJob inserts job as the only running job or refuses it.
	AdmitJob(ctx context.Context, job adminapi.Job) error
	// RequestJobCancel flags a running job; an ended job conflicts and an
	// unknown one is not found.
	RequestJobCancel(ctx context.Context, id string) error
	// UpdateJobProgress stores a checkpoint of a running job.
	UpdateJobProgress(ctx context.Context, id string, p adminapi.MaintenanceProgress) error
	// FinishJob ends a running job with state done, failed or canceled and,
	// for a failure, a fixed code.
	FinishJob(ctx context.Context, id, state string, p adminapi.MaintenanceProgress, code string, finishedNS int64) error
	InspectJob(ctx context.Context, id string) (adminapi.Job, error)
	ListJobs(ctx context.Context, state string, limit int) ([]adminapi.Job, error)
	LastJob(ctx context.Context, action string) (*adminapi.Job, error)
	// FailInterruptedJobs ends every job still marked running and returns
	// how many there were.
	FailInterruptedJobs(ctx context.Context, finishedNS int64) (int64, error)
}

// Jobs is the daemon's job manager: it admits one heavy job at a time, runs
// it after the CLI that asked has exited, paces its I/O and keeps its record
// durable across restarts. The worker is injected; the manager never
// touches the metadata database itself.
type Jobs struct {
	// Logger receives lifecycle failures such as a result that could not be
	// persisted, never a worker's error text. nil means none. Set it before
	// the first Start.
	Logger *slog.Logger
	// ScanPerSecond paces Scanned regardless of bytes; zero or less means
	// DefaultScanPerSecond. Set it before the first Start.
	ScanPerSecond int64

	store  JobStore
	worker JobWorker
	rate   int64

	mu     sync.Mutex
	live   map[string]*liveJob // jobs running in this process
	idle   chan struct{}       // closed while no job is running
	closed bool
}

// liveJob is one job running in this process.
type liveJob struct {
	cancel context.CancelFunc
	reason string // why the manager cancelled the context, once it did
}

// NewJobs returns a manager over store running worker at most bytesPerSecond
// bytes per second; a rate of zero or less paces scans only.
func NewJobs(store JobStore, worker JobWorker, bytesPerSecond int64) *Jobs {
	j := &Jobs{store: store, worker: worker, rate: bytesPerSecond, live: map[string]*liveJob{}}
	j.idle = make(chan struct{})
	close(j.idle)
	return j
}

// Start admits action as a background job and returns its record as
// admitted. The job outlives ctx: it ends when its worker returns, when the
// operator cancels it or when the daemon shuts down. Another running job is
// a conflict and, once Shutdown was called, the daemon is unavailable.
func (j *Jobs) Start(ctx context.Context, action string, in adminapi.MaintenanceRequest) (adminapi.Job, error) {
	switch {
	case !slices.Contains(JobActions, action), in.Action != "" && in.Action != action:
		return adminapi.Job{}, &Error{Code: CodeInvalidArgument, Key: "unknown_job_action"}
	case in.Job != "", in.User != "" && !adminapi.ValidUsername(in.User):
		return adminapi.Job{}, &Error{Code: CodeInvalidArgument, Key: "invalid.job_request"}
	}
	j.mu.Lock()
	if j.store == nil || j.worker == nil {
		j.mu.Unlock()
		return adminapi.Job{}, &Error{Code: CodeServiceUnavailable, Key: "jobs_unavailable"}
	}
	if j.closed {
		j.mu.Unlock()
		return adminapi.Job{}, &Error{Code: CodeServiceUnavailable, Key: "shutting_down"}
	}
	id, err := newJobID()
	if err != nil {
		j.mu.Unlock()
		return adminapi.Job{}, err
	}
	jobCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	job := adminapi.Job{ID: id, Action: action, State: JobRunning, User: in.User, StartedNS: time.Now().UnixNano()}
	if len(j.live) == 0 {
		j.idle = make(chan struct{})
	}
	j.live[id] = &liveJob{cancel: cancel}
	j.mu.Unlock()
	// Admission must not be cut short by the caller hanging up: a row
	// committed after an abandoned attempt would block every later job.
	admitCtx, admitCancel := context.WithTimeout(context.WithoutCancel(ctx), jobFinishTimeout)
	defer admitCancel()
	if err := j.store.AdmitJob(admitCtx, job); err != nil {
		cancel()
		j.exited(id)
		return adminapi.Job{}, jobStoreError(err)
	}
	go j.run(jobCtx, cancel, job, in)
	return job, nil
}

// Cancel asks the running job id to stop; its worker notices at its next
// checkpoint and the record ends canceled. Asking again is accepted. A job
// that already ended is a conflict and an unknown one is not found.
func (j *Jobs) Cancel(ctx context.Context, id string) (adminapi.Job, error) {
	if !ValidJobID(id) {
		return adminapi.Job{}, &Error{Code: CodeInvalidArgument, Key: "invalid.job_id"}
	}
	if err := j.store.RequestJobCancel(ctx, id); err != nil {
		return adminapi.Job{}, jobStoreError(err)
	}
	j.mu.Lock()
	if lj := j.live[id]; lj != nil {
		j.stopLocked(lj, reasonCancel)
	}
	j.mu.Unlock()
	job, err := j.store.InspectJob(ctx, id)
	return job, jobStoreError(err)
}

// List returns the newest jobs, at most JobListLimit, in state or in every
// state when it is empty.
func (j *Jobs) List(ctx context.Context, state string) ([]adminapi.Job, error) {
	if state != "" && !slices.Contains(JobStates, state) {
		return nil, &Error{Code: CodeInvalidArgument, Key: "invalid.job_state"}
	}
	jobs, err := j.store.ListJobs(ctx, state, JobListLimit)
	return jobs, jobStoreError(err)
}

// Inspect answers job id.
func (j *Jobs) Inspect(ctx context.Context, id string) (adminapi.Job, error) {
	if !ValidJobID(id) {
		return adminapi.Job{}, &Error{Code: CodeInvalidArgument, Key: "invalid.job_id"}
	}
	job, err := j.store.InspectJob(ctx, id)
	return job, jobStoreError(err)
}

// Last answers the most recently started job of action, or nil without one.
func (j *Jobs) Last(ctx context.Context, action string) (*adminapi.Job, error) {
	if !slices.Contains(JobActions, action) {
		return nil, &Error{Code: CodeInvalidArgument, Key: "unknown_job_action"}
	}
	job, err := j.store.LastJob(ctx, action)
	return job, jobStoreError(err)
}

// Recover ends every job the previous daemon left running with the fixed
// interrupted code. The daemon calls it before opening listeners; a job
// running in this process refuses it.
func (j *Jobs) Recover(ctx context.Context) error {
	j.mu.Lock()
	live, closed := len(j.live), j.closed
	j.mu.Unlock()
	switch {
	case closed:
		return &Error{Code: CodeServiceUnavailable, Key: "shutting_down"}
	case live > 0:
		return &Error{Code: CodeConflict, Key: "jobs_running"}
	}
	n, err := j.store.FailInterruptedJobs(ctx, time.Now().UnixNano())
	if err == nil && n > 0 && j.Logger != nil {
		j.Logger.WarnContext(ctx, "interrupted jobs failed at startup", "count", n)
	}
	return jobStoreError(err)
}

// Shutdown stops every running job and waits until their records are written
// and their workers have exited, or until ctx ends. After it, Start refuses
// jobs. Once it returns nil no worker of this manager is running.
func (j *Jobs) Shutdown(ctx context.Context) error {
	j.mu.Lock()
	j.closed = true
	for _, lj := range j.live {
		j.stopLocked(lj, reasonShutdown)
	}
	idle := j.idle
	j.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run executes one admitted job to its end and records the outcome before
// the job leaves the live set.
func (j *Jobs) run(ctx context.Context, cancel context.CancelFunc, job adminapi.Job, in adminapi.MaintenanceRequest) {
	defer j.exited(job.ID)
	lj := j.liveJob(job.ID)
	c := &checkpoint{j: j, lj: lj, id: job.ID, ctx: ctx, start: time.Now()}
	final, err := j.worker(ctx, job.ID, in, c.report)
	cancel()
	state, code := j.outcome(lj, err)
	if !validProgress(final) {
		state, code = JobFailed, JobErrorProgress
	}
	progress := mergeProgress(c.cur, final)
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), jobFinishTimeout)
	defer finishCancel()
	finished := time.Now().UnixNano()
	if perr := j.store.FinishJob(finishCtx, job.ID, state, progress, code, finished); perr != nil {
		j.log(slog.LevelError, "job result not persisted", job, "code", JobErrorStore)
		return
	}
	j.log(slog.LevelInfo, "job finished", job, "state", state, "code", code)
}

// liveJob is the live entry of id, or nil once it left the set.
func (j *Jobs) liveJob(id string) *liveJob {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.live[id]
}

// outcome decides the record of a job whose worker returned err. A worker
// that returned success succeeded even if a cancel came too late, unless
// the manager had to abort the job for its record's sake. A worker's typed
// failure, a JobError or a MaintenanceDetail naming a code, is stored as
// that code; any other failure is worker_failed.
func (j *Jobs) outcome(lj *liveJob, err error) (state, code string) {
	j.mu.Lock()
	reason := lj.reason
	j.mu.Unlock()
	if err == nil && reason != JobErrorStore && reason != JobErrorProgress {
		return JobDone, ""
	}
	switch reason {
	case reasonCancel:
		return JobCanceled, ""
	case reasonShutdown:
		return JobFailed, JobErrorShutdown
	case JobErrorStore, JobErrorProgress:
		return JobFailed, reason
	}
	var je *JobError
	if errors.As(err, &je) && validJobCode(je.Code, je.Object) {
		return JobFailed, je.Error()
	}
	var md MaintenanceDetail
	if errors.As(err, &md) {
		if code, object, _ := strings.Cut(md.MaintenanceFailure(), ":"); validJobCode(code, object) {
			return JobFailed, md.MaintenanceFailure()
		}
	}
	return JobFailed, JobErrorWorker
}

// stopLocked cancels a running job and records why, the first time only.
func (j *Jobs) stopLocked(lj *liveJob, reason string) {
	if lj.reason == "" {
		lj.reason = reason
	}
	lj.cancel()
}

// exited removes a job from the live set and reports idleness when it was
// the last one.
func (j *Jobs) exited(id string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.live, id)
	if len(j.live) == 0 {
		close(j.idle)
	}
}

func (j *Jobs) log(level slog.Level, msg string, job adminapi.Job, attrs ...any) {
	if j.Logger != nil {
		j.Logger.LogAttrs(context.Background(), level, msg, append([]slog.Attr{slog.String("action", job.Action), slog.String("job", job.ID)}, slogAttrs(attrs)...)...)
	}
}

func slogAttrs(kv []any) []slog.Attr {
	out := make([]slog.Attr, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, slog.Any(kv[i].(string), kv[i+1]))
	}
	return out
}

// scanRate is the scan pacing floor in effect.
func (c *checkpoint) scanRate() int64 {
	if c.j.ScanPerSecond > 0 {
		return c.j.ScanPerSecond
	}
	return DefaultScanPerSecond
}

// checkpoint is the report function of one running job. It holds the job's
// monotonic progress, persists a durable checkpoint on milestones and waits
// at every call until the bytes and items processed so far fit the job's
// budget.
type checkpoint struct {
	j   *Jobs
	lj  *liveJob
	id  string
	ctx context.Context

	cur        adminapi.MaintenanceProgress
	start      time.Time
	saved      time.Time
	savedPhase string
}

// report records p and paces the worker. A malformed report fails the job;
// a checkpoint that cannot be persisted does too, since its record can no
// longer be trusted.
func (c *checkpoint) report(p adminapi.MaintenanceProgress) error {
	if !validProgress(p) {
		c.j.stop(c.lj, JobErrorProgress)
		return ErrJobProgress
	}
	c.cur = mergeProgress(c.cur, p)
	now := time.Now()
	if c.cur.Phase != c.savedPhase || now.Sub(c.saved) >= jobCheckpointInterval {
		if err := c.j.store.UpdateJobProgress(c.ctx, c.id, c.cur); err != nil {
			if c.ctx.Err() == nil {
				c.j.stop(c.lj, JobErrorStore)
			}
			return err
		}
		c.saved, c.savedPhase = now, c.cur.Phase
	}
	return c.pace(now)
}

// stop cancels a running job and records why, the first time only.
func (j *Jobs) stop(lj *liveJob, reason string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.stopLocked(lj, reason)
}

// pace waits until the job has run as long as its processed bytes and
// scanned items cost at its budget, in short slices, so a cancel is noticed
// at once.
func (c *checkpoint) pace(now time.Time) error {
	for {
		wait := c.budget() - now.Sub(c.start)
		if wait <= 0 {
			return nil
		}
		if wait > jobPaceSlice {
			wait = jobPaceSlice
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.ctx.Done():
			timer.Stop()
			return c.ctx.Err()
		case <-timer.C:
		}
		now = time.Now()
	}
}

// budget is how long the job may take for what it processed so far.
func (c *checkpoint) budget() time.Duration {
	b := seconds(c.cur.Bytes, c.j.rate)
	if s := seconds(c.cur.Scanned, c.scanRate()); s > b {
		b = s
	}
	return b
}

// seconds is n items at perSecond a second.
func seconds(n, perSecond int64) time.Duration {
	if n <= 0 || perSecond <= 0 {
		return 0
	}
	return time.Duration(float64(n) / float64(perSecond) * float64(time.Second))
}

// mergeProgress is the later of two cumulative reports, field by field; a
// phase is kept when the later report names none or an invalid one.
func mergeProgress(cur, p adminapi.MaintenanceProgress) adminapi.MaintenanceProgress {
	if jobPhasePattern.MatchString(p.Phase) {
		cur.Phase = p.Phase
	}
	cur.Scanned = max(cur.Scanned, p.Scanned)
	cur.Bytes = max(cur.Bytes, p.Bytes)
	cur.Candidates = max(cur.Candidates, p.Candidates)
	cur.CandidateBytes = max(cur.CandidateBytes, p.CandidateBytes)
	cur.Reclaimed = max(cur.Reclaimed, p.Reclaimed)
	cur.ReclaimedBytes = max(cur.ReclaimedBytes, p.ReclaimedBytes)
	cur.Problems = max(cur.Problems, p.Problems)
	return cur
}

// newJobID draws a job identifier: 16 random bytes in lowercase hexadecimal.
func newJobID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// jobStoreError maps a persistence failure to a protocol error. The typed
// refusals of storage keep their details; the sentinel classes are named by
// fixed codes and catalog messages that carry no error text.
func jobStoreError(err error) error {
	if err == nil {
		return nil
	}
	var ae *Error
	if errors.As(err, &ae) {
		return err
	}
	var te *transaction.Error
	typed := errors.As(err, &te)
	e := &Error{}
	switch {
	case errors.Is(err, transaction.ErrInvalid):
		e.Code, e.Key = CodeInvalidArgument, "invalid.job_request"
	case errors.Is(err, transaction.ErrNotFound):
		e.Code, e.Key = CodeNotFound, "job_not_found"
	case errors.Is(err, transaction.ErrConflict):
		e.Code, e.Key = CodeConflict, jobConflictKey(te)
	case errors.Is(err, transaction.ErrBusy):
		e.Code, e.Key = CodeBusy, "db_busy"
	default:
		return err
	}
	if typed && len(te.Details) > 0 {
		return &DetailError{Cause: e, Details: te.Details}
	}
	return e
}

// jobConflictKey names what a conflict was about, from the structured facts
// storage attached.
func jobConflictKey(te *transaction.Error) string {
	switch {
	case te == nil:
		return "job_conflict"
	case te.Details["state"] != nil:
		return "job_finished"
	case te.Details["job"] != nil:
		return "job_running"
	}
	return "job_conflict"
}
