//go:build linux

package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/internal/httpapi"
	"rag.local/nas/internal/i18n"
	"rag.local/nas/internal/storage"
	"rag.local/nas/pkg/adminapi"
)

// maintenance coordinates the same catalog as the transfer service. The
// scanner token bounds long synchronous previews as well as background jobs.
type maintenance struct {
	catalog        storage.Catalog
	admission      *admin.Admission
	jobs           *admin.Jobs
	scan           chan struct{}
	rate           int64
	socket         string
	gid            uint32
	remote         *httpapi.HTTPS
	backupInterval time.Duration
	controls       sync.RWMutex // regular control queries vs final restore switch
	frozen         *controlSnapshot
}

func newMaintenance(c storage.Catalog, socket string, gid uint32, rate int64, interval time.Duration) *maintenance {
	m := &maintenance{catalog: c, socket: socket, gid: gid, admission: &admin.Admission{}, scan: make(chan struct{}, 1), rate: rate, backupInterval: interval}
	m.catalog.RestoreControls = m.restoreControls
	m.jobs = admin.NewJobs(c.Store, func(ctx context.Context, id string, in adminapi.MaintenanceRequest, report func(adminapi.MaintenanceProgress) error) (adminapi.MaintenanceProgress, error) {
		defer func() { <-m.scan }()
		var p adminapi.MaintenanceProgress
		var err error
		switch in.Action {
		case admin.ActionBackupMeta:
			p, err = m.catalog.CreateBackup(ctx, id, in.Dest, report)
			if err == nil {
				err = m.catalog.Store.BackupCompleted(context.WithoutCancel(ctx), time.Now(), m.backupInterval)
			}
		case admin.ActionBackupRestore:
			err = m.admission.Exclusive(ctx, in.Action, func(work context.Context) error {
				var e error
				p, e = m.catalog.RestoreBackup(work, id, in.Backup, report)
				return e
			})
		default:
			p, err = m.work(ctx, in.Action, in, report)
		}
		return p, jobFailure(err)
	}, rate)
	return m
}
func (m *maintenance) status() adminapi.Status {
	action, remote, local := m.admission.Snapshot()
	n, limit, reqLimit := m.remote.Counts()
	md, vol := m.catalog.Locks()
	return adminapi.Status{Maintenance: action != "", ExclusiveAction: action, RemoteRequests: remote, LocalRequests: local, RemoteConnections: n, ConnectionLimit: limit, RequestLimit: reqLimit, IOBytesPerSecond: m.rate, MetadataLocked: md, VolumeLocked: vol}
}
func (m *maintenance) work(ctx context.Context, action string, in adminapi.MaintenanceRequest, report func(adminapi.MaintenanceProgress) error) (p adminapi.MaintenanceProgress, err error) {
	switch action {
	case "gc.run":
		return m.catalog.Collect(ctx, in.DryRun, report)
	case "verify":
		return m.catalog.Verify(ctx, in.User, in.Deep, report)
	case "reconcile":
		if in.DryRun {
			return m.catalog.Repair(ctx, true, report)
		}
		err = m.admission.Exclusive(ctx, action, func(work context.Context) error { var e error; p, e = m.catalog.Repair(work, false, report); return e })
		return p, err
	default:
		return p, &admin.Error{Code: admin.CodeInvalidArgument, Key: "unknown_maintenance_action"}
	}
}
func (m *maintenance) Maintain(ctx context.Context, action string, in adminapi.MaintenanceRequest) (any, error) {
	switch action {
	case "job.list", "job.inspect", "job.cancel", "audit.list", "gc.status":
		m.controls.RLock()
		defer m.controls.RUnlock()
		if m.frozen != nil {
			return m.frozen.query(action, in)
		}
	}
	switch action {
	case "job.list":
		j, err := m.jobs.List(ctx, in.State)
		return map[string]any{"jobs": j}, err
	case "job.inspect":
		return m.jobs.Inspect(ctx, in.Job)
	case "job.cancel":
		if in.DryRun {
			return m.jobs.Inspect(ctx, in.Job)
		}
		if !in.Confirm {
			return nil, &admin.Error{Code: admin.CodeInvalidArgument, Key: "confirmation_required"}
		}
		return m.jobs.Cancel(ctx, in.Job)
	case "gc.status":
		j, err := m.jobs.Last(ctx, "gc.run")
		return map[string]any{"last": j}, err
	case "audit.list":
		var since time.Time
		var err error
		if in.Since != "" {
			since, err = time.Parse(time.RFC3339Nano, in.Since)
			if err != nil {
				return nil, &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.audit_time"}
			}
		}
		limit := in.Limit
		if limit == 0 {
			limit = 100
		}
		rows, err := m.catalog.Store.ListAudit(ctx, since, in.Action, limit)
		return map[string]any{"entries": rows}, err
	}
	work, leave, ok := m.admission.Enter(ctx, false)
	if !ok {
		return nil, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "exclusive_in_progress"}
	}
	defer leave()
	switch action {
	case "backup.list", "backup.meta", "backup.verify", "backup.restore":
		return m.backupRequest(work, action, in)
	case "doctor":
		if !m.claimScan() {
			return nil, scanBusy()
		}
		defer func() { <-m.scan }()
		return m.doctor(work)
	case "gc.run", "reconcile", "verify":
		if m.catalog.Volume == nil && action != "reconcile" {
			return nil, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "no_volume"}
		}
		if in.User != "" {
			if _, err := m.catalog.Store.InspectUser(work, in.User); err != nil {
				return nil, err
			}
		}
		if !m.claimScan() {
			return nil, scanBusy()
		}
		if in.DryRun || action == "verify" && !in.Deep {
			defer func() { <-m.scan }()
			p, err := m.work(work, action, in, m.pace(work))
			if err != nil {
				return nil, scanFailure(err, p)
			}
			return p, nil
		}
		if action != "verify" && !in.Confirm {
			<-m.scan
			return nil, &admin.Error{Code: admin.CodeInvalidArgument, Key: "confirmation_required"}
		}
		// Claim the heavy-work slot before durable admission. After a successful
		// start the worker owns it; a synchronous scan cannot cut ahead of the job.
		in.Action = action
		j, err := m.jobs.Start(work, action, in)
		if err != nil {
			<-m.scan
		}
		return j, err
	default:
		return nil, &admin.Error{Code: admin.CodeUnknownAction, Key: "unknown_maintenance_action"}
	}
}
func (m *maintenance) claimScan() bool {
	select {
	case m.scan <- struct{}{}:
		return true
	default:
		return false
	}
}
func scanBusy() error {
	return &admin.Error{Code: admin.CodeBusy, Key: "scan_busy"}
}
func jobFailure(err error) error {
	var problem *storage.MaintenanceError
	if errors.As(err, &problem) {
		return &admin.JobError{Code: problem.Code(), Object: problem.Object()}
	}
	if errors.Is(err, storage.ErrBackupInvalid) {
		return &admin.JobError{Code: admin.JobErrRefused}
	}
	if errors.Is(err, storage.ErrVolume) {
		return &admin.JobError{Code: admin.JobErrVolume}
	}
	if errors.Is(err, storage.ErrGCProblems) {
		return &admin.JobError{Code: admin.JobErrIncomplete}
	}
	return err
}
func scanFailure(err error, p adminapi.MaintenanceProgress) error {
	err = jobFailure(err)
	var problem *admin.JobError
	if errors.As(err, &problem) {
		details := map[string]any{"scanned": p.Scanned, "problems": p.Problems, "reason": problem.Code}
		if problem.Object != "" {
			details["object_id"] = problem.Object
		}
		return &admin.DetailError{Cause: &admin.Error{Code: "verification_failed", Key: "verification_failed"}, Details: details}
	}
	return err
}

// A synchronous preview/verification uses the same I/O ceiling and a small
// yield between pages, so it cannot bypass pacing by avoiding the job queue.
func (m *maintenance) pace(ctx context.Context) func(adminapi.MaintenanceProgress) error {
	var last int64
	return func(p adminapi.MaintenanceProgress) error {
		delta := p.Bytes - last
		last = p.Bytes
		if delta < 0 {
			return errors.New("invalid scan progress")
		}
		secs := delta / m.rate
		rem := delta % m.rate
		t := time.Duration(secs)*time.Second + time.Duration(rem)*time.Second/time.Duration(m.rate)
		if t < time.Millisecond {
			t = time.Millisecond
		}
		timer := time.NewTimer(t)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
}

// doctor adds the management socket to the catalog's report and refuses an
// unhealthy daemon with that report as the details of the classified
// failure the transport words for the reader. The socket's check and its
// problem line are each a whole message rendered in the reader's language
// from the check's own name; the codes, states and counts in the report are
// the same for every reader.
func (m *maintenance) doctor(ctx context.Context) (any, error) {
	report, err := m.catalog.Diagnose(ctx)
	if err != nil {
		return nil, err
	}
	healthy, _ := report["ok"].(bool)
	info, err := os.Lstat(m.socket)
	sock := false
	if err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			sock = info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0660 && st.Gid == m.gid && st.Uid == uint32(os.Geteuid())
		}
	}
	checks, ok := report["checks"].([]adminapi.DiagnosticCheck)
	if !ok {
		return nil, errors.New("diagnostic report is missing its checks")
	}
	lang := i18n.FromContext(ctx)
	socketCheck := adminapi.DiagnosticCheck{Check: "socket", Status: "ok"}
	if !sock {
		socketCheck.Status = "fail"
		socketCheck.Detail = i18n.Text(lang, "doctor.socket.not_owned")
		problems, _ := report["problems"].([]string)
		report["problems"] = append(problems, i18n.Text(lang, "doctor.socket.problem", "check", socketCheck.Check))
	}
	report["checks"] = append(checks, socketCheck)
	report["healthy"] = healthy && sock
	report["socket_ok"] = sock
	report["ok"] = healthy && sock
	if !healthy || !sock {
		return nil, admin.DiagnosticFailed(report)
	}
	return report, nil
}
