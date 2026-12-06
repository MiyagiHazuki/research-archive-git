package storage

import (
	"context"
	"errors"
	"strings"
	"time"

	"rag.local/nas/pkg/adminapi"
)

// Only resource identifiers and fixed labels can cross the persistence
// boundary. SQL errors, URLs, raw methods, arguments and token responses are
// never accepted as audit fields, even when service validation was bypassed.
func safeAuditLabel(v string) bool {
	if len(v) == 0 || len(v) > 48 {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}
func safeAuditTarget(v string) bool {
	if v == "" || v == "*" || v == "(invalid)" || v == "(unknown)" {
		return true
	}
	names := strings.Split(v, "/")
	if len(names) > 2 {
		return false
	}
	for _, n := range names {
		if !adminapi.ValidUsername(n) {
			return false
		}
	}
	return true
}
func (s *Store) RecordAudit(ctx context.Context, e adminapi.AuditEntry) error {
	if !safeAuditLabel(e.Action) || len(e.Action) > 40 || !safeAuditLabel(e.Outcome) || !safeAuditTarget(e.Target) {
		return errors.New("invalid audit fields")
	}
	s.auditRoute.RLock()
	defer s.auditRoute.RUnlock()
	if s.auditJournal != nil {
		_, err := s.auditJournal.ExecContext(ctx, `INSERT INTO events(id,time_ns,uid,gid,action,target,outcome) VALUES(lower(hex(randomblob(16))),?,?,?,?,?,?)`, time.Now().UnixNano(), int64(e.UID), int64(e.GID), e.Action, e.Target, e.Outcome)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO admin_audit(time_ns,uid,gid,action,target,outcome) VALUES(?,?,?,?,?,?)`, time.Now().UnixNano(), int64(e.UID), int64(e.GID), e.Action, e.Target, e.Outcome)
	return err
}
func (s *Store) ListAudit(ctx context.Context, since time.Time, action string, limit int) ([]adminapi.AuditEntry, error) {
	if limit < 1 || limit > 1000 || action != "" && !safeAuditLabel(action) {
		return nil, errors.New("invalid audit filter")
	}
	q := `SELECT time_ns,uid,gid,action,target,outcome FROM admin_audit WHERE time_ns>=?`
	var start int64
	if !since.IsZero() {
		start = since.UnixNano()
	}
	args := []any{start}
	if action != "" {
		q += ` AND action=?`
		args = append(args, action)
	}
	q += ` ORDER BY time_ns DESC,seq DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := []adminapi.AuditEntry{}
	for rows.Next() {
		var e adminapi.AuditEntry
		if err := rows.Scan(&e.TimeNS, &e.UID, &e.GID, &e.Action, &e.Target, &e.Outcome); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
