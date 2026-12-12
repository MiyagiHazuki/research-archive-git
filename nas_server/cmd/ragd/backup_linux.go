//go:build linux

package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"rag.local/nas/internal/admin"
	"rag.local/nas/internal/storage"
	"rag.local/nas/internal/transaction"
	"rag.local/nas/pkg/adminapi"
)

// The scheduler is another client of the one heavy-work slot. It wakes once
// for an elapsed deadline, regardless of how many intervals the daemon missed.
func (m *maintenance) scheduleBackups(ctx context.Context) error {
	delay := time.Duration(0)
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		delay = time.Minute
		work, leave, ok := m.admission.Enter(ctx, false)
		if !ok {
			continue
		}
		delay = m.startDueBackup(work)
		leave()
	}
}

// Check the deadline before claiming the scan slot. A future backup should
// never make an operator's concurrent verify, doctor or GC command look busy.
func (m *maintenance) startDueBackup(ctx context.Context) time.Duration {
	const retry = time.Minute
	due, err := m.catalog.Store.BackupDeadline(ctx, time.Now(), m.backupInterval)
	if err != nil {
		return retry
	}
	if wait := time.Until(due); wait > 0 {
		return wait
	}
	if !m.claimScan() {
		return retry
	}
	// A manual backup may have just finished before we took the slot.
	due, err = m.catalog.Store.BackupDeadline(ctx, time.Now(), m.backupInterval)
	if err == nil {
		if wait := time.Until(due); wait > 0 {
			<-m.scan
			return wait
		}
		_, err = m.jobs.Start(ctx, admin.ActionBackupMeta, adminapi.MaintenanceRequest{Action: admin.ActionBackupMeta})
	}
	if err != nil {
		<-m.scan
		if ctx.Err() == nil {
			slog.Warn("automatic backup deferred")
		}
	}
	return retry
}

// backupRequest runs after local authorization and admission. The worker
// takes ownership of the scan token only once its job record exists.
func (m *maintenance) backupRequest(ctx context.Context, action string, in adminapi.MaintenanceRequest) (any, error) {
	if m.catalog.Volume == nil {
		return nil, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "no_volume"}
	}
	if action == "backup.list" {
		n := in.Limit
		if n == 0 {
			n = admin.DefaultBackupLimit
		}
		page, err := m.catalog.ListBackups(ctx, in.After, n)
		return page, backupFailure(err)
	}
	if !m.claimScan() {
		return nil, scanBusy()
	}
	handedOff := false
	defer func() {
		if !handedOff {
			<-m.scan
		}
	}()
	if action == "backup.verify" || in.DryRun {
		info, err := m.catalog.VerifyBackup(ctx, in.Backup, m.pace(ctx))
		return info, backupFailure(err)
	}
	if action == "backup.restore" && !in.Confirm {
		return nil, &admin.Error{Code: admin.CodeInvalidArgument, Key: "confirmation_required"}
	}
	if action == "backup.meta" && in.Dest != "" {
		if err := m.catalog.CheckBackupDestination(ctx, in.Dest); err != nil {
			return nil, &admin.Error{Code: admin.CodeInvalidArgument, Key: "backup_dest_unavailable"}
		}
	}
	in.Action = action
	j, err := m.jobs.Start(ctx, action, in)
	handedOff = err == nil
	return j, err
}

func backupFailure(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, transaction.ErrNotFound):
		return &admin.Error{Code: admin.CodeNotFound, Key: "backup_not_found"}
	case errors.Is(err, transaction.ErrInvalid):
		return &admin.Error{Code: admin.CodeInvalidArgument, Key: "invalid.backup_request"}
	case errors.Is(err, transaction.ErrBusy):
		return scanBusy()
	case errors.Is(err, storage.ErrVolume):
		return &admin.Error{Code: admin.CodeServiceUnavailable, Key: "volume_unavailable"}
	default:
		return &admin.Error{Code: admin.CodeBackupInvalid, Key: "backup_invalid"}
	}
}

// Keep status and the latest bounded job page readable while SQLite owns the
// sole live connection during final replacement. Concurrent mutations of job
// records drain before taking this snapshot. Audit events use a durable sidecar.
type controlSnapshot struct {
	jobs   []adminapi.Job
	lastGC *adminapi.Job
}

// The bounded snapshot belongs to the whole exclusive restore. Once the
// new DB is installed its job row already says done, but closing the stage,
// registry and scratch files can still take time. Publish that row only
// after admission has reopened and before releasing the single scan slot.
func (m *maintenance) exclusiveRestore(ctx context.Context, run func(context.Context) error) error {
	defer func() { m.controls.Lock(); m.frozen = nil; m.controls.Unlock() }()
	return m.admission.Exclusive(ctx, admin.ActionBackupRestore, run)
}

func (m *maintenance) restoreControls(ctx context.Context, apply func() error) error {
	m.controls.Lock()
	jobs, err := m.jobs.List(ctx, "")
	if err == nil {
		var last *adminapi.Job
		last, err = m.jobs.Last(ctx, admin.ActionGCRun)
		if err == nil {
			m.frozen = &controlSnapshot{jobs: jobs, lastGC: last}
		}
	}
	m.controls.Unlock()
	if err != nil {
		return err
	}
	return apply()
}
func (s *controlSnapshot) query(action string, in adminapi.MaintenanceRequest) (any, error) {
	switch action {
	case "gc.status":
		return map[string]any{"last": s.lastGC}, nil
	case "job.list":
		jobs := []adminapi.Job{}
		for _, j := range s.jobs {
			if in.State == "" || j.State == in.State {
				jobs = append(jobs, j)
			}
		}
		return map[string]any{"jobs": jobs}, nil
	case "job.inspect":
		for _, j := range s.jobs {
			if j.ID == in.Job {
				return j, nil
			}
		}
	}
	return nil, &admin.Error{Code: admin.CodeServiceUnavailable, Key: "database_replacing"}
}
